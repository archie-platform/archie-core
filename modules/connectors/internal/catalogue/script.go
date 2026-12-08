package catalogue

import (
	json "encoding/json/v2"
	"fmt"

	"github.com/archie-platform/archie-core/modules/connectors/internal/pkghost"
)

// ScriptMetadata derives the displayed permissions and settings from the
// signed manifest, not from separate catalogue fields.
func ScriptMetadata(raw []byte) (*pkghost.Manifest, Grants, []Setting, error) {
	m, err := pkghost.ParseManifest(raw)
	if err != nil {
		return nil, Grants{}, nil, err
	}
	data, err := json.Marshal(m.Settings)
	if err != nil {
		return nil, Grants{}, nil, err
	}
	var settings []Setting
	if err := json.Unmarshal(data, &settings); err != nil {
		return nil, Grants{}, nil, fmt.Errorf("package settings: %w", err)
	}
	return m, Grants{Egress: m.Grants.Hosts, Credentials: m.Grants.Secrets, Dial: m.Grants.Dial}.Normalised(), settings, nil
}

func scriptContract(m *pkghost.Manifest) string {
	if m.Capabilities.Judge {
		return "guard"
	}
	if m.SecretEngine() {
		return "secretengine"
	}
	return "connector"
}
