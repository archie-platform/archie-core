// Package catalogue holds the rules of installing an extension from a
// catalogue: what a catalogue says, what an operator accepted, and how an
// update or a rollback moves between the two. It does no I/O beyond fetching
// an artifact, so the rules that keep an extension within its grants are
// checked without a database or a running process.
package catalogue

import (
	"cmp"
	"slices"
	"strings"

	"github.com/archie-platform/archie-core/modules/connectors/internal/pkghost"
)

// Grants is what an extension may use: the hosts it may reach, the host
// environment variables it may see and the credential slots it is configured
// with. A catalogue entry declares them and an operator accepts them.
type Grants struct {
	// Egress is every host the extension may reach. An empty list grants no network access.
	Egress      []string             `json:"egress"`
	Env         []string             `json:"env"`
	Credentials []string             `json:"credentials"`
	Dial        []pkghost.DialTarget `json:"dial"`
}

// Normalised returns g with every list present, trimmed, sorted and without
// duplicates.
func (g Grants) Normalised() Grants {
	dial := append([]pkghost.DialTarget{}, g.Dial...)
	slices.SortFunc(dial, func(a, b pkghost.DialTarget) int {
		return cmp.Or(cmp.Compare(a.Host, b.Host), cmp.Compare(a.Port, b.Port), cmp.Compare(a.Protocol, b.Protocol), cmp.Compare(a.HostKey, b.HostKey))
	})
	return Grants{Egress: tidy(g.Egress), Env: tidy(g.Env), Credentials: tidy(g.Credentials), Dial: slices.Compact(dial)}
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
	return len(missingHosts(want.Egress, g.Egress)) == 0 && subset(want.Env, g.Env) && subset(want.Credentials, g.Credentials) && len(missingDial(want.Dial, g.Dial)) == 0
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
		Egress:      missingHosts(want.Egress, g.Egress),
		Env:         missing(want.Env, g.Env),
		Credentials: missing(want.Credentials, g.Credentials),
		Dial:        missingDial(want.Dial, g.Dial),
	}
}

func missingHosts(want, have []string) []string {
	out := []string{}
	for _, host := range want {
		if !pkghost.CoversHost(have, host) {
			out = append(out, host)
		}
	}
	return out
}

func missingDial(want, have []pkghost.DialTarget) []pkghost.DialTarget {
	out := []pkghost.DialTarget{}
	for _, target := range want {
		if !slices.ContainsFunc(have, func(grant pkghost.DialTarget) bool { return grant.Covers(target) }) {
			out = append(out, target)
		}
	}
	return out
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
