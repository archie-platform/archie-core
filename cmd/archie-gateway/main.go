// Command archie-gateway hosts the Gateway Service's gRPC contract.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/archie-platform/archie-core/internal/app/archiegateway"
	"github.com/archie-platform/archie-core/internal/infrastructure/configuration"
	"github.com/archie-platform/archie-core/internal/platform/buildinfo"
)

func main() { os.Exit(run()) }

func run() int {
	var options archiegateway.Options
	showVersion := buildinfo.RegisterVersionFlag("archie-gateway")
	flag.StringVar(&options.Config, "config", configuration.DefaultConfigPath(), "configuration file or directory")
	flag.StringVar(&options.Overlay, "config-overlay", "", "configuration overlay file or directory")
	flag.StringVar(&options.Listen, "listen", "", "gateway gRPC listen address (defaults to [services.gateway].listen, else 127.0.0.1:8585)")
	flag.Parse()
	showVersion()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := archiegateway.Run(ctx, options); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}
