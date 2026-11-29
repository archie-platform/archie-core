package archiegateway

import (
	"context"
	"fmt"

	"github.com/archie-platform/archie-core/internal/domain/presence"
	"github.com/archie-platform/archie-core/internal/infrastructure/gatewayrpc"
	"github.com/archie-platform/archie-core/internal/infrastructure/logrpc"
	"github.com/archie-platform/archie-core/internal/logging"
	"github.com/archie-platform/archie-core/internal/secret"
)

// chatCatalog exposes this process's runtime surfaces over ChatService: the
// secret check and recent logs. The Gateway hosts no
// channels, so channel reload is left unset and answers Unavailable.
func (b *server) chatCatalog() gatewayrpc.Catalog {
	return gatewayrpc.Catalog{
		CheckSecret: func(ref secret.SecretRef) (bool, error) {
			if _, ok := b.secrets.Get(ref.Engine); !ok {
				return false, fmt.Errorf("secret engine %q is not reachable", ref.Engine)
			}
			_, err := b.secrets.Resolve(ref)
			return err == nil, nil
		},
		Logs: b.recentLogs,
	}
}

func (b *server) recentLogs(ctx context.Context, service string, q logging.Query) (logging.Result, error) {
	switch service {
	case "", presence.Gateway:
		return b.logFeed.Read(q)
	case presence.Daemon:
		return logrpc.ReadDaemon(ctx, b.taskActionsConn, q)
	default:
		return logging.Result{}, fmt.Errorf("unknown log service %q", service)
	}
}
