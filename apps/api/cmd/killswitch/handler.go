package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awslambda "github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/sns"
)

const (
	killswitchSubjectTag = "[patto-killswitch]"
	maxSNSSubjectBytes   = 99
)

var ErrUnsupportedEvent = errors.New("killswitch: unsupported event payload")

type LambdaAPI interface {
	PutFunctionConcurrency(ctx context.Context, params *awslambda.PutFunctionConcurrencyInput, optFns ...func(*awslambda.Options)) (*awslambda.PutFunctionConcurrencyOutput, error)
}

type SNSAPI interface {
	Publish(ctx context.Context, params *sns.PublishInput, optFns ...func(*sns.Options)) (*sns.PublishOutput, error)
}

var (
	_ LambdaAPI = (*awslambda.Client)(nil)
	_ SNSAPI    = (*sns.Client)(nil)
)

type Dependencies struct {
	Lambda LambdaAPI
	SSM    SSMAPI
	SNS    SNSAPI
	CF     TurnUsageClient
	Clock  func() time.Time
	Logger *slog.Logger
}

type Handler struct {
	cfg    Config
	lambda LambdaAPI
	ssm    SSMAPI
	sns    SNSAPI
	cf     TurnUsageClient
	clock  func() time.Time
	logger *slog.Logger
}

func NewHandler(cfg Config, deps Dependencies) (*Handler, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if deps.Lambda == nil {
		return nil, fmt.Errorf("%w: lambda client is required", ErrInvalidConfig)
	}
	if cfg.CFCheckEnabled() {
		if deps.SSM == nil {
			return nil, fmt.Errorf("%w: ssm client is required when cloudflare check is enabled", ErrInvalidConfig)
		}
		if deps.CF == nil {
			return nil, fmt.Errorf("%w: cloudflare client is required when cloudflare check is enabled", ErrInvalidConfig)
		}
	}
	if cfg.KillswitchSNSTopicARN != "" && deps.SNS == nil {
		return nil, fmt.Errorf("%w: sns client is required when %s is set", ErrInvalidConfig, EnvKillswitchSNSTopicARN)
	}

	clk := deps.Clock
	if clk == nil {
		clk = time.Now
	}
	logger := deps.Logger
	if logger == nil {
		logger = slog.New(slog.NewJSONHandler(io.Discard, nil))
	}

	return &Handler{
		cfg:    cfg,
		lambda: deps.Lambda,
		ssm:    deps.SSM,
		sns:    deps.SNS,
		cf:     deps.CF,
		clock:  clk,
		logger: logger,
	}, nil
}

type incomingEvent struct {
	Records    []snsRecord `json:"Records"`
	Source     string      `json:"source"`
	DetailType string      `json:"detail-type"`
}

type snsRecord struct {
	EventSource string     `json:"EventSource"`
	Sns         snsMessage `json:"Sns"`
}

type snsMessage struct {
	MessageID string `json:"MessageId"`
	TopicARN  string `json:"TopicArn"`
	Subject   string `json:"Subject"`
	Message   string `json:"Message"`
}

type cloudWatchAlarmMessage struct {
	AlarmName     string `json:"AlarmName"`
	NewStateValue string `json:"NewStateValue"`
}

type snsAction int

const (
	snsActionIgnore snsAction = iota
	snsActionSkipSelf
	snsActionTrigger
)

type snsDecision struct {
	action snsAction
	reason string
}

func (h *Handler) Handle(ctx context.Context, raw json.RawMessage) error {
	if h == nil {
		return ErrInvalidConfig
	}
	if ctx == nil {
		return fmt.Errorf("%w: context is required", ErrInvalidConfig)
	}

	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return ErrUnsupportedEvent
	}

	var ev incomingEvent
	if err := json.Unmarshal(trimmed, &ev); err != nil {
		return fmt.Errorf("%w: %w", ErrUnsupportedEvent, err)
	}

	if hasSNSRecord(ev.Records) {
		return h.handleSNSEvent(ctx, ev.Records)
	}
	if ev.Source == "aws.events" || ev.DetailType == "Scheduled Event" {
		return h.handleScheduledEvent(ctx)
	}

	h.logger.Warn("killswitch received unsupported event",
		"source", ev.Source,
		"detailType", ev.DetailType,
		"recordCount", len(ev.Records),
	)
	return ErrUnsupportedEvent
}

func hasSNSRecord(records []snsRecord) bool {
	for _, r := range records {
		if r.EventSource == "aws:sns" {
			return true
		}
	}
	return false
}

func (h *Handler) handleSNSEvent(ctx context.Context, records []snsRecord) error {
	for _, r := range records {
		if r.EventSource != "aws:sns" {
			continue
		}
		decision := evaluateSNSRecord(r.Sns.Subject, r.Sns.Message)
		switch decision.action {
		case snsActionSkipSelf:
			h.logger.Info("killswitch skipped self-originated sns notification",
				"messageId", r.Sns.MessageID,
				"topicArn", r.Sns.TopicARN,
				"reason", decision.reason,
			)
		case snsActionTrigger:
			h.logger.Warn("killswitch triggered by sns notification",
				"messageId", r.Sns.MessageID,
				"topicArn", r.Sns.TopicARN,
				"reason", decision.reason,
				"targetFunction", h.cfg.TargetFunctionName,
			)
			return h.stopTargetLambda(ctx, decision.reason)
		case snsActionIgnore:
			h.logger.Info("killswitch ignored non-trigger sns notification",
				"messageId", r.Sns.MessageID,
				"topicArn", r.Sns.TopicARN,
				"reason", decision.reason,
			)
		}
	}
	return nil
}

func evaluateSNSRecord(subject string, message string) snsDecision {
	if isSelfNotification(subject, message) {
		return snsDecision{
			action: snsActionSkipSelf,
			reason: "self notification marker detected",
		}
	}

	if alarm, ok := parseCloudWatchAlarmMessage(message); ok {
		if alarm.NewStateValue == "ALARM" {
			name := strings.TrimSpace(alarm.AlarmName)
			if name == "" {
				name = "unnamed-alarm"
			}
			return snsDecision{
				action: snsActionTrigger,
				reason: "cloudwatch alarm ALARM: " + name,
			}
		}
		return snsDecision{
			action: snsActionIgnore,
			reason: "cloudwatch alarm state " + alarm.NewStateValue,
		}
	}

	if isAWSBudgetsNotification(subject, message) {
		return snsDecision{
			action: snsActionTrigger,
			reason: "aws budgets threshold exceeded",
		}
	}

	return snsDecision{
		action: snsActionIgnore,
		reason: "unmatched sns notification",
	}
}

func isSelfNotification(subject string, message string) bool {
	if strings.Contains(subject, killswitchSubjectTag) {
		return true
	}
	return strings.HasPrefix(strings.TrimSpace(message), killswitchSubjectTag)
}

func parseCloudWatchAlarmMessage(message string) (cloudWatchAlarmMessage, bool) {
	trimmed := strings.TrimSpace(message)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return cloudWatchAlarmMessage{}, false
	}
	var alarm cloudWatchAlarmMessage
	if err := json.Unmarshal([]byte(trimmed), &alarm); err != nil {
		return cloudWatchAlarmMessage{}, false
	}
	if strings.TrimSpace(alarm.NewStateValue) == "" {
		return cloudWatchAlarmMessage{}, false
	}
	return alarm, true
}

func isAWSBudgetsNotification(subject string, message string) bool {
	lowerSubject := strings.ToLower(subject)
	lowerMessage := strings.ToLower(message)

	hasBudgetIdentity := strings.Contains(lowerSubject, "aws budget") ||
		strings.Contains(lowerMessage, "aws budget notification") ||
		strings.Contains(lowerMessage, "budget name:")
	hasExceedSignal := strings.Contains(lowerSubject, "exceed") ||
		strings.Contains(lowerMessage, "exceed") ||
		strings.Contains(lowerSubject, "alert threshold") ||
		strings.Contains(lowerMessage, "alert threshold")
	if hasBudgetIdentity && hasExceedSignal {
		return true
	}

	if strings.Contains(lowerSubject, "予算超過") &&
		!strings.Contains(lowerSubject, "なし") &&
		!strings.Contains(lowerSubject, "ありません") &&
		!strings.Contains(lowerSubject, "解消") &&
		!strings.Contains(lowerSubject, "復旧") {
		return true
	}
	return false
}

func (h *Handler) handleScheduledEvent(ctx context.Context) error {
	if !h.cfg.CFCheckEnabled() {
		h.logger.Warn("cloudflare turn check skipped because cloudflare configuration is incomplete",
			"hasAccountId", h.cfg.CFAccountID != "",
			"hasTokenParam", h.cfg.SSMCFAnalyticsTokenParam != "",
		)
		return nil
	}

	token, err := FetchSSMSecret(ctx, h.ssm, h.cfg.SSMCFAnalyticsTokenParam)
	if err != nil {
		return err
	}

	now := h.clock().UTC()
	monthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)

	egressBytes, err := h.cf.MonthlyTurnEgressBytes(ctx, h.cfg.CFAccountID, token, monthStart, now)
	if err != nil {
		return err
	}

	limitBytes := h.cfg.TurnLimitBytes()
	if egressBytes < limitBytes {
		h.logger.Info("cloudflare turn usage within limit",
			"egressBytes", egressBytes,
			"limitBytes", limitBytes,
			"limitGB", h.cfg.TurnLimitGB,
			"from", monthStart.Format(time.RFC3339),
			"to", now.Format(time.RFC3339),
		)
		return nil
	}

	reason := fmt.Sprintf("cloudflare turn egress %d bytes reached limit %d bytes (%d GB)", egressBytes, limitBytes, h.cfg.TurnLimitGB)
	h.logger.Warn("killswitch triggered by cloudflare turn usage",
		"egressBytes", egressBytes,
		"limitBytes", limitBytes,
		"limitGB", h.cfg.TurnLimitGB,
		"targetFunction", h.cfg.TargetFunctionName,
	)

	if err := h.stopTargetLambda(ctx, reason); err != nil {
		return err
	}

	if h.cfg.KillswitchSNSTopicARN == "" {
		return nil
	}
	if h.cfg.DryRun {
		h.logger.Info("killswitch dry-run: skipped sns notification",
			"topicArn", h.cfg.KillswitchSNSTopicARN,
			"reason", reason,
		)
		return nil
	}

	return h.publishKillswitchNotification(ctx, egressBytes, limitBytes, monthStart, now)
}

func (h *Handler) stopTargetLambda(ctx context.Context, reason string) error {
	if h.cfg.DryRun {
		h.logger.Info("killswitch dry-run: skipped PutFunctionConcurrency(0)",
			"targetFunction", h.cfg.TargetFunctionName,
			"reason", reason,
		)
		return nil
	}

	_, err := h.lambda.PutFunctionConcurrency(ctx, &awslambda.PutFunctionConcurrencyInput{
		FunctionName:                 aws.String(h.cfg.TargetFunctionName),
		ReservedConcurrentExecutions: aws.Int32(0),
	})
	if err != nil {
		return fmt.Errorf("killswitch: put function concurrency for %s: %w", h.cfg.TargetFunctionName, err)
	}

	h.logger.Warn("killswitch throttled target lambda to 0",
		"targetFunction", h.cfg.TargetFunctionName,
		"reason", reason,
	)
	return nil
}

func (h *Handler) publishKillswitchNotification(ctx context.Context, egressBytes int64, limitBytes int64, from time.Time, to time.Time) error {
	subject := formatKillswitchSubject(h.cfg.TargetFunctionName)
	body := fmt.Sprintf(
		"%s Automatic stop executed for Lambda %s.\nReason: Cloudflare TURN monthly egress (%d bytes) reached limit (%d bytes / %d GB).\nWindow (UTC): %s to %s\nAction: ReservedConcurrentExecutions set to 0.",
		killswitchSubjectTag,
		h.cfg.TargetFunctionName,
		egressBytes,
		limitBytes,
		h.cfg.TurnLimitGB,
		from.UTC().Format(time.RFC3339),
		to.UTC().Format(time.RFC3339),
	)

	_, err := h.sns.Publish(ctx, &sns.PublishInput{
		TopicArn: aws.String(h.cfg.KillswitchSNSTopicARN),
		Subject:  aws.String(subject),
		Message:  aws.String(body),
	})
	if err != nil {
		return fmt.Errorf("killswitch: publish sns notification: %w", err)
	}

	h.logger.Info("killswitch published sns notification",
		"topicArn", h.cfg.KillswitchSNSTopicARN,
		"targetFunction", h.cfg.TargetFunctionName,
	)
	return nil
}

// AWS SNS Publish requires Subject to be less than 100 ASCII characters (max 99).
func formatKillswitchSubject(targetFunction string) string {
	full := fmt.Sprintf("%s %s stopped (TURN limit exceeded)", killswitchSubjectTag, targetFunction)
	if len(full) <= maxSNSSubjectBytes {
		return full
	}
	return full[:maxSNSSubjectBytes]
}
