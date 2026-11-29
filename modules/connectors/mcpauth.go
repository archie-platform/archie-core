package connectors

import (
	"context"
	"encoding/base64"
	"fmt"
	"maps"
	"slices"

	"github.com/archie-platform/archie-core/modules/connectors/internal/store"
)

// Credential kinds an MCP server's slot can hold: one HTTP auth scheme each.
const (
	kindBasic  = "basic"
	kindBearer = "bearer"
)

// mcpAuthorization is the header an MCP server is called with, from one
// credential slot's fields.
func mcpAuthorization(kind string, fields map[string]string) (string, error) {
	switch kind {
	case kindBearer:
		token, ok := fields["token"]
		if !ok {
			return "", fmt.Errorf("a %s credential has no token", kind)
		}
		return "Bearer " + token, nil
	case kindBasic:
		username, ok := fields["username"]
		if !ok {
			return "", fmt.Errorf("a %s credential has no username", kind)
		}
		return "Basic " + base64.StdEncoding.EncodeToString([]byte(username+":"+fields["password"])), nil
	}
	return "", fmt.Errorf("a credential slot for an MCP server needs a basic or bearer credential, not %s", kind)
}

// mcpHeaders resolves an MCP server's credential slots into the headers it is
// called with. Only the slots this acceptance names are read, so one server's
// credentials never reach another.
func (m *Module) mcpHeaders(ctx context.Context, a store.Installed) (map[string]string, error) {
	slots, err := decodeSlots(a.Credentials)
	if err != nil {
		return nil, err
	}
	headers := map[string]string{}
	for _, slot := range slices.Sorted(maps.Keys(slots)) {
		name := slots[slot]
		if m.isGatewayCredential(name) {
			return nil, fmt.Errorf("credential %q for slot %q is reserved for the sandbox gateway", name, slot)
		}
		c, ok, err := m.credentialFor(ctx, scopeOf(a.Owner()), name)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, fmt.Errorf("credential %q for slot %q doesn't exist", name, slot)
		}
		fields, err := m.openCredential(c)
		if err != nil {
			return nil, err
		}
		values := make(map[string]string, len(fields))
		for field, f := range fields {
			value, err := m.resolveField(ctx, a.Contract, a.Owner(), f)
			if err != nil {
				return nil, fmt.Errorf("credential %q field %s: %w", name, field, err)
			}
			values[field] = value
		}
		auth, err := mcpAuthorization(c.Kind, values)
		if err != nil {
			return nil, fmt.Errorf("credential %q for slot %q: %w", name, slot, err)
		}
		headers["Authorization"] = auth
	}
	return headers, nil
}
