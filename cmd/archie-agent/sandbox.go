package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"

	"github.com/archie-platform/archie-core/internal/platform/sandboxagent"
)

// runSandboxAgent runs as the agent of a sandboxed workflow step. The
// sandbox image starts this binary, so it answers to the same entry point.
func runSandboxAgent(ctx context.Context, stderr io.Writer) int {
	log := slog.New(slog.NewJSONHandler(stderr, nil))
	if err := sandboxagent.Run(ctx, os.Getenv, log); err != nil {
		_, _ = fmt.Fprintln(stderr, "archie-agent:", err)
		return 1
	}
	return 0
}
