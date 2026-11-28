// Package catalogue holds the rules of installing an extension from a
// catalogue: what a catalogue says, what an operator accepted, and how an
// update or a rollback moves between the two. It does no I/O beyond fetching
// an artifact, so the rules that keep an extension within its grants are
// checked without a database or a running process.
package catalogue

import (
	"slices"
	"strings"
)

// Grants is what an extension may use: the hosts it may reach, the host
// environment variables it may see and the credential slots it is configured
// with. A catalogue entry declares them and an operator accepts them.
type Grants struct {
	// Egress is every host the extension may reach. An empty list grants no network access.
	Egress      []string `json:"egress"`
	Env         []string `json:"env"`
	Credentials []string `json:"credentials"`
}

// Normalised returns g with every list present, trimmed, sorted and without
// duplicates.
func (g Grants) Normalised() Grants {
	return Grants{Egress: tidy(g.Egress), Env: tidy(g.Env), Credentials: tidy(g.Credentials)}
}

func tidy(in []string) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// Covers reports whether g includes every requested grant.
func (g Grants) Covers(want Grants) bool {
	return subset(want.Egress, g.Egress) && subset(want.Env, g.Env) && subset(want.Credentials, g.Credentials)
}

func subset(want, have []string) bool {
	for _, s := range want {
		if !slices.Contains(have, s) {
			return false
		}
	}
	return true
}

// Added returns the requested grants that g doesn't include.
func (g Grants) Added(want Grants) Grants {
	return Grants{
		Egress:      missing(want.Egress, g.Egress),
		Env:         missing(want.Env, g.Env),
		Credentials: missing(want.Credentials, g.Credentials),
	}
}

func missing(want, have []string) []string {
	out := []string{}
	for _, s := range want {
		if !slices.Contains(have, s) {
			out = append(out, s)
		}
	}
	return out
}
