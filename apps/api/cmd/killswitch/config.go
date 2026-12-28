package main

import (
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	EnvTargetFunctionName    = "PATTO_TARGET_FUNCTION_NAME"
	EnvKillswitchSNSTopicARN = "PATTO_KILLSWITCH_SNS_TOPIC_ARN"
	EnvCFAccountID           = "PATTO_CF_ACCOUNT_ID"
	EnvSSMCFAnalyticsParam   = "PATTO_SSM_CF_ANALYTICS_TOKEN_PARAM"
	EnvTurnLimitGB           = "PATTO_TURN_LIMIT_GB"
	EnvCFGraphQLURL          = "PATTO_CF_GRAPHQL_URL"
	EnvCFHTTPTimeoutMS       = "PATTO_CF_HTTP_TIMEOUT_MS"
	EnvDryRun                = "PATTO_DRY_RUN"
	EnvAWSRegion             = "AWS_REGION"
	EnvSelfFunctionName      = "AWS_LAMBDA_FUNCTION_NAME"

	DefaultTurnLimitGB  = 800
	MinTurnLimitGB      = 1
	MaxTurnLimitGB      = 1000
	BytesPerDecimalGB   = int64(1_000_000_000)
	DefaultCFGraphQLURL = "https://api.cloudflare.com/client/v4/graphql"

	DefaultCFHTTPTimeoutMS = int64(10000)
	MinCFHTTPTimeoutMS     = int64(1)
	MaxCFHTTPTimeoutMS     = int64(30000)
	DefaultCFHTTPTimeout   = time.Duration(DefaultCFHTTPTimeoutMS) * time.Millisecond
	MaxCFHTTPTimeout       = time.Duration(MaxCFHTTPTimeoutMS) * time.Millisecond
)

var ErrInvalidConfig = errors.New("killswitch: invalid config")

type Config struct {
	TargetFunctionName       string
	KillswitchSNSTopicARN    string
	CFAccountID              string
	SSMCFAnalyticsTokenParam string
	TurnLimitGB              int
	CFGraphQLURL             string
	CFHTTPTimeout            time.Duration
	DryRun                   bool
	AWSRegion                string
}

func LoadConfig(getenv func(string) string) (Config, error) {
	if getenv == nil {
		return Config{}, fmt.Errorf("%w: getenv is required", ErrInvalidConfig)
	}

	readEnv := func(key string) string {
		return strings.TrimSpace(getenv(key))
	}

	cfg := Config{
		TargetFunctionName:       readEnv(EnvTargetFunctionName),
		KillswitchSNSTopicARN:    readEnv(EnvKillswitchSNSTopicARN),
		CFAccountID:              readEnv(EnvCFAccountID),
		SSMCFAnalyticsTokenParam: readEnv(EnvSSMCFAnalyticsParam),
		TurnLimitGB:              DefaultTurnLimitGB,
		CFGraphQLURL:             DefaultCFGraphQLURL,
		CFHTTPTimeout:            DefaultCFHTTPTimeout,
		AWSRegion:                readEnv(EnvAWSRegion),
	}

	if rawLimit := readEnv(EnvTurnLimitGB); rawLimit != "" {
		limitGB, err := strconv.Atoi(rawLimit)
		if err != nil {
			return Config{}, fmt.Errorf("%w: %s must be an integer", ErrInvalidConfig, EnvTurnLimitGB)
		}
		if limitGB < MinTurnLimitGB || limitGB > MaxTurnLimitGB {
			return Config{}, fmt.Errorf("%w: %s must be between %d and %d", ErrInvalidConfig, EnvTurnLimitGB, MinTurnLimitGB, MaxTurnLimitGB)
		}
		cfg.TurnLimitGB = limitGB
	}

	if rawURL := readEnv(EnvCFGraphQLURL); rawURL != "" {
		normalized, err := normalizeHTTPSURL(rawURL)
		if err != nil {
			return Config{}, fmt.Errorf("%w: %s: %w", ErrInvalidConfig, EnvCFGraphQLURL, err)
		}
		cfg.CFGraphQLURL = normalized
	}

	if rawTimeout := readEnv(EnvCFHTTPTimeoutMS); rawTimeout != "" {
		ms, err := strconv.ParseInt(rawTimeout, 10, 64)
		if err != nil {
			return Config{}, fmt.Errorf("%w: %s must be an integer", ErrInvalidConfig, EnvCFHTTPTimeoutMS)
		}
		if ms < MinCFHTTPTimeoutMS || ms > MaxCFHTTPTimeoutMS {
			return Config{}, fmt.Errorf("%w: %s must be between %d and %d", ErrInvalidConfig, EnvCFHTTPTimeoutMS, MinCFHTTPTimeoutMS, MaxCFHTTPTimeoutMS)
		}
		cfg.CFHTTPTimeout = time.Duration(ms) * time.Millisecond
	}

	if rawDryRun := readEnv(EnvDryRun); rawDryRun != "" {
		switch rawDryRun {
		case "true":
			cfg.DryRun = true
		case "false":
			cfg.DryRun = false
		default:
			return Config{}, fmt.Errorf("%w: %s must be \"true\" or \"false\"", ErrInvalidConfig, EnvDryRun)
		}
	}

	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	if selfName := readEnv(EnvSelfFunctionName); selfName != "" && isSelfTargetFunction(cfg.TargetFunctionName, selfName) {
		return Config{}, fmt.Errorf("%w: %s must not target this killswitch function itself", ErrInvalidConfig, EnvTargetFunctionName)
	}
	return cfg, nil
}

func (c Config) Validate() error {
	if !isValidFunctionName(c.TargetFunctionName) {
		return fmt.Errorf("%w: %s is required and must be a valid function name or ARN", ErrInvalidConfig, EnvTargetFunctionName)
	}
	if c.KillswitchSNSTopicARN != "" && !isValidSNSTopicARN(c.KillswitchSNSTopicARN) {
		return fmt.Errorf("%w: %s must be a valid SNS topic ARN", ErrInvalidConfig, EnvKillswitchSNSTopicARN)
	}
	if c.CFAccountID != "" && !isValidAccountID(c.CFAccountID) {
		return fmt.Errorf("%w: %s is invalid", ErrInvalidConfig, EnvCFAccountID)
	}
	if c.SSMCFAnalyticsTokenParam != "" && !isValidSSMParamName(c.SSMCFAnalyticsTokenParam) {
		return fmt.Errorf("%w: %s is invalid", ErrInvalidConfig, EnvSSMCFAnalyticsParam)
	}
	if c.TurnLimitGB < MinTurnLimitGB || c.TurnLimitGB > MaxTurnLimitGB {
		return fmt.Errorf("%w: %s must be between %d and %d", ErrInvalidConfig, EnvTurnLimitGB, MinTurnLimitGB, MaxTurnLimitGB)
	}
	if _, err := normalizeHTTPSURL(c.CFGraphQLURL); err != nil {
		return fmt.Errorf("%w: %s: %w", ErrInvalidConfig, EnvCFGraphQLURL, err)
	}
	if c.CFHTTPTimeout < time.Duration(MinCFHTTPTimeoutMS)*time.Millisecond || c.CFHTTPTimeout > MaxCFHTTPTimeout {
		return fmt.Errorf("%w: %s must be between %dms and %dms", ErrInvalidConfig, EnvCFHTTPTimeoutMS, MinCFHTTPTimeoutMS, MaxCFHTTPTimeoutMS)
	}
	return nil
}

func (c Config) TurnLimitBytes() int64 {
	return int64(c.TurnLimitGB) * BytesPerDecimalGB
}

func (c Config) CFCheckEnabled() bool {
	return c.CFAccountID != "" && c.SSMCFAnalyticsTokenParam != ""
}

func normalizeHTTPSURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed != raw || strings.ContainsAny(trimmed, "?#") {
		return "", errors.New("endpoint must be a clean https URL without query or fragment")
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return "", errors.New("invalid url")
	}
	if !strings.EqualFold(parsed.Scheme, "https") || parsed.Hostname() == "" || parsed.User != nil || parsed.ForceQuery || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", errors.New("endpoint must use https without credentials, query, or fragment")
	}
	parsed.Scheme = "https"
	return parsed.String(), nil
}

func isValidFunctionName(name string) bool {
	if name == "" || strings.TrimSpace(name) != name || len(name) > 256 {
		return false
	}
	return isPrintableASCIINoSpace(name)
}

func isValidSNSTopicARN(raw string) bool {
	if raw == "" || strings.TrimSpace(raw) != raw || len(raw) > 512 || !isPrintableASCIINoSpace(raw) {
		return false
	}
	parts := strings.Split(raw, ":")
	if len(parts) != 6 {
		return false
	}
	return parts[0] == "arn" && parts[1] != "" && parts[2] == "sns" && parts[3] != "" && parts[4] != "" && parts[5] != ""
}

func isValidAccountID(raw string) bool {
	if raw == "" || strings.TrimSpace(raw) != raw || len(raw) > 128 {
		return false
	}
	if strings.ContainsAny(raw, "/\\?#") {
		return false
	}
	return isPrintableASCIINoSpace(raw)
}

func isValidSSMParamName(name string) bool {
	if name == "" || strings.TrimSpace(name) != name || len(name) > 2048 {
		return false
	}
	return isPrintableASCIINoSpace(name)
}

func isSelfTargetFunction(target string, selfName string) bool {
	if target == selfName {
		return true
	}
	const marker = ":function:"
	idx := strings.Index(target, marker)
	if idx == -1 {
		return false
	}
	rest := target[idx+len(marker):]
	if rest == selfName {
		return true
	}
	return strings.HasPrefix(rest, selfName+":")
}

func isPrintableASCIINoSpace(s string) bool {
	for i := range len(s) {
		if s[i] < 0x21 || s[i] > 0x7e {
			return false
		}
	}
	return true
}
