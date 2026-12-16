package connectors

import (
	"context"
	json "encoding/json/v2"
	"strings"
	"testing"

	"github.com/archie-platform/archie-core/modules/connectors/internal/store"
)

// TestTypedListSettingsValidateObjectRows guards package settings against
// accepting malformed host rows that the form cannot represent.
func TestTypedListSettingsValidateObjectRows(t *testing.T) {
	schema := []byte(`[{"key":"hosts","label":"Hosts","type":"list","required":true,"items":{"type":"object","fields":[{"key":"address","label":"Address","type":"string","required":true},{"key":"user","label":"User","type":"string","required":true},{"key":"path_roots","label":"Path roots","type":"list","items":{"type":"string"}},{"key":"port","label":"Port","type":"number"},{"key":"enabled","label":"Enabled","type":"boolean"},{"key":"mode","label":"Mode","type":"select","options":["ssh","local"]}]}}]`)
	tests := []struct {
		name     string
		settings []byte
		wantErr  string
	}{
		{
			name:     "host rows encoded as JSON",
			settings: []byte(`{"hosts":"[{\"address\":\"build-1\",\"user\":\"deploy\",\"path_roots\":[\"/srv\",\"/opt\"],\"port\":22,\"enabled\":true,\"mode\":\"ssh\"}]"}`),
		},
		{
			name:     "list root is not an object",
			settings: []byte(`{"hosts":"{\"address\":\"build-1\"}"}`),
			wantErr:  "list",
		},
		{
			name:     "item has wrong shape",
			settings: []byte(`{"hosts":"[\"build-1\"]"}`),
			wantErr:  "object",
		},
		{
			name:     "unknown nested property",
			settings: []byte(`{"hosts":"[{\"address\":\"build-1\",\"user\":\"deploy\",\"extra\":\"no\"}]"}`),
			wantErr:  "extra",
		},
		{
			name:     "missing required child",
			settings: []byte(`{"hosts":"[{\"address\":\"build-1\"}]"}`),
			wantErr:  "User",
		},
		{
			name:     "required nested text rejects whitespace",
			settings: []byte(`{"hosts":"[{\"address\":\"   \",\"user\":\"deploy\"}]"}`),
			wantErr:  "Address",
		},
		{
			name:     "invalid child scalar",
			settings: []byte(`{"hosts":"[{\"address\":\"build-1\",\"user\":42}]"}`),
			wantErr:  "User",
		},
		{
			name:     "invalid child number",
			settings: []byte(`{"hosts":"[{\"address\":\"build-1\",\"user\":\"deploy\",\"port\":\"22\"}]"}`),
			wantErr:  "Port",
		},
		{
			name:     "invalid child boolean",
			settings: []byte(`{"hosts":"[{\"address\":\"build-1\",\"user\":\"deploy\",\"enabled\":\"true\"}]"}`),
			wantErr:  "Enabled",
		},
		{
			name:     "invalid child select option",
			settings: []byte(`{"hosts":"[{\"address\":\"build-1\",\"user\":\"deploy\",\"mode\":\"telnet\"}]"}`),
			wantErr:  "Mode",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := checkSettingValuesJSON(schema, tt.settings); tt.wantErr == "" {
				if err != nil {
					t.Fatalf("valid setting rejected: %v", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error = %v, want one containing %q", err, tt.wantErr)
			}
		})
	}
}

// TestTypedSettingsAreStoredAsCompactJSON guards the string-map API from
// preserving insignificant whitespace inside structured values.
func TestTypedSettingsAreStoredAsCompactJSON(t *testing.T) {
	schema := []Setting{{Key: "hosts", Label: "Hosts", Type: SettingList, Items: &SettingItem{Type: SettingObject, Fields: []Setting{{Key: "count", Label: "Count", Type: SettingNumber}}}}}
	values, err := checkSettings(schema, map[string]string{"hosts": `[ { "count": 9007199254740993 } ]`})
	if err != nil {
		t.Fatalf("checkSettings() error = %v", err)
	}
	if got, want := values["hosts"], `[{"count":9007199254740993}]`; got != want {
		t.Fatalf("hosts = %q, want compact JSON %q", got, want)
	}
}

// TestRequiredTypedListsRejectEmptyArrays guards the shared request validator:
// required lists cannot be bypassed with an explicit empty JSON array.
func TestRequiredTypedListsRejectEmptyArrays(t *testing.T) {
	tests := []struct {
		name     string
		schema   []byte
		settings []byte
		wantErr  string
	}{
		{
			name:     "required root list",
			schema:   []byte(`[{"key":"hosts","label":"Hosts","type":"list","required":true,"items":{"type":"string"}}]`),
			settings: []byte(`{"hosts":"[]"}`),
			wantErr:  "Hosts",
		},
		{
			name:     "required nested list",
			schema:   []byte(`[{"key":"hosts","label":"Hosts","type":"list","items":{"type":"object","fields":[{"key":"roots","label":"Roots","type":"list","required":true,"items":{"type":"string"}}]}}]`),
			settings: []byte(`{"hosts":"[{\"roots\":[]}]"}`),
			wantErr:  "Roots",
		},
		{
			name:     "optional typed list",
			schema:   []byte(`[{"key":"tags","label":"Tags","type":"list","items":{"type":"string"}}]`),
			settings: []byte(`{"tags":"[]"}`),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkSettingValuesJSON(tt.schema, tt.settings)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("valid setting rejected: %v", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error = %v, want one containing %q", err, tt.wantErr)
			}
		})
	}
}

// TestOptionalCompositeSettingsFollowBlankValueConvention guards the existing
// convention: blank optional values are omitted, while explicit empty JSON stays a value.
func TestOptionalCompositeSettingsFollowBlankValueConvention(t *testing.T) {
	schema := []Setting{
		{Key: "hosts", Label: "Hosts", Type: SettingList, Items: &SettingItem{Type: SettingString}},
		{Key: "metadata", Label: "Metadata", Type: SettingObject, Fields: []Setting{{Key: "note", Label: "Note"}}},
	}
	values, err := checkSettings(schema, map[string]string{"hosts": "", "metadata": `{}`})
	if err != nil {
		t.Fatalf("checkSettings() error = %v", err)
	}
	if _, exists := values["hosts"]; exists || values["metadata"] != `{}` {
		t.Fatalf("checked settings = %#v, want only explicit empty object", values)
	}
}

// TestTopLevelScalarAndLegacyListSettingsKeepStringValues guards the existing
// map-string contract for scalar values and older comma-separated lists.
func TestTopLevelScalarAndLegacyListSettingsKeepStringValues(t *testing.T) {
	schema := []Setting{
		{Key: "timeout", Label: "Timeout", Type: SettingNumber},
		{Key: "enabled", Label: "Enabled", Type: SettingBoolean},
		{Key: "tags", Label: "Tags", Type: SettingList},
		{Key: "notes", Label: "Notes", Type: SettingText},
	}
	values, err := checkSettings(schema, map[string]string{
		"timeout": "30", "enabled": "false", "tags": "alpha, beta", "notes": "first line\nsecond line",
	})
	if err != nil {
		t.Fatalf("checkSettings() error = %v", err)
	}
	if values["timeout"] != "30" || values["enabled"] != "false" || values["tags"] != "alpha,beta" || values["notes"] != "first line\nsecond line" {
		t.Fatalf("checked settings = %#v", values)
	}
}

// TestTopLevelSecretReferenceStillResolvesToManifestKey guards the compatibility
// from a secret setting's public reference key to secret("token") in the script.
func TestTopLevelSecretReferenceStillResolvesToManifestKey(t *testing.T) {
	m := &Module{builtin: map[string]Engine{"vault": settingsFixtureEngine("resolved")}}
	settings, secrets, err := m.splitSecretSettings(t.Context(), store.Installed{Contract: store.ContractConnector}, map[string]string{
		"token_ref": "vault:api_token",
	})
	if err != nil {
		t.Fatalf("splitSecretSettings() error = %v", err)
	}
	if len(settings) != 0 || secrets["token"] != "resolved:api_token" {
		t.Fatalf("settings = %#v, secrets = %#v", settings, secrets)
	}
	value, err := (&scriptedClient{secrets: secrets}).Secret(context.Background(), "token")
	if err != nil || string(value) != "resolved:api_token" {
		t.Fatalf("Secret(token) = %q, %v", value, err)
	}
}

// TestSettingDefaultsFillBlankFields guards the marketplace install path: a
// package that declares a default for a required setting installs without the
// operator typing it, while a secret setting may not carry one, since a
// package manifest is public.
func TestSettingDefaultsFillBlankFields(t *testing.T) {
	schema := []Setting{{Key: "api_url", Label: "API URL", Required: true, Default: "https://api.example.test"}}
	filled, err := checkSettings(schema, nil)
	if err != nil {
		t.Fatalf("checkSettings() error = %v", err)
	}
	if filled["api_url"] != "https://api.example.test" {
		t.Fatalf("checked settings = %#v, want the declared default", filled)
	}
	chosen, err := checkSettings(schema, map[string]string{"api_url": "https://ghe.example.test/api/v3"})
	if err != nil {
		t.Fatalf("checkSettings() error = %v", err)
	}
	if chosen["api_url"] != "https://ghe.example.test/api/v3" {
		t.Fatalf("checked settings = %#v, want the operator's value", chosen)
	}
	tests := []struct {
		name    string
		setting Setting
		wantErr string
	}{
		{name: "a secret setting has no default", setting: Setting{Key: "token_ref", Label: "Token", Secret: true, Default: "value"}, wantErr: "no default"},
		{name: "a default must match the setting type", setting: Setting{Key: "count", Label: "Count", Type: SettingNumber, Default: "many"}, wantErr: "default"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := validateSettingsSchema([]Setting{tt.setting}); err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("validateSettingsSchema() error = %v, want one containing %q", err, tt.wantErr)
			}
		})
	}
}

type settingsFixtureEngine string

func (e settingsFixtureEngine) Name() string { return "vault" }

func (e settingsFixtureEngine) Resolve(_ context.Context, key string) (string, error) {
	return string(e) + ":" + key, nil
}

func checkSettingValuesJSON(schema, stored []byte) error {
	var settings []Setting
	if err := json.Unmarshal(schema, &settings); err != nil {
		return err
	}
	return checkSettingValues(settings, stored)
}
