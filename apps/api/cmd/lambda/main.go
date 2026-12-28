package main

import (
	"context"
	"log/slog"
	"os"
	"time"

	"github.com/aws/aws-lambda-go/lambda"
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
	defer cancel()

	app, err := bootstrapFromEnv(ctx, getenv)
	if err != nil {
		logger.Error("patto lambda initialization failed", "error", err)
		return 1
	}

	handler, err := NewHandlerFromApp(app, logger)
	if err != nil {
		logger.Error("patto lambda handler wiring failed", "error", err)
		return 1
	}

	logger.Info("patto lambda ready",
		"table", app.Config.TableName,
		"turnKeyId", app.Config.TurnKeyID,
		"ssmTurnParam", app.Config.SSMTurnParam,
		"turnTTLSeconds", app.Config.TurnTTLSeconds,
		"turnstileConfigured", app.Config.SSMTurnstileParam != "",
		"allowedOriginsCount", len(app.Config.AllowedOrigins),
		"apigwConfigured", app.Notifier != nil,
	)

	startFn(handler.Handle)
	return 0
}

func bootstrapFromEnv(ctx context.Context, getenv func(string) string) (*App, error) {
	cfg, err := LoadConfig(getenv)
	if err != nil {
		return nil, err
	}
	deps, err := NewAWSDependencies(ctx, cfg)
	if err != nil {
		return nil, err
	}
	return InitApp(ctx, cfg, deps)
}
