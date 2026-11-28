package servicekit

import "github.com/archie-platform/archie-core/internal/config"

// IdentityNames is the agent identities the config names.
func IdentityNames(cfg config.Config) []string {
	names := make([]string, 0, len(cfg.Identities))
	for _, value := range cfg.Identities {
		names = append(names, value.Name)
	}
	return names
}
