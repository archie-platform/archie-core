package controlplanerpc

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/archie-platform/archie-core/internal/domain/distribution"
	"github.com/archie-platform/archie-core/internal/installtype"
	"github.com/archie-platform/archie-core/internal/releaseupdate"
)

// ChannelSettings is the channel-settings resource document, with
// snake_case JSON keys.
type ChannelSettings struct {
	Operator               string            `json:"operator"`
	ShowToolCalls          bool              `json:"show_tool_calls"`
	MaxSteps               int               `json:"max_steps"`
	RateLimit              RateLimitSettings `json:"rate_limit"`
	UnrestrictedFilesystem bool              `json:"unrestricted_filesystem"`
	Workspace              string            `json:"workspace"`
	// Agent is the identity an org's channel chats as. The system org's
	// channel acts for no one and leaves it empty.
	Agent string `json:"agent"`
	// AllowedUserIDs lists the Telegram users an org's bot answers. The
	// instance's bot takes its users and token from the telegram package's
	// extension settings.
	AllowedUserIDs []int64 `json:"allowed_user_ids"`
}

// RateLimitSettings is the inbound rate-limit object, and it reads the Go-cased
// keys: the decoder's case-insensitive fallback compares whole keys, so "MaxRequests"
// never matches "max_requests".
type RateLimitSettings struct {
	Window      ChannelDuration `json:"window"`
	MaxRequests int             `json:"max_requests"`
}

func (r *RateLimitSettings) UnmarshalJSON(data []byte) error {
	type document RateLimitSettings
	var decoded document
	err := DecodeRenamingLegacyKeys(data, map[string]string{
		"Window":      "window",
		"MaxRequests": "max_requests",
	}, &decoded)
	if err != nil {
		return err
	}
	*r = RateLimitSettings(decoded)
	return nil
}

// DecodeRenamingLegacyKeys decodes data into v after renaming legacy keys.
// Unknown keys are errors.
func DecodeRenamingLegacyKeys(data []byte, legacy map[string]string, v any) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	canonical := make(map[string]json.RawMessage, len(raw))
	for key, value := range raw {
		if renamed, ok := legacy[key]; ok {
			key = renamed
		}
		if _, duplicate := canonical[key]; duplicate {
			return fmt.Errorf("duplicate key %q", key)
		}
		canonical[key] = value
	}
	renamed, err := json.Marshal(canonical)
	if err != nil {
		return err
	}
	decoder := json.NewDecoder(bytes.NewReader(renamed))
	decoder.DisallowUnknownFields()
	return decoder.Decode(v)
}

// ChannelDuration is written as a duration string; it also reads a
// nanosecond count.
type ChannelDuration time.Duration

// Std is the standard-library duration, for arithmetic and for the marker
// schema.go uses to recognise a string-form duration (see durationLike).
func (d ChannelDuration) Std() time.Duration { return time.Duration(d) }

func (d ChannelDuration) MarshalJSON() ([]byte, error) {
	return json.Marshal(time.Duration(d).String())
}

func (d *ChannelDuration) UnmarshalJSON(data []byte) error {
	var text string
	if err := json.Unmarshal(data, &text); err == nil {
		value, err := time.ParseDuration(text)
		if err != nil {
			return fmt.Errorf("duration must be a Go duration string such as %q: %w", "1m0s", err)
		}
		*d = ChannelDuration(value)
		return nil
	}
	var nanos int64
	if err := json.Unmarshal(data, &nanos); err != nil {
		return fmt.Errorf("duration must be a Go duration string such as %q or a nanosecond count: %w", "1m0s", err)
	}
	*d = ChannelDuration(nanos)
	return nil
}

// UpdateSettingsKind holds which releases the update scripts select.
const UpdateSettingsKind = "update-settings"

// UpdateSettings is the update-settings document.
type UpdateSettings struct {
	Channel string `json:"channel" title:"Release channel" doc:"stable, next (includes prereleases) or exact-pin."`
	Pin     string `json:"pin" title:"Pinned version" doc:"The version exact-pin installs."`
	Source  string `json:"source,omitempty" title:"Release source" doc:"OCI repository releases are published to, such as registry.example/owner/archie. Blank uses the official releases."`
	Key     string `json:"key,omitempty" title:"Release signing key" doc:"Base64 ed25519 public key the release source signs with. Required with a source."`
}

// Releases is the distribution source the settings name.
func (s UpdateSettings) Releases() (distribution.Source, error) {
	return distribution.Parse(s.Source, s.Key, distribution.DefaultReleases())
}

// UpdateService checks the stored release source on the stored channel and
// installs through the archied beside this binary from the same source.
// statePath keeps each recipient's deferrals.
func UpdateService(reader ResourceReader, statePath string) *releaseupdate.Service {
	settings := updateSettings(reader)
	return &releaseupdate.Service{
		Catalog: &releaseupdate.RegistryCatalog{Settings: func(ctx context.Context) (distribution.Source, string, string, error) {
			doc, err := settings(ctx)
			if err != nil {
				return distribution.Source{}, "", "", err
			}
			source, err := doc.Releases()
			return source, doc.Channel, doc.Pin, err
		}},
		Installer: releaseupdate.ArchiedInstaller{Source: func(ctx context.Context) (distribution.Source, error) {
			doc, err := settings(ctx)
			if err != nil {
				return distribution.Source{}, err
			}
			return doc.Releases()
		}},
		StatePath:   statePath,
		InstallType: installtype.Type(),
	}
}

// updateSettings reads the update-settings resource. An unstored kind is the
// stable channel from the official releases.
func updateSettings(reader ResourceReader) func(context.Context) (UpdateSettings, error) {
	return func(ctx context.Context) (UpdateSettings, error) {
		settings := UpdateSettings{Channel: "stable"}
		_, _, err := reader.Query(ctx, UpdateSettingsKind, func(value []byte) error {
			return json.Unmarshal(value, &settings)
		})
		return settings, err
	}
}
