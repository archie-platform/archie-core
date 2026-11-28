package store

import (
	"encoding/json/v2"
	"strings"
	"testing"
)

// TestAuditDetail guards the audit row of a source change: it holds the stored
// before and after values, omits the side that does not exist, and names the
// write-only columns that changed without ever carrying their values.
func TestAuditDetail(t *testing.T) {
	const oldToken, newToken, sealed = "fake-old-token-digest", "fake-new-token-digest", "fake-sealed-secret" //nolint:gosec // fixtures that the detail must not echo
	tests := []struct {
		name         string
		before       snapshot
		after        snapshot
		wantKeys     []string
		wantInDetail string
		wantChanged  []string
	}{
		{
			name:         "create has no before",
			after:        snapshot{value: sourceView{Label: "alerts"}, writeOnly: map[string]string{"token": newToken, "signing_secret": ""}},
			wantKeys:     []string{"after", "changed_write_only"},
			wantInDetail: `"label":"alerts"`,
			wantChanged:  []string{"token"},
		},
		{
			name:         "delete has no after",
			before:       snapshot{value: sourceView{Label: "alerts"}, writeOnly: map[string]string{"token": oldToken}},
			wantKeys:     []string{"before"},
			wantInDetail: `"label":"alerts"`,
		},
		{
			name:         "update names only the credential that changed",
			before:       snapshot{value: sourceView{Label: "a"}, writeOnly: map[string]string{"token": oldToken, "signing_secret": sealed}},
			after:        snapshot{value: sourceView{Label: "b"}, writeOnly: map[string]string{"token": newToken, "signing_secret": sealed}},
			wantKeys:     []string{"after", "before", "changed_write_only"},
			wantInDetail: `"label":"b"`,
			wantChanged:  []string{"token"},
		},
		{
			name:     "update that keeps every credential names none",
			before:   snapshot{value: sourceView{Label: "a"}, writeOnly: map[string]string{"token": oldToken}},
			after:    snapshot{value: sourceView{Label: "b"}, writeOnly: map[string]string{"token": oldToken}},
			wantKeys: []string{"after", "before"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			detail := auditDetail(tt.before, tt.after)
			raw, err := json.Marshal(detail)
			if err != nil {
				t.Fatal(err)
			}
			for _, secret := range []string{oldToken, newToken, sealed} {
				if strings.Contains(string(raw), secret) {
					t.Fatalf("detail %s carries a write-only value", raw)
				}
			}
			if tt.wantInDetail != "" && !strings.Contains(string(raw), tt.wantInDetail) {
				t.Errorf("detail %s lacks %s", raw, tt.wantInDetail)
			}
			if len(detail) != len(tt.wantKeys) {
				t.Errorf("detail keys = %v, want %v", detail, tt.wantKeys)
			}
			for _, k := range tt.wantKeys {
				if _, ok := detail[k]; !ok {
					t.Errorf("detail lacks key %q", k)
				}
			}
			changed, _ := detail["changed_write_only"].([]string)
			if strings.Join(changed, ",") != strings.Join(tt.wantChanged, ",") {
				t.Errorf("changed write-only columns = %v, want %v", changed, tt.wantChanged)
			}
		})
	}
}
