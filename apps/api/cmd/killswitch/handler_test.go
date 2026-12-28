package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awslambda "github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/sns"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	ssmtypes "github.com/aws/aws-sdk-go-v2/service/ssm/types"
)

type stubLambda struct {
	calls []*awslambda.PutFunctionConcurrencyInput
	err   error
}

func (s *stubLambda) PutFunctionConcurrency(_ context.Context, params *awslambda.PutFunctionConcurrencyInput, _ ...func(*awslambda.Options)) (*awslambda.PutFunctionConcurrencyOutput, error) {
	s.calls = append(s.calls, params)
	if s.err != nil {
		return nil, s.err
	}
	return &awslambda.PutFunctionConcurrencyOutput{
		ReservedConcurrentExecutions: params.ReservedConcurrentExecutions,
	}, nil
}

type stubSNS struct {
	calls []*sns.PublishInput
	err   error
}

func (s *stubSNS) Publish(_ context.Context, params *sns.PublishInput, _ ...func(*sns.Options)) (*sns.PublishOutput, error) {
	s.calls = append(s.calls, params)
	if s.err != nil {
		return nil, s.err
	}
	return &sns.PublishOutput{MessageId: aws.String("msg-1")}, nil
}

type stubCF struct {
	calls       int
	gotAccount  string
	gotFrom     time.Time
	gotTo       time.Time
	egressBytes int64
	err         error
}

func (s *stubCF) MonthlyTurnEgressBytes(_ context.Context, accountID string, _ SecretString, from time.Time, to time.Time) (int64, error) {
	s.calls++
	s.gotAccount = accountID
	s.gotFrom = from
	s.gotTo = to
	if s.err != nil {
		return 0, s.err
	}
	return s.egressBytes, nil
}

func makeSNSEventRecordsJSON(t *testing.T, records []map[string]any) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"Records": records})
	if err != nil {
		t.Fatalf("marshal sns event: %v", err)
	}
	return raw
}

func makeSNSEventJSON(t *testing.T, subject string, message string) json.RawMessage {
	t.Helper()
	return makeSNSEventRecordsJSON(t, []map[string]any{
		{
			"EventSource": "aws:sns",
			"Sns": map[string]any{
				"MessageId": "sns-msg-001",
				"TopicArn":  "arn:aws:sns:ap-northeast-1:123456789012:patto-dev-alerts",
				"Subject":   subject,
				"Message":   message,
			},
		},
	})
}

func makeScheduledEventJSON() json.RawMessage {
	return json.RawMessage(`{"version":"0","id":"evt-1","detail-type":"Scheduled Event","source":"aws.events","time":"2026-12-28T14:00:00Z","detail":{}}`)
}

func baseTestConfig() Config {
	return Config{
		TargetFunctionName:       "patto-dev-api",
		KillswitchSNSTopicARN:    "arn:aws:sns:ap-northeast-1:123456789012:patto-dev-alerts",
		CFAccountID:              "cf-acc-001",
		SSMCFAnalyticsTokenParam: "/patto/dev/cf-analytics-token",
		TurnLimitGB:              DefaultTurnLimitGB,
		CFGraphQLURL:             DefaultCFGraphQLURL,
		CFHTTPTimeout:            DefaultCFHTTPTimeout,
	}
}

func okSSMStub() *stubSSM {
	return &stubSSM{
		fn: func(_ context.Context, _ *ssm.GetParameterInput) (*ssm.GetParameterOutput, error) {
			return &ssm.GetParameterOutput{
				Parameter: &ssmtypes.Parameter{
					Type:  ssmtypes.ParameterTypeSecureString,
					Value: aws.String("cf-analytics-token-secret"),
				},
			}, nil
		},
	}
}

func TestNewHandlerValidation(t *testing.T) {
	cfg := baseTestConfig()
	if _, err := NewHandler(cfg, Dependencies{SSM: okSSMStub(), SNS: &stubSNS{}, CF: &stubCF{}}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig for nil Lambda, got %v", err)
	}
	if _, err := NewHandler(cfg, Dependencies{Lambda: &stubLambda{}, SNS: &stubSNS{}, CF: &stubCF{}}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig for nil SSM when CF enabled, got %v", err)
	}
	if _, err := NewHandler(cfg, Dependencies{Lambda: &stubLambda{}, SSM: okSSMStub(), SNS: &stubSNS{}}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig for nil CF when CF enabled, got %v", err)
	}
	if _, err := NewHandler(cfg, Dependencies{Lambda: &stubLambda{}, SSM: okSSMStub(), CF: &stubCF{}}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig for nil SNS when topic ARN set, got %v", err)
	}
}

func TestHandlerSNSEvents(t *testing.T) {
	t.Run("CloudWatch Alarm ALARM sets concurrency to 0", func(t *testing.T) {
		lambdaStub := &stubLambda{}
		snsStub := &stubSNS{}
		h, err := NewHandler(baseTestConfig(), Dependencies{
			Lambda: lambdaStub,
			SSM:    okSSMStub(),
			SNS:    snsStub,
			CF:     &stubCF{},
		})
		if err != nil {
			t.Fatalf("NewHandler: %v", err)
		}

		ev := makeSNSEventJSON(t,
			`ALARM: "patto-dev-api-invocations" in Asia Pacific (Tokyo)`,
			`{"AlarmName":"patto-dev-api-invocations","NewStateValue":"ALARM","OldStateValue":"OK"}`,
		)
		if err := h.Handle(context.Background(), ev); err != nil {
			t.Fatalf("Handle: %v", err)
		}
		if len(lambdaStub.calls) != 1 {
			t.Fatalf("PutFunctionConcurrency calls = %d, want 1", len(lambdaStub.calls))
		}
		if aws.ToString(lambdaStub.calls[0].FunctionName) != "patto-dev-api" || aws.ToInt32(lambdaStub.calls[0].ReservedConcurrentExecutions) != 0 {
			t.Fatalf("unexpected PutFunctionConcurrency input: %+v", lambdaStub.calls[0])
		}
		if len(snsStub.calls) != 0 {
			t.Fatalf("unexpected SNS publish on SNS trigger: %d", len(snsStub.calls))
		}
	})

	t.Run("CloudWatch Alarm OK and INSUFFICIENT_DATA do not stop lambda", func(t *testing.T) {
		for _, state := range []string{"OK", "INSUFFICIENT_DATA"} {
			lambdaStub := &stubLambda{}
			h, err := NewHandler(baseTestConfig(), Dependencies{
				Lambda: lambdaStub,
				SSM:    okSSMStub(),
				SNS:    &stubSNS{},
				CF:     &stubCF{},
			})
			if err != nil {
				t.Fatalf("NewHandler: %v", err)
			}

			ev := makeSNSEventJSON(t,
				state+`: "patto-budget-guard" in Asia Pacific (Tokyo)`,
				`{"AlarmName":"patto-budget-guard","NewStateValue":"`+state+`","NewStateReason":"Threshold Crossed: AWS Budgets recovery"}`,
			)
			if err := h.Handle(context.Background(), ev); err != nil {
				t.Fatalf("Handle(%s): %v", state, err)
			}
			if len(lambdaStub.calls) != 0 {
				t.Fatalf("state %s must not trigger PutFunctionConcurrency, got %d call(s)", state, len(lambdaStub.calls))
			}
		}
	})

	t.Run("AWS Budgets notification sets concurrency to 0", func(t *testing.T) {
		cases := []struct {
			name    string
			subject string
			message string
		}{
			{
				name:    "actual AWS Budgets threshold exceeded",
				subject: "AWS Budgets: patto-monthly-cost has exceeded your alert threshold",
				message: "AWS Budget Notification\nBudget Name: patto-monthly-cost\nBudgeted Amount: $10.00\nAlert Threshold: > $8.00\nACTUAL Amount: $8.20",
			},
			{
				name:    "forecasted AWS Budgets threshold exceeded",
				subject: "AWS Budgets: patto-monthly-cost is forecasted to exceed your alert threshold",
				message: "AWS Budget Notification\nBudget Name: patto-monthly-cost\nAlert Type: FORECASTED",
			},
			{
				name:    "body-only AWS Budgets notification",
				subject: "Cost Alert",
				message: "Budget Name: patto-monthly-cost\nBudgeted Amount: $10.00\nAlert Threshold: > $8.00",
			},
			{
				name:    "Japanese budget exceeded subject",
				subject: "予算超過アラート",
				message: "月額予算を超過しました",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				lambdaStub := &stubLambda{}
				h, err := NewHandler(baseTestConfig(), Dependencies{
					Lambda: lambdaStub,
					SSM:    okSSMStub(),
					SNS:    &stubSNS{},
					CF:     &stubCF{},
				})
				if err != nil {
					t.Fatalf("NewHandler: %v", err)
				}

				ev := makeSNSEventJSON(t, tc.subject, tc.message)
				if err := h.Handle(context.Background(), ev); err != nil {
					t.Fatalf("Handle: %v", err)
				}
				if len(lambdaStub.calls) != 1 || aws.ToInt32(lambdaStub.calls[0].ReservedConcurrentExecutions) != 0 {
					t.Fatalf("expected PutFunctionConcurrency(0), got %+v", lambdaStub.calls)
				}
			})
		}
	})

	t.Run("non-exceeding or unrelated SNS messages do not stop lambda", func(t *testing.T) {
		cases := []struct {
			name    string
			subject string
			message string
		}{
			{
				name:    "AWS Budgets setup test without exceed signal",
				subject: "AWS Budgets: setup verification",
				message: "This is a test notification for topic subscription.",
			},
			{
				name:    "AWS Budget monthly summary report",
				subject: "AWS Budget monthly report",
				message: "Budget Name: patto-monthly-cost\nBudgeted Amount: $10.00\nCurrent Spend: $1.20",
			},
			{
				name:    "Japanese negated budget subject",
				subject: "予算超過はありません",
				message: "今月は予算内です",
			},
			{
				name:    "Japanese recovery subject",
				subject: "予算超過から復旧しました",
				message: "通常運用に戻りました",
			},
			{
				name:    "unrelated plain notification",
				subject: "Deploy completed",
				message: "patto-dev-api deployment succeeded",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				lambdaStub := &stubLambda{}
				h, err := NewHandler(baseTestConfig(), Dependencies{
					Lambda: lambdaStub,
					SSM:    okSSMStub(),
					SNS:    &stubSNS{},
					CF:     &stubCF{},
				})
				if err != nil {
					t.Fatalf("NewHandler: %v", err)
				}

				ev := makeSNSEventJSON(t, tc.subject, tc.message)
				if err := h.Handle(context.Background(), ev); err != nil {
					t.Fatalf("Handle: %v", err)
				}
				if len(lambdaStub.calls) != 0 {
					t.Fatalf("%s must not trigger PutFunctionConcurrency, got %d call(s)", tc.name, len(lambdaStub.calls))
				}
			})
		}
	})

	t.Run("self [patto-killswitch] notification is skipped by subject or message prefix", func(t *testing.T) {
		cases := []struct {
			name    string
			subject string
			message string
		}{
			{
				name:    "subject tag",
				subject: "[patto-killswitch] patto-dev-api stopped (AWS Budgets exceeded)",
				message: `{"AlarmName":"test","NewStateValue":"ALARM"}`,
			},
			{
				name:    "message prefix tag without subject tag",
				subject: "AWS Budgets: exceeded alert threshold",
				message: "[patto-killswitch] Automatic stop executed for Lambda patto-dev-api.",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				lambdaStub := &stubLambda{}
				h, err := NewHandler(baseTestConfig(), Dependencies{
					Lambda: lambdaStub,
					SSM:    okSSMStub(),
					SNS:    &stubSNS{},
					CF:     &stubCF{},
				})
				if err != nil {
					t.Fatalf("NewHandler: %v", err)
				}

				ev := makeSNSEventJSON(t, tc.subject, tc.message)
				if err := h.Handle(context.Background(), ev); err != nil {
					t.Fatalf("Handle: %v", err)
				}
				if len(lambdaStub.calls) != 0 {
					t.Fatalf("self notification (%s) must be skipped, got %d call(s)", tc.name, len(lambdaStub.calls))
				}
			})
		}
	})

	t.Run("multi-record SNS batch skips OK/self and stops once on ALARM", func(t *testing.T) {
		lambdaStub := &stubLambda{}
		h, err := NewHandler(baseTestConfig(), Dependencies{
			Lambda: lambdaStub,
			SSM:    okSSMStub(),
			SNS:    &stubSNS{},
			CF:     &stubCF{},
		})
		if err != nil {
			t.Fatalf("NewHandler: %v", err)
		}

		ev := makeSNSEventRecordsJSON(t, []map[string]any{
			{
				"EventSource": "aws:sns",
				"Sns": map[string]any{
					"MessageId": "m-1",
					"Subject":   "[patto-killswitch] prior stop",
					"Message":   "self",
				},
			},
			{
				"EventSource": "aws:sns",
				"Sns": map[string]any{
					"MessageId": "m-2",
					"Subject":   "OK",
					"Message":   `{"AlarmName":"ok-alarm","NewStateValue":"OK"}`,
				},
			},
			{
				"EventSource": "aws:sns",
				"Sns": map[string]any{
					"MessageId": "m-3",
					"Subject":   "ALARM",
					"Message":   `{"AlarmName":"cost-spike","NewStateValue":"ALARM"}`,
				},
			},
			{
				"EventSource": "aws:sns",
				"Sns": map[string]any{
					"MessageId": "m-4",
					"Subject":   "ALARM",
					"Message":   `{"AlarmName":"second-alarm","NewStateValue":"ALARM"}`,
				},
			},
		})
		if err := h.Handle(context.Background(), ev); err != nil {
			t.Fatalf("Handle: %v", err)
		}
		if len(lambdaStub.calls) != 1 || aws.ToInt32(lambdaStub.calls[0].ReservedConcurrentExecutions) != 0 {
			t.Fatalf("expected exactly one PutFunctionConcurrency(0), got %d", len(lambdaStub.calls))
		}
	})

	t.Run("propagates PutFunctionConcurrency error on SNS trigger", func(t *testing.T) {
		boom := errors.New("lambda throttle api failed")
		h, err := NewHandler(baseTestConfig(), Dependencies{
			Lambda: &stubLambda{err: boom},
			SSM:    okSSMStub(),
			SNS:    &stubSNS{},
			CF:     &stubCF{},
		})
		if err != nil {
			t.Fatalf("NewHandler: %v", err)
		}

		ev := makeSNSEventJSON(t, "ALARM", `{"AlarmName":"spike","NewStateValue":"ALARM"}`)
		if err := h.Handle(context.Background(), ev); !errors.Is(err, boom) {
			t.Fatalf("expected wrapped lambda error, got %v", err)
		}
	})

	t.Run("dry run skips PutFunctionConcurrency on SNS trigger", func(t *testing.T) {
		cfg := baseTestConfig()
		cfg.DryRun = true
		lambdaStub := &stubLambda{}
		h, err := NewHandler(cfg, Dependencies{
			Lambda: lambdaStub,
			SSM:    okSSMStub(),
			SNS:    &stubSNS{},
			CF:     &stubCF{},
		})
		if err != nil {
			t.Fatalf("NewHandler: %v", err)
		}

		ev := makeSNSEventJSON(t,
			"AWS Budgets: patto-monthly-cost has exceeded your alert threshold",
			"AWS Budget Notification",
		)
		if err := h.Handle(context.Background(), ev); err != nil {
			t.Fatalf("Handle: %v", err)
		}
		if len(lambdaStub.calls) != 0 {
			t.Fatalf("dry run must not call PutFunctionConcurrency, got %d call(s)", len(lambdaStub.calls))
		}
	})
}

func TestHandlerScheduledCloudflareTurnCheck(t *testing.T) {
	fixedNow := time.Date(2026, 12, 28, 14, 30, 0, 0, time.UTC)
	fixedClock := func() time.Time { return fixedNow }

	t.Run("below 800GB does not stop lambda or notify", func(t *testing.T) {
		lambdaStub := &stubLambda{}
		snsStub := &stubSNS{}
		cfStub := &stubCF{egressBytes: 799_999_999_999}
		h, err := NewHandler(baseTestConfig(), Dependencies{
			Lambda: lambdaStub,
			SSM:    okSSMStub(),
			SNS:    snsStub,
			CF:     cfStub,
			Clock:  fixedClock,
		})
		if err != nil {
			t.Fatalf("NewHandler: %v", err)
		}

		if err := h.Handle(context.Background(), makeScheduledEventJSON()); err != nil {
			t.Fatalf("Handle: %v", err)
		}
		if cfStub.calls != 1 {
			t.Fatalf("cf calls = %d, want 1", cfStub.calls)
		}
		wantFrom := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
		if !cfStub.gotFrom.Equal(wantFrom) || !cfStub.gotTo.Equal(fixedNow) {
			t.Fatalf("unexpected query window: from=%s to=%s", cfStub.gotFrom, cfStub.gotTo)
		}
		if len(lambdaStub.calls) != 0 || len(snsStub.calls) != 0 {
			t.Fatalf("expected no stop/notify below limit, lambda=%d sns=%d", len(lambdaStub.calls), len(snsStub.calls))
		}
	})

	t.Run("at or above 800GB stops lambda and publishes one tagged SNS notification", func(t *testing.T) {
		lambdaStub := &stubLambda{}
		snsStub := &stubSNS{}
		cfStub := &stubCF{egressBytes: 800_000_000_000}
		h, err := NewHandler(baseTestConfig(), Dependencies{
			Lambda: lambdaStub,
			SSM:    okSSMStub(),
			SNS:    snsStub,
			CF:     cfStub,
			Clock:  fixedClock,
		})
		if err != nil {
			t.Fatalf("NewHandler: %v", err)
		}

		if err := h.Handle(context.Background(), makeScheduledEventJSON()); err != nil {
			t.Fatalf("Handle: %v", err)
		}
		if len(lambdaStub.calls) != 1 || aws.ToInt32(lambdaStub.calls[0].ReservedConcurrentExecutions) != 0 {
			t.Fatalf("expected PutFunctionConcurrency(0), got %+v", lambdaStub.calls)
		}
		if len(snsStub.calls) != 1 {
			t.Fatalf("SNS Publish calls = %d, want 1", len(snsStub.calls))
		}
		pub := snsStub.calls[0]
		subject := aws.ToString(pub.Subject)
		message := aws.ToString(pub.Message)
		if !strings.HasPrefix(subject, killswitchSubjectTag) {
			t.Fatalf("SNS Subject %q missing self-loop prefix %q", subject, killswitchSubjectTag)
		}
		if len(subject) >= 100 {
			t.Fatalf("SNS Subject length %d must be < 100", len(subject))
		}
		if aws.ToString(pub.TopicArn) != "arn:aws:sns:ap-northeast-1:123456789012:patto-dev-alerts" {
			t.Fatalf("unexpected TopicArn: %q", aws.ToString(pub.TopicArn))
		}

		loopEv := makeSNSEventJSON(t, subject, message)
		if err := h.Handle(context.Background(), loopEv); err != nil {
			t.Fatalf("Handle loop feedback: %v", err)
		}
		if len(lambdaStub.calls) != 1 {
			t.Fatalf("loop feedback triggered PutFunctionConcurrency again: total calls=%d", len(lambdaStub.calls))
		}
	})

	t.Run("long Lambda ARN target truncates SNS Subject to max 99 bytes while keeping loop tag", func(t *testing.T) {
		cfg := baseTestConfig()
		cfg.TargetFunctionName = "arn:aws:lambda:ap-northeast-1:123456789012:function:patto-dev-api-very-long-name"
		lambdaStub := &stubLambda{}
		snsStub := &stubSNS{}
		h, err := NewHandler(cfg, Dependencies{
			Lambda: lambdaStub,
			SSM:    okSSMStub(),
			SNS:    snsStub,
			CF:     &stubCF{egressBytes: 800_000_000_000},
			Clock:  fixedClock,
		})
		if err != nil {
			t.Fatalf("NewHandler: %v", err)
		}

		if err := h.Handle(context.Background(), makeScheduledEventJSON()); err != nil {
			t.Fatalf("Handle: %v", err)
		}
		if len(snsStub.calls) != 1 {
			t.Fatalf("SNS Publish calls = %d, want 1", len(snsStub.calls))
		}
		subject := aws.ToString(snsStub.calls[0].Subject)
		if len(subject) != maxSNSSubjectBytes || len(subject) >= 100 {
			t.Fatalf("truncated Subject length = %d, want %d (< 100)", len(subject), maxSNSSubjectBytes)
		}
		if !strings.HasPrefix(subject, killswitchSubjectTag) {
			t.Fatalf("truncated Subject %q lost self-loop prefix %q", subject, killswitchSubjectTag)
		}
	})

	t.Run("TURN exceeded without SNS topic ARN stops lambda and exits cleanly", func(t *testing.T) {
		cfg := baseTestConfig()
		cfg.KillswitchSNSTopicARN = ""
		lambdaStub := &stubLambda{}
		h, err := NewHandler(cfg, Dependencies{
			Lambda: lambdaStub,
			SSM:    okSSMStub(),
			CF:     &stubCF{egressBytes: 800_000_000_000},
			Clock:  fixedClock,
		})
		if err != nil {
			t.Fatalf("NewHandler: %v", err)
		}

		if err := h.Handle(context.Background(), makeScheduledEventJSON()); err != nil {
			t.Fatalf("Handle: %v", err)
		}
		if len(lambdaStub.calls) != 1 || aws.ToInt32(lambdaStub.calls[0].ReservedConcurrentExecutions) != 0 {
			t.Fatalf("expected PutFunctionConcurrency(0), got %+v", lambdaStub.calls)
		}
	})

	t.Run("SNS publish failure propagates error after stopping lambda", func(t *testing.T) {
		boom := errors.New("sns publish failed")
		lambdaStub := &stubLambda{}
		h, err := NewHandler(baseTestConfig(), Dependencies{
			Lambda: lambdaStub,
			SSM:    okSSMStub(),
			SNS:    &stubSNS{err: boom},
			CF:     &stubCF{egressBytes: 850_000_000_000},
			Clock:  fixedClock,
		})
		if err != nil {
			t.Fatalf("NewHandler: %v", err)
		}

		if err := h.Handle(context.Background(), makeScheduledEventJSON()); !errors.Is(err, boom) {
			t.Fatalf("expected wrapped SNS error, got %v", err)
		}
		if len(lambdaStub.calls) != 1 {
			t.Fatalf("expected lambda to have been stopped before SNS publish")
		}
	})

	t.Run("SSM or Cloudflare error fails without stopping lambda", func(t *testing.T) {
		ssmBoom := errors.New("ssm denied")
		lambdaStub := &stubLambda{}
		h1, err := NewHandler(baseTestConfig(), Dependencies{
			Lambda: lambdaStub,
			SSM: &stubSSM{
				fn: func(_ context.Context, _ *ssm.GetParameterInput) (*ssm.GetParameterOutput, error) {
					return nil, ssmBoom
				},
			},
			SNS:   &stubSNS{},
			CF:    &stubCF{egressBytes: 999_999_999_999},
			Clock: fixedClock,
		})
		if err != nil {
			t.Fatalf("NewHandler: %v", err)
		}
		if err = h1.Handle(context.Background(), makeScheduledEventJSON()); !errors.Is(err, ssmBoom) {
			t.Fatalf("expected SSM error, got %v", err)
		}
		if len(lambdaStub.calls) != 0 {
			t.Fatalf("SSM failure must not stop lambda")
		}

		cfBoom := errors.New("cf api down")
		lambdaStub2 := &stubLambda{}
		h2, err := NewHandler(baseTestConfig(), Dependencies{
			Lambda: lambdaStub2,
			SSM:    okSSMStub(),
			SNS:    &stubSNS{},
			CF:     &stubCF{err: cfBoom},
			Clock:  fixedClock,
		})
		if err != nil {
			t.Fatalf("NewHandler: %v", err)
		}
		if err = h2.Handle(context.Background(), makeScheduledEventJSON()); !errors.Is(err, cfBoom) {
			t.Fatalf("expected CF error, got %v", err)
		}
		if len(lambdaStub2.calls) != 0 {
			t.Fatalf("CF failure must not stop lambda")
		}
	})

	t.Run("incomplete cloudflare config logs warning and exits cleanly without stopping", func(t *testing.T) {
		incompleteConfigs := []struct {
			name      string
			accountID string
			paramName string
		}{
			{name: "both unset"},
			{name: "only account id set", accountID: "cf-acc-001"},
			{name: "only ssm param set", paramName: "/patto/dev/cf-analytics-token"},
		}
		for _, tc := range incompleteConfigs {
			t.Run(tc.name, func(t *testing.T) {
				cfg := Config{
					TargetFunctionName:       "patto-dev-api",
					CFAccountID:              tc.accountID,
					SSMCFAnalyticsTokenParam: tc.paramName,
					TurnLimitGB:              DefaultTurnLimitGB,
					CFGraphQLURL:             DefaultCFGraphQLURL,
					CFHTTPTimeout:            DefaultCFHTTPTimeout,
				}
				var logBuf bytes.Buffer
				lambdaStub := &stubLambda{}
				ssmStub := okSSMStub()
				cfStub := &stubCF{egressBytes: 999_999_999_999}
				h, err := NewHandler(cfg, Dependencies{
					Lambda: lambdaStub,
					SSM:    ssmStub,
					CF:     cfStub,
					Logger: slog.New(slog.NewJSONHandler(&logBuf, nil)),
				})
				if err != nil {
					t.Fatalf("NewHandler: %v", err)
				}

				if err := h.Handle(context.Background(), makeScheduledEventJSON()); err != nil {
					t.Fatalf("Handle: %v", err)
				}
				if len(lambdaStub.calls) != 0 || ssmStub.calls != 0 || cfStub.calls != 0 {
					t.Fatalf("expected no external calls when CF config incomplete: lambda=%d ssm=%d cf=%d", len(lambdaStub.calls), ssmStub.calls, cfStub.calls)
				}
				if !strings.Contains(logBuf.String(), `"level":"WARN"`) {
					t.Fatalf("expected warning log, got: %s", logBuf.String())
				}
			})
		}
	})

	t.Run("dry run skips PutFunctionConcurrency and SNS notification on TURN limit exceeded", func(t *testing.T) {
		cfg := baseTestConfig()
		cfg.DryRun = true
		lambdaStub := &stubLambda{}
		snsStub := &stubSNS{}
		cfStub := &stubCF{egressBytes: 900_000_000_000}
		h, err := NewHandler(cfg, Dependencies{
			Lambda: lambdaStub,
			SSM:    okSSMStub(),
			SNS:    snsStub,
			CF:     cfStub,
			Clock:  fixedClock,
		})
		if err != nil {
			t.Fatalf("NewHandler: %v", err)
		}

		if err := h.Handle(context.Background(), makeScheduledEventJSON()); err != nil {
			t.Fatalf("Handle: %v", err)
		}
		if len(lambdaStub.calls) != 0 || len(snsStub.calls) != 0 {
			t.Fatalf("dry run must skip stop and notify, got lambda=%d sns=%d", len(lambdaStub.calls), len(snsStub.calls))
		}
	})

	t.Run("lambda stop error prevents false SNS notification", func(t *testing.T) {
		lambdaStub := &stubLambda{err: errors.New("access denied")}
		snsStub := &stubSNS{}
		cfStub := &stubCF{egressBytes: 850_000_000_000}
		h, err := NewHandler(baseTestConfig(), Dependencies{
			Lambda: lambdaStub,
			SSM:    okSSMStub(),
			SNS:    snsStub,
			CF:     cfStub,
			Clock:  fixedClock,
		})
		if err != nil {
			t.Fatalf("NewHandler: %v", err)
		}

		if err := h.Handle(context.Background(), makeScheduledEventJSON()); err == nil {
			t.Fatalf("expected error when PutFunctionConcurrency fails")
		}
		if len(snsStub.calls) != 0 {
			t.Fatalf("must not publish stopped notification when PutFunctionConcurrency failed")
		}
	})

	t.Run("unsupported event returns error without stopping lambda", func(t *testing.T) {
		lambdaStub := &stubLambda{}
		h, err := NewHandler(baseTestConfig(), Dependencies{
			Lambda: lambdaStub,
			SSM:    okSSMStub(),
			SNS:    &stubSNS{},
			CF:     &stubCF{},
		})
		if err != nil {
			t.Fatalf("NewHandler: %v", err)
		}

		if err := h.Handle(context.Background(), json.RawMessage(`{"hello":"world"}`)); !errors.Is(err, ErrUnsupportedEvent) {
			t.Fatalf("expected ErrUnsupportedEvent, got %v", err)
		}
		if len(lambdaStub.calls) != 0 {
			t.Fatalf("unsupported event must not stop lambda")
		}
	})
}

func TestRunWithStartupPaths(t *testing.T) {
	t.Run("missing required env returns non-zero without starting lambda", func(t *testing.T) {
		called := false
		code := runWith(mapEnv(map[string]string{}), func(_ any) {
			called = true
		})
		if code == 0 || called {
			t.Fatalf("expected non-zero exit without starting lambda, code=%d called=%v", code, called)
		}
	})

	t.Run("valid env initializes handler and invokes startFn", func(t *testing.T) {
		var started any
		code := runWith(mapEnv(map[string]string{
			EnvTargetFunctionName: "patto-dev-api",
			EnvAWSRegion:          "ap-northeast-1",
		}), func(h any) {
			started = h
		})
		if code != 0 || started == nil {
			t.Fatalf("expected exit 0 with handler, code=%d started=%v", code, started)
		}
	})
}
