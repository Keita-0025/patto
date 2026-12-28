package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/aws/aws-lambda-go/lambda"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	awslambda "github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/sns"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
)

const bootstrapTimeout = 10 * time.Second

func main() {
	os.Exit(run())
}

func run() int {
	return runWith(os.Getenv, lambda.Start)
}

func runWith(getenv func(string) string, startFn func(handler any)) int {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	ctx, cancel := context.WithTimeout(context.Background(), bootstrapTimeout)
	handler, cfg, err := bootstrapFromEnv(ctx, getenv, logger)
	cancel()
	if err != nil {
		logger.Error("patto killswitch lambda initialization failed", "error", err)
		return 1
	}

	logger.Info("patto killswitch lambda ready",
		"targetFunction", cfg.TargetFunctionName,
		"turnLimitGB", cfg.TurnLimitGB,
		"cfCheckEnabled", cfg.CFCheckEnabled(),
		"snsNotificationEnabled", cfg.KillswitchSNSTopicARN != "",
		"dryRun", cfg.DryRun,
	)

	startFn(handler.Handle)
	return 0
}

func bootstrapFromEnv(ctx context.Context, getenv func(string) string, logger *slog.Logger) (*Handler, Config, error) {
	cfg, err := LoadConfig(getenv)
	if err != nil {
		return nil, Config{}, err
	}

	var loadOpts []func(*awsconfig.LoadOptions) error
	if cfg.AWSRegion != "" {
		loadOpts = append(loadOpts, awsconfig.WithRegion(cfg.AWSRegion))
	}

	awsCfg, err := awsconfig.LoadDefaultConfig(ctx, loadOpts...)
	if err != nil {
		return nil, Config{}, fmt.Errorf("killswitch: load aws config: %w", err)
	}

	cfClient, err := NewCloudflareClient(cfg.CFGraphQLURL, cfg.CFHTTPTimeout, nil)
	if err != nil {
		return nil, Config{}, err
	}

	handler, err := NewHandler(cfg, Dependencies{
		Lambda: awslambda.NewFromConfig(awsCfg),
		SSM:    ssm.NewFromConfig(awsCfg),
		SNS:    sns.NewFromConfig(awsCfg),
		CF:     cfClient,
		Logger: logger,
	})
	if err != nil {
		return nil, Config{}, err
	}
	return handler, cfg, nil
}
