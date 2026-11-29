package main

import (
	"context"
	"log/slog"
	"os"

	"github.com/archie-platform/archie-core/internal/platform/sandboxagent"
)

// runSandboxAgent runs the agent a sandboxed step started this process for.
func runSandboxAgent(ctx context.Context) error {
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	return sandboxagent.Run(ctx, os.Getenv, log)
}
