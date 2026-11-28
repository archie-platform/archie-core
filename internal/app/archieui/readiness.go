package archieui

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/archie-platform/archie-core/internal/domain/health"
	"github.com/archie-platform/archie-core/internal/domain/messaging"
	"github.com/archie-platform/archie-core/internal/domain/storecontract"
	infraaccess "github.com/archie-platform/archie-core/internal/infrastructure/access"
	"github.com/archie-platform/archie-core/internal/infrastructure/oidc"
	"github.com/archie-platform/archie-core/internal/infrastructure/readiness"
)

// newReadinessRegistry builds the readiness probes for the Gateway, the State
// Store and, when one is configured, the sign-in provider.
func newReadinessRegistry(o Options, tasks storecontract.TaskStore, chat messaging.ChatContract, chain *infraaccess.Live, provider *oidc.Provider) *health.Registry {
	probes := []health.Probe{
		readiness.NewProblemProbe("access_policies", chain),
		captureRefusalProbe{store: refusalStore(tasks)},
		readiness.NewContractProbe("state_db", o.DependencyTimeout, func(ctx context.Context) error {
			_, err := tasks.StatusCounts(ctx)
			return err
		}),
		readiness.NewContractProbe("gateway", o.DependencyTimeout, func(ctx context.Context) error {
			_, err := chat.Snapshot(ctx)
			return err
		}),
	}
	if provider != nil {
		probes = append(probes, readiness.NewContractProbe("sign_in_provider", o.DependencyTimeout, provider.Check))
	}
	return health.NewRegistry(probes...)
}

// captureRefusalProbe degrades when any source refused more events than it
// accepted over the last hour: a sender being blocked, or someone probing.
type captureRefusalProbe struct {
	store storecontract.CaptureRefusalStore
}

func (captureRefusalProbe) Name() string { return "capture_refusals" }

func (p captureRefusalProbe) Check(ctx context.Context) health.Result {
	if p.store == nil {
		return health.Result{Status: health.StatusOK}
	}
	list, err := p.store.CaptureRefusals(ctx, time.Now().Add(-time.Hour))
	if err != nil {
		return health.Result{Status: health.StatusDegraded, Detail: "capture refusals unavailable: " + err.Error()}
	}
	var noisy []string
	for _, c := range list {
		if c.Refused > c.Accepted {
			noisy = append(noisy, fmt.Sprintf("%s refused %d, accepted %d", c.Source, c.Refused, c.Accepted))
		}
	}
	if len(noisy) == 0 {
		return health.Result{Status: health.StatusOK}
	}
	return health.Result{Status: health.StatusDegraded, Detail: strings.Join(noisy, "; ")}
}
