package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/apigatewaymanagementapi"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/ssm"

	"github.com/Keita-0025/patto/apps/api/internal/adapter/apigw"
	"github.com/Keita-0025/patto/apps/api/internal/adapter/ddb"
	"github.com/Keita-0025/patto/apps/api/internal/adapter/turn"
	"github.com/Keita-0025/patto/apps/api/internal/adapter/turnstile"
	"github.com/Keita-0025/patto/apps/api/internal/call"
	"github.com/Keita-0025/patto/apps/api/internal/safety"
)

const (
	EnvTableName         = "PATTO_TABLE_NAME"
	EnvTurnKeyID         = "PATTO_TURN_KEY_ID"
	EnvSSMTurnParam      = "PATTO_SSM_TURN_TOKEN_PARAM"
	EnvAPIGWEndpoint     = "PATTO_APIGW_ENDPOINT"
	EnvTurnTTLSeconds    = "PATTO_TURN_TTL_SECONDS"
	EnvTurnHTTPTimeoutMS = "PATTO_TURN_HTTP_TIMEOUT_MS"
	EnvTurnBaseURL       = "PATTO_TURN_BASE_URL"
	EnvAWSRegion         = "AWS_REGION"
	EnvAllowedOrigins    = "PATTO_ALLOWED_ORIGINS"
	EnvSSMTurnstileParam = "PATTO_SSM_TURNSTILE_SECRET_PARAM"
	EnvTurnstileHostname = "PATTO_TURNSTILE_HOSTNAME"
	EnvTurnstileAction   = "PATTO_TURNSTILE_ACTION"
	EnvTurnRateLimitUser = "PATTO_TURN_RATE_LIMIT_USER"
	EnvTurnRateLimitRoom = "PATTO_TURN_RATE_LIMIT_ROOM"

	legacyEnvTableName         = "DYNAMODB_TABLE"
	legacyEnvTurnKeyID         = "TURN_KEY_ID"
	legacyEnvSSMTurnParam      = "TURN_API_TOKEN_SSM_PARAM"
	legacyEnvSSMTurnstileParam = "TURNSTILE_SECRET_SSM_PARAM"

	DefaultTurnRateLimitUser = 5
	DefaultTurnRateLimitRoom = 10
	DefaultTurnRateWindow    = 10 * time.Minute

	maxTurnHTTPTimeout = 30 * time.Second
	maxTurnRateLimit   = 10000
)

var (
	ErrInvalidConfig = errors.New("lambda: invalid config")
	ErrEmptySecret   = errors.New("lambda: ssm parameter value is empty")
)

type SSMAPI interface {
	GetParameter(ctx context.Context, params *ssm.GetParameterInput, optFns ...func(*ssm.Options)) (*ssm.GetParameterOutput, error)
}

var _ SSMAPI = (*ssm.Client)(nil)

type Config struct {
	TableName         string
	TurnKeyID         string
	SSMTurnParam      string
	APIGWEndpoint     string
	TurnTTLSeconds    int
	TurnHTTPTimeout   time.Duration
	TurnBaseURL       string
	AWSRegion         string
	AllowedOrigins    []string
	SSMTurnstileParam string
	TurnstileHostname string
	TurnstileAction   string
	TurnRateLimitUser int
	TurnRateLimitRoom int
}

func LoadConfig(getenv func(string) string) (Config, error) {
	if getenv == nil {
		return Config{}, fmt.Errorf("%w: getenv is required", ErrInvalidConfig)
	}

	readEnv := func(primary, fallback string) string {
		if v := strings.TrimSpace(getenv(primary)); v != "" {
			return v
		}
		if fallback != "" {
			return strings.TrimSpace(getenv(fallback))
		}
		return ""
	}

	cfg := Config{
		TableName:         readEnv(EnvTableName, legacyEnvTableName),
		TurnKeyID:         readEnv(EnvTurnKeyID, legacyEnvTurnKeyID),
		SSMTurnParam:      readEnv(EnvSSMTurnParam, legacyEnvSSMTurnParam),
		APIGWEndpoint:     readEnv(EnvAPIGWEndpoint, ""),
		TurnTTLSeconds:    turn.DefaultTTLSeconds,
		TurnHTTPTimeout:   turn.DefaultHTTPTimeout,
		TurnBaseURL:       readEnv(EnvTurnBaseURL, ""),
		AWSRegion:         readEnv(EnvAWSRegion, ""),
		SSMTurnstileParam: readEnv(EnvSSMTurnstileParam, legacyEnvSSMTurnstileParam),
		TurnstileHostname: readEnv(EnvTurnstileHostname, ""),
		TurnstileAction:   readEnv(EnvTurnstileAction, ""),
		TurnRateLimitUser: DefaultTurnRateLimitUser,
		TurnRateLimitRoom: DefaultTurnRateLimitRoom,
	}

	if rawOrigins := readEnv(EnvAllowedOrigins, ""); rawOrigins != "" {
		origins, err := parseAllowedOrigins(rawOrigins)
		if err != nil {
			return Config{}, fmt.Errorf("%w: %s: %w", ErrInvalidConfig, EnvAllowedOrigins, err)
		}
		cfg.AllowedOrigins = origins
	}

	if rawTTL := readEnv(EnvTurnTTLSeconds, ""); rawTTL != "" {
		ttl, err := strconv.Atoi(rawTTL)
		if err != nil {
			return Config{}, fmt.Errorf("%w: %s must be an integer", ErrInvalidConfig, EnvTurnTTLSeconds)
		}
		cfg.TurnTTLSeconds = ttl
	}

	if rawTimeout := readEnv(EnvTurnHTTPTimeoutMS, ""); rawTimeout != "" {
		ms, err := strconv.Atoi(rawTimeout)
		if err != nil {
			return Config{}, fmt.Errorf("%w: %s must be an integer", ErrInvalidConfig, EnvTurnHTTPTimeoutMS)
		}
		if ms < 1 || ms > int(maxTurnHTTPTimeout/time.Millisecond) {
			return Config{}, fmt.Errorf("%w: %s must be between 1ms and %s", ErrInvalidConfig, EnvTurnHTTPTimeoutMS, maxTurnHTTPTimeout)
		}
		cfg.TurnHTTPTimeout = time.Duration(ms) * time.Millisecond
	}

	if rawUserLimit := readEnv(EnvTurnRateLimitUser, ""); rawUserLimit != "" {
		limit, err := strconv.Atoi(rawUserLimit)
		if err != nil || limit < 1 || limit > maxTurnRateLimit {
			return Config{}, fmt.Errorf("%w: %s must be between 1 and %d", ErrInvalidConfig, EnvTurnRateLimitUser, maxTurnRateLimit)
		}
		cfg.TurnRateLimitUser = limit
	}

	if rawRoomLimit := readEnv(EnvTurnRateLimitRoom, ""); rawRoomLimit != "" {
		limit, err := strconv.Atoi(rawRoomLimit)
		if err != nil || limit < 2 || limit > maxTurnRateLimit {
			return Config{}, fmt.Errorf("%w: %s must be between 2 and %d", ErrInvalidConfig, EnvTurnRateLimitRoom, maxTurnRateLimit)
		}
		cfg.TurnRateLimitRoom = limit
	}

	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func (c Config) Validate() error {
	if strings.TrimSpace(c.TableName) == "" {
		return fmt.Errorf("%w: %s is required", ErrInvalidConfig, EnvTableName)
	}
	if strings.TrimSpace(c.TurnKeyID) == "" {
		return fmt.Errorf("%w: %s is required", ErrInvalidConfig, EnvTurnKeyID)
	}
	if !isValidSSMParamName(c.SSMTurnParam) {
		return fmt.Errorf("%w: %s is invalid", ErrInvalidConfig, EnvSSMTurnParam)
	}
	if c.SSMTurnstileParam != "" && !isValidSSMParamName(c.SSMTurnstileParam) {
		return fmt.Errorf("%w: %s is invalid", ErrInvalidConfig, EnvSSMTurnstileParam)
	}
	if c.TurnTTLSeconds < turn.MinTTLSeconds || c.TurnTTLSeconds > turn.MaxTTLSeconds {
		return fmt.Errorf("%w: %w", ErrInvalidConfig, turn.ErrInvalidTTL)
	}
	if c.TurnHTTPTimeout <= 0 || c.TurnHTTPTimeout > maxTurnHTTPTimeout {
		return fmt.Errorf("%w: %s must be between 1ms and %s", ErrInvalidConfig, EnvTurnHTTPTimeoutMS, maxTurnHTTPTimeout)
	}
	if c.APIGWEndpoint != "" {
		if _, err := normalizeHTTPSURL(c.APIGWEndpoint); err != nil {
			return fmt.Errorf("%w: %s: %w", ErrInvalidConfig, EnvAPIGWEndpoint, err)
		}
	}
	if c.TurnBaseURL != "" {
		if _, err := normalizeHTTPSURL(c.TurnBaseURL); err != nil {
			return fmt.Errorf("%w: %s: %w", ErrInvalidConfig, EnvTurnBaseURL, err)
		}
	}
	for _, rawOrigin := range c.AllowedOrigins {
		if _, err := normalizeOrigin(rawOrigin); err != nil {
			return fmt.Errorf("%w: %s: %w", ErrInvalidConfig, EnvAllowedOrigins, err)
		}
	}
	if c.TurnstileHostname != "" && (!isValidHeaderToken(c.TurnstileHostname) || strings.ContainsAny(c.TurnstileHostname, "/:?#")) {
		return fmt.Errorf("%w: %s is invalid", ErrInvalidConfig, EnvTurnstileHostname)
	}
	if c.TurnstileAction != "" && !isValidHeaderToken(c.TurnstileAction) {
		return fmt.Errorf("%w: %s is invalid", ErrInvalidConfig, EnvTurnstileAction)
	}
	if c.TurnRateLimitUser < 0 || c.TurnRateLimitUser > maxTurnRateLimit {
		return fmt.Errorf("%w: %s must be between 1 and %d", ErrInvalidConfig, EnvTurnRateLimitUser, maxTurnRateLimit)
	}
	if c.TurnRateLimitRoom < 0 || c.TurnRateLimitRoom == 1 || c.TurnRateLimitRoom > maxTurnRateLimit {
		return fmt.Errorf("%w: %s must be between 2 and %d", ErrInvalidConfig, EnvTurnRateLimitRoom, maxTurnRateLimit)
	}
	return nil
}

func (c Config) effectiveTurnRateLimitUser() int {
	if c.TurnRateLimitUser <= 0 {
		return DefaultTurnRateLimitUser
	}
	return c.TurnRateLimitUser
}

func (c Config) effectiveTurnRateLimitRoom() int {
	if c.TurnRateLimitRoom <= 0 {
		return DefaultTurnRateLimitRoom
	}
	return c.TurnRateLimitRoom
}

type CachedSecretLoader struct {
	client    SSMAPI
	paramName string

	mu     sync.Mutex
	loaded bool
	cached turn.SecretString
}

func (l *CachedSecretLoader) String() string {
	if l == nil {
		return "CachedSecretLoader<nil>"
	}
	return fmt.Sprintf("CachedSecretLoader{paramName:%q, cached:[REDACTED]}", l.paramName)
}

func (l *CachedSecretLoader) GoString() string {
	return l.String()
}

func (l *CachedSecretLoader) LogValue() slog.Value {
	return slog.StringValue(l.String())
}

func NewCachedSecretLoader(client SSMAPI, paramName string) (*CachedSecretLoader, error) {
	if client == nil {
		return nil, fmt.Errorf("%w: ssm client is required", ErrInvalidConfig)
	}
	trimmed := strings.TrimSpace(paramName)
	if !isValidSSMParamName(trimmed) {
		return nil, fmt.Errorf("%w: invalid ssm parameter name", ErrInvalidConfig)
	}
	return &CachedSecretLoader{
		client:    client,
		paramName: trimmed,
	}, nil
}

func (l *CachedSecretLoader) Load(ctx context.Context) (turn.SecretString, error) {
	if l == nil || l.client == nil {
		return turn.SecretString{}, ErrInvalidConfig
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	if l.loaded {
		return l.cached, nil
	}

	raw, err := fetchSSMSecret(ctx, l.client, l.paramName)
	if err != nil {
		return turn.SecretString{}, err
	}

	secret := turn.NewSecretString(raw)
	l.cached = secret
	l.loaded = true
	return secret, nil
}

func fetchSSMSecret(ctx context.Context, client SSMAPI, paramName string) (string, error) {
	out, err := client.GetParameter(ctx, &ssm.GetParameterInput{
		Name:           aws.String(paramName),
		WithDecryption: aws.Bool(true),
	})
	if err != nil {
		return "", fmt.Errorf("lambda: fetch ssm parameter %s: %w", paramName, err)
	}
	if out == nil || out.Parameter == nil || out.Parameter.Value == nil {
		return "", ErrEmptySecret
	}

	raw := *out.Parameter.Value
	if strings.TrimSpace(raw) == "" || strings.ContainsAny(raw, "\r\n\x00") {
		return "", ErrEmptySecret
	}
	return raw, nil
}

type Dependencies struct {
	DDB                 ddb.API
	SSM                 SSMAPI
	APIGW               apigw.ConnectionPoster
	APIGWFactory        func(endpoint string) (apigw.ConnectionPoster, error)
	TurnHTTPClient      *http.Client
	TurnRateLimiter     turn.RateLimiter
	TurnstileHTTPClient *http.Client
	TurnstileVerifier   turnstile.Verifier
	Clock               func() time.Time
}

func NewAWSDependencies(ctx context.Context, cfg Config) (Dependencies, error) {
	var loadOpts []func(*awsconfig.LoadOptions) error
	if cfg.AWSRegion != "" {
		loadOpts = append(loadOpts, awsconfig.WithRegion(cfg.AWSRegion))
	}

	awsCfg, err := awsconfig.LoadDefaultConfig(ctx, loadOpts...)
	if err != nil {
		return Dependencies{}, fmt.Errorf("lambda: load aws config: %w", err)
	}

	apigwFactory := func(endpoint string) (apigw.ConnectionPoster, error) {
		normalized, normErr := normalizeHTTPSURL(endpoint)
		if normErr != nil {
			return nil, normErr
		}
		return apigatewaymanagementapi.NewFromConfig(awsCfg, func(o *apigatewaymanagementapi.Options) {
			o.BaseEndpoint = aws.String(normalized)
		}), nil
	}

	var defaultPoster apigw.ConnectionPoster
	if cfg.APIGWEndpoint != "" {
		defaultPoster, err = apigwFactory(cfg.APIGWEndpoint)
		if err != nil {
			return Dependencies{}, fmt.Errorf("lambda: init apigw client: %w", err)
		}
	}

	return Dependencies{
		DDB:          dynamodb.NewFromConfig(awsCfg),
		SSM:          ssm.NewFromConfig(awsCfg),
		APIGW:        defaultPoster,
		APIGWFactory: apigwFactory,
	}, nil
}

type App struct {
	Config          Config
	DDBClient       ddb.API
	Store           *ddb.Store
	Turn            call.Provider
	Turnstile       turnstile.Verifier
	Notifier        *apigw.Notifier
	TokenLoader     *CachedSecretLoader
	TurnUserLimiter *safety.RateLimiter
	TurnRoomLimiter *safety.RateLimiter
	Clock           func() time.Time

	apigwFactory  func(endpoint string) (apigw.ConnectionPoster, error)
	notifierMu    sync.Mutex
	notifierCache map[string]*apigw.Notifier
}

func InitApp(ctx context.Context, cfg Config, deps Dependencies) (*App, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if deps.DDB == nil {
		return nil, fmt.Errorf("%w: ddb client is required", ErrInvalidConfig)
	}
	if deps.SSM == nil {
		return nil, fmt.Errorf("%w: ssm client is required", ErrInvalidConfig)
	}

	tokenLoader, err := NewCachedSecretLoader(deps.SSM, cfg.SSMTurnParam)
	if err != nil {
		return nil, err
	}
	turnToken, err := tokenLoader.Load(ctx)
	if err != nil {
		return nil, err
	}

	turnClient, err := turn.NewClient(turn.Config{
		KeyID:       cfg.TurnKeyID,
		APIToken:    turnToken,
		BaseURL:     cfg.TurnBaseURL,
		TTLSeconds:  cfg.TurnTTLSeconds,
		Timeout:     cfg.TurnHTTPTimeout,
		HTTPClient:  deps.TurnHTTPClient,
		RateLimiter: deps.TurnRateLimiter,
	})
	if err != nil {
		return nil, fmt.Errorf("lambda: init turn client: %w", err)
	}

	turnstileVerifier, err := initTurnstileVerifier(ctx, cfg, deps)
	if err != nil {
		return nil, err
	}

	var storeOpts []ddb.Option
	if deps.Clock != nil {
		storeOpts = append(storeOpts, ddb.WithClock(deps.Clock))
	}
	store, err := ddb.NewStore(deps.DDB, cfg.TableName, storeOpts...)
	if err != nil {
		return nil, fmt.Errorf("lambda: init ddb store: %w", err)
	}

	var defaultNotifier *apigw.Notifier
	notifierCache := make(map[string]*apigw.Notifier)
	if deps.APIGW != nil {
		defaultNotifier, err = apigw.NewNotifier(deps.APIGW)
		if err != nil {
			return nil, fmt.Errorf("lambda: init apigw notifier: %w", err)
		}
		if cfg.APIGWEndpoint != "" {
			if norm, normErr := normalizeHTTPSURL(cfg.APIGWEndpoint); normErr == nil {
				notifierCache[norm] = defaultNotifier
			}
		}
	} else if cfg.APIGWEndpoint != "" {
		if deps.APIGWFactory == nil {
			return nil, fmt.Errorf("%w: apigw client or factory is required when %s is set", ErrInvalidConfig, EnvAPIGWEndpoint)
		}
		norm, normErr := normalizeHTTPSURL(cfg.APIGWEndpoint)
		if normErr != nil {
			return nil, fmt.Errorf("%w: %s: %w", ErrInvalidConfig, EnvAPIGWEndpoint, normErr)
		}
		poster, posterErr := deps.APIGWFactory(norm)
		if posterErr != nil {
			return nil, fmt.Errorf("lambda: init apigw poster: %w", posterErr)
		}
		defaultNotifier, err = apigw.NewNotifier(poster)
		if err != nil {
			return nil, fmt.Errorf("lambda: init apigw notifier: %w", err)
		}
		notifierCache[norm] = defaultNotifier
	}

	normalizedOrigins := make([]string, 0, len(cfg.AllowedOrigins))
	for _, rawOrigin := range cfg.AllowedOrigins {
		normOrigin, normErr := normalizeOrigin(rawOrigin)
		if normErr != nil {
			return nil, fmt.Errorf("%w: %s: %w", ErrInvalidConfig, EnvAllowedOrigins, normErr)
		}
		normalizedOrigins = append(normalizedOrigins, normOrigin)
	}
	cfg.AllowedOrigins = normalizedOrigins
	cfg.TurnRateLimitUser = cfg.effectiveTurnRateLimitUser()
	cfg.TurnRateLimitRoom = cfg.effectiveTurnRateLimitRoom()

	return &App{
		Config:          cfg,
		DDBClient:       deps.DDB,
		Store:           store,
		Turn:            turnClient,
		Turnstile:       turnstileVerifier,
		Notifier:        defaultNotifier,
		TokenLoader:     tokenLoader,
		TurnUserLimiter: safety.NewRateLimiter(cfg.TurnRateLimitUser, DefaultTurnRateWindow),
		TurnRoomLimiter: safety.NewRateLimiter(cfg.TurnRateLimitRoom, DefaultTurnRateWindow),
		Clock:           deps.Clock,
		apigwFactory:    deps.APIGWFactory,
		notifierCache:   notifierCache,
	}, nil
}

func initTurnstileVerifier(ctx context.Context, cfg Config, deps Dependencies) (turnstile.Verifier, error) {
	if deps.TurnstileVerifier != nil {
		return deps.TurnstileVerifier, nil
	}
	if cfg.SSMTurnstileParam == "" {
		return turnstile.NewNoopVerifier(), nil
	}
	rawSecret, err := fetchSSMSecret(ctx, deps.SSM, cfg.SSMTurnstileParam)
	if err != nil {
		return nil, err
	}
	verifier, err := turnstile.NewHTTPVerifier(turnstile.Config{
		Secret:           turnstile.NewSecretString(rawSecret),
		ExpectedHostname: cfg.TurnstileHostname,
		ExpectedAction:   cfg.TurnstileAction,
		HTTPClient:       deps.TurnstileHTTPClient,
	})
	if err != nil {
		return nil, fmt.Errorf("lambda: init turnstile verifier: %w", err)
	}
	return verifier, nil
}

func (a *App) NotifierForEndpoint(endpoint string) (*apigw.Notifier, error) {
	if a == nil {
		return nil, ErrInvalidConfig
	}
	normalized, err := normalizeHTTPSURL(endpoint)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidConfig, err)
	}

	a.notifierMu.Lock()
	defer a.notifierMu.Unlock()

	if a.notifierCache == nil {
		a.notifierCache = make(map[string]*apigw.Notifier)
	}
	if cached, ok := a.notifierCache[normalized]; ok {
		return cached, nil
	}
	if a.apigwFactory == nil {
		return nil, fmt.Errorf("%w: apigw factory is not configured", ErrInvalidConfig)
	}
	poster, err := a.apigwFactory(normalized)
	if err != nil {
		return nil, fmt.Errorf("lambda: build apigw client: %w", err)
	}
	notifier, err := apigw.NewNotifier(poster)
	if err != nil {
		return nil, fmt.Errorf("lambda: init apigw notifier: %w", err)
	}
	a.notifierCache[normalized] = notifier
	return notifier, nil
}

func isValidSSMParamName(name string) bool {
	if name == "" || strings.TrimSpace(name) != name || len(name) > 2048 {
		return false
	}
	for i := 0; i < len(name); i++ {
		if name[i] <= 0x20 || name[i] == 0x7f {
			return false
		}
	}
	return true
}

func isValidHeaderToken(raw string) bool {
	if raw == "" || strings.TrimSpace(raw) != raw {
		return false
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] <= 0x20 || raw[i] == 0x7f {
			return false
		}
	}
	return true
}

func normalizeHTTPSURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if strings.ContainsAny(trimmed, "?#") {
		return "", errors.New("endpoint must not contain query or fragment")
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return "", errors.New("invalid url")
	}
	if parsed.Scheme != "https" || parsed.Hostname() == "" || parsed.User != nil || parsed.ForceQuery || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", errors.New("endpoint must be https without credentials, query, or fragment")
	}
	return strings.TrimRight(parsed.String(), "/"), nil
}

func normalizeOrigin(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.ContainsAny(trimmed, "?#*") {
		return "", errors.New("origin must be an exact http or https origin")
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return "", errors.New("invalid origin url")
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", errors.New("origin scheme must be http or https")
	}
	if parsed.Hostname() == "" || parsed.User != nil || parsed.Path != "" || parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" {
		return "", errors.New("origin must contain only scheme, host, and optional port")
	}
	return scheme + "://" + strings.ToLower(parsed.Host), nil
}

func parseAllowedOrigins(raw string) ([]string, error) {
	parts := strings.Split(raw, ",")
	seen := make(map[string]struct{}, len(parts))
	origins := make([]string, 0, len(parts))
	for _, part := range parts {
		trimmed := strings.TrimSpace(part)
		if trimmed == "" {
			continue
		}
		normalized, err := normalizeOrigin(trimmed)
		if err != nil {
			return nil, err
		}
		if _, dup := seen[normalized]; dup {
			continue
		}
		seen[normalized] = struct{}{}
		origins = append(origins, normalized)
	}
	if len(origins) == 0 {
		return nil, errors.New("must contain at least one valid origin when set")
	}
	return origins, nil
}
