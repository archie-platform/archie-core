package secret

import "github.com/archie-platform/archie-core/internal/config"

// SecretRef moved to internal/config: the type is
// config vocabulary, and config cannot import this package (the UI process
// renders config projections but never resolves a secret).
type SecretRef = config.SecretRef
