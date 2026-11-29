// Command archie is the single Archie binary. It parses flags and hands over to
// the composition root.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/archie-platform/archie-core/internal/app/archie"
	"github.com/archie-platform/archie-core/internal/platform/buildinfo"
)

type exitCodeError int

func (e exitCodeError) Error() string { return fmt.Sprintf("exit %d", int(e)) }

func main() {
	if err := run(); err != nil {
		if code, ok := errors.AsType[exitCodeError](err); ok {
			os.Exit(int(code))
		}
		fmt.Fprintln(os.Stderr, "archie:", err)
		os.Exit(1)
	}
}

func run() error {
	configPath := flag.String("config", archie.DefaultConfigPath(), "path to the bootstrap config file")
	specPath := flag.String("spec", "", "path to the bootstrap spec file (used by 'archie bootstrap')")
	newIdentity := flag.Bool("new-age-identity", false, "print a new age identity for age_identity and exit")
	showVersion := buildinfo.RegisterVersionFlag("archie")
	flag.Usage = func() {
		_, _ = fmt.Fprintln(flag.CommandLine.Output(), "usage: archie [flags]\n       archie migrate     apply database migrations and runtime grants\n       archie bootstrap   idempotently provision initial owner and SSO settings\n       archie rekey       rotate age sealing identities in one transaction\n       archie bundle      validate, export, diff, or apply promotion bundles\n       archie catalogue   generate keys or mirror extension catalogues offline\n       archie openapi     print the API's OpenAPI document\n       archie runner      run a remote runner that executes judged actions on this host (-config runner.toml)\n       archie agent       run a sandboxed agent (started inside a sandbox, not by hand)")
		flag.PrintDefaults()
	}
	flag.Parse()
	showVersion()
	if *newIdentity {
		return archie.NewAgeIdentity(os.Stdout)
	}
	switch flag.Arg(0) {
	case "":
	case "migrate":
		return runMigrate(*configPath, flag.Args()[1:])
	case "bootstrap":
		return runBootstrap(*configPath, *specPath, flag.Args()[1:])
	case "rekey":
		return runRekey(*configPath, flag.Args()[1:])
	case "bundle":
		code, err := runBundle(*configPath, flag.Args()[1:])
		if err != nil {
			return err
		}
		if code != 0 {
			return exitCodeError(code)
		}
		return nil
	case "catalogue":
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return archie.RunCatalogueCLI(ctx, flag.Args()[1:], os.Stdout)
	case "runner":
		return runRunner(flag.Args()[1:])
	case "agent":
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return runSandboxAgent(ctx)
	case "openapi":
		doc, err := archie.Document()
		if err != nil {
			return err
		}
		_, err = os.Stdout.Write(doc)
		return err
	default:
		return fmt.Errorf("unknown command %q", flag.Arg(0))
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return archie.Run(ctx, *configPath)
}

func runRunner(args []string) error {
	fs := flag.NewFlagSet("runner", flag.ContinueOnError)
	configPath := fs.String("config", archie.DefaultRunnerConfigPath(), "path to the runner config file")
	if err := fs.Parse(args); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return archie.RunRunner(ctx, *configPath)
}

func runRekey(configPath string, args []string) error {
	fs := flag.NewFlagSet("rekey", flag.ContinueOnError)
	oldIdentity := fs.String("old-identity", "", "current age identity (or ARCHIE_OLD_AGE_IDENTITY[_FILE])")
	newIdentity := fs.String("new-identity", "", "replacement age identity (or ARCHIE_NEW_AGE_IDENTITY[_FILE])")
	newBackupsRaw := fs.String("new-backups", "", "comma-separated age backup recipients for re-sealed values")
	if err := fs.Parse(args); err != nil {
		return err
	}
	var newBackups []string
	for r := range strings.SplitSeq(*newBackupsRaw, ",") {
		if r = strings.TrimSpace(r); r != "" {
			newBackups = append(newBackups, r)
		}
	}
	rcfg, err := archie.LoadRekeyConfig(*oldIdentity, *newIdentity, newBackups)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return archie.Rekey(ctx, configPath, rcfg)
}

func runMigrate(defaultConfig string, args []string) error {
	fs := flag.NewFlagSet("migrate", flag.ContinueOnError)
	configPath := fs.String("config", defaultConfig, "path to the bootstrap config file")
	if err := fs.Parse(args); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return archie.Migrate(ctx, *configPath)
}

func runBootstrap(defaultConfig, defaultSpec string, args []string) error {
	fs := flag.NewFlagSet("bootstrap", flag.ContinueOnError)
	configPath := fs.String("config", defaultConfig, "path to the bootstrap config file")
	specPath := fs.String("spec", defaultSpec, "path to the bootstrap spec file")
	if err := fs.Parse(args); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return archie.Bootstrap(ctx, *configPath, *specPath)
}

func runBundle(configPath string, args []string) (int, error) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return archie.RunBundleCLI(ctx, configPath, args, os.Stdout)
}
