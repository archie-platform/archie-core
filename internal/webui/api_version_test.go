package webui

import (
	"testing"

	"github.com/archie-platform/archie-core/internal/releaseupdate"
)

func TestVersionStatusFor(t *testing.T) {
	tests := []struct {
		name               string
		installed, running string
		available          string
		ok                 bool
		want               string
	}{
		{"describe build of the latest release", "1.55.0", "1.55.0-218-g96a7f083", "1.55.0", true, statusOK},
		{"running a different release", "1.55.0", "1.54.3", "1.55.0", true, statusDrift},
		{"older release installed", "1.54.3", "1.54.3", "1.55.0", true, statusUpdateAvailable},
		{"nothing running reported", "1.55.0", "", "1.55.0", false, statusUnknown},
		{"development build", releaseupdate.ReleaseVersion("dev+5eeb29955d2a"), "dev+5eeb29955d2a", "1.55.0", true, statusUnknown},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := releaseupdate.Component{Installed: tt.installed, Available: tt.available}
			if got := versionStatusFor(c, tt.running, tt.ok); got != tt.want {
				t.Fatalf("versionStatusFor = %q, want %q", got, tt.want)
			}
		})
	}
}
