package connectors

import (
	"context"
	"encoding/json/jsontext"
	"testing"
)

// effectsClient declares one action with the given effect and resolves it to
// another.
type effectsClient struct {
	connectorClient
	declared, resolved Effect
}

func (c effectsClient) describe() description {
	return description{actions: []actionDecl{{Name: "grant", effect: c.declared, idempotent: true}}}
}

func (c effectsClient) resolve(context.Context, string, jsontext.Value) (Resolution, error) {
	return Resolution{Effect: c.resolved}, nil
}

// TestResolveKeepsWhatAnActionDeclared guards the chat prohibition's input: a
// resolution can add a privileged effect for one input, but it can't clear
// what the action declared or declare effects for an action that never did.
func TestResolveKeepsWhatAnActionDeclared(t *testing.T) {
	tests := []struct {
		name               string
		declared, resolved Effect
		want               PrivilegedEffects
	}{
		{
			name:     "the declaration holds when the resolution says nothing",
			declared: Effect{Privileged: PrivilegedEffects{Declared: true, PrivilegeChange: true}}, resolved: Effect{},
			want: PrivilegedEffects{Declared: true, PrivilegeChange: true},
		},
		{
			name:     "a resolution adds a privileged effect",
			declared: Effect{Privileged: PrivilegedEffects{Declared: true}}, resolved: Effect{Privileged: PrivilegedEffects{SecretAccess: true}},
			want: PrivilegedEffects{Declared: true, SecretAccess: true},
		},
		{
			name:     "a resolution can't declare for an action that never did",
			declared: Effect{}, resolved: Effect{Privileged: PrivilegedEffects{Declared: true}},
			want: PrivilegedEffects{},
		},
		{
			name:     "a resolution can't clear a declared effect",
			declared: Effect{Privileged: PrivilegedEffects{Declared: true, SecretAccess: true}}, resolved: Effect{Privileged: PrivilegedEffects{Declared: true}},
			want: PrivilegedEffects{Declared: true, SecretAccess: true},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, err := open("iam", effectsClient{declared: tt.declared, resolved: tt.resolved})
			if err != nil {
				t.Fatal(err)
			}
			res, err := c.Resolve(t.Context(), "grant", jsontext.Value(`{}`))
			if err != nil {
				t.Fatal(err)
			}
			if res.Effect.Privileged != tt.want {
				t.Fatalf("resolved effects = %+v, want %+v", res.Effect.Privileged, tt.want)
			}
			if got := c.Declarations()[0].Privileged; got.Declared != tt.declared.Privileged.Declared {
				t.Fatalf("declaration effects = %+v, want declared = %v", got, tt.declared.Privileged.Declared)
			}
		})
	}
}

// TestServerToolsInheritTheServersDeclaredEffects guards deny by default for an
// MCP server: until an operator declares its effects every tool is undeclared,
// and afterwards every tool carries the declaration.
func TestServerToolsInheritTheServersDeclaredEffects(t *testing.T) {
	tests := []struct {
		name       string
		privileged PrivilegedEffects
		wantChat   bool
	}{
		{name: "unset", privileged: (*ServerEffects)(nil).privileged(), wantChat: false},
		{name: "declared none", privileged: (&ServerEffects{}).privileged(), wantChat: true},
		{name: "declared privilege change", privileged: (&ServerEffects{PrivilegeChange: true}).privileged(), wantChat: false},
		{name: "declared secret access", privileged: (&ServerEffects{SecretAccess: true}).privileged(), wantChat: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec := ServerSpec{Name: "metrics", Privileged: tt.privileged, Tools: []ToolDecl{{Name: "query", Kind: KindLookup}}}
			s := inMemory(t, spec, fakeTools(t, "query"))
			if err := s.Connect(t.Context()); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(s.Close)
			if got := !s.Declarations()[0].Privileged.ProhibitedInChat(); got != tt.wantChat {
				t.Fatalf("offered to chat = %v, want %v", got, tt.wantChat)
			}
		})
	}
}
