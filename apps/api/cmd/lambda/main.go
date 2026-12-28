package main

import (
	"context"
	"log/slog"
	"os"
	"time"
)

const bootstrapTimeout = 10 * time.Second

func main() {
	os.Exit(run())
}

func run() int {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	ctx, cancel := context.WithTimeout(context.Background(), bootstrapTimeout)
	defer cancel()

	app, err := bootstrapFromEnv(ctx, os.Getenv)
	if err != nil {
		logger.Error("patto lambda initialization failed", "error", err)
		return 1
	}

	logger.Info("patto lambda adapters initialized",
		"table", app.Config.TableName,
		"turnKeyId", app.Config.TurnKeyID,
		"ssmTurnParam", app.Config.SSMTurnParam,
		"turnTTLSeconds", app.Config.TurnTTLSeconds,
		"apigwConfigured", app.Notifier != nil,
	)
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
