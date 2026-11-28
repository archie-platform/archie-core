package archied

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/archie-platform/archie-core/internal/domain/distribution"
	"github.com/archie-platform/archie-core/internal/releaseupdate"
)

// runUpdateCheck serves `archied update check`, printing the release snapshot
// as JSON. The channel defaults to the environment.
func runUpdateCheck(args []string, out, stderr io.Writer) int {
	flags := flag.NewFlagSet("update check", flag.ContinueOnError)
	flags.SetOutput(stderr)
	channel := flags.String("channel", envOr("ARCHIE_UPDATE_RELEASE_CHANNEL", "stable"), "stable, next, or exact-pin")
	pin := flags.String("pin", os.Getenv("ARCHIE_UPDATE_PIN"), "exact release version")
	releases := sourceFlags(flags)
	if err := flags.Parse(args); err != nil {
		return 2
	}
	source, err := releases()
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 2
	}
	catalog := &releaseupdate.RegistryCatalog{Settings: func(context.Context) (distribution.Source, string, string, error) {
		return source, *channel, *pin, nil
	}}
	snapshot, err := catalog.Check(context.Background())
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	encoder := json.NewEncoder(out)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(snapshot); err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

func envOr(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}
