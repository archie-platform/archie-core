package identity

import (
	"context"
	"net/url"
	"strings"
)

type AuthenticationSettings struct {
	PublicURL    string `json:"public_url"`
	OIDCIssuer   string `json:"oidc_issuer"`
	OIDCAudience string `json:"oidc_audience"`
	OIDCClientID string `json:"oidc_client_id"`
}

func (s AuthenticationSettings) Validate() error {
	if !validInstanceOrigin(s.PublicURL) {
		return ErrInvalid
	}
	if s.OIDCIssuer == "" {
		if s.OIDCClientID != "" || s.OIDCAudience != "" {
			return ErrInvalid
		}
		return nil
	}
	if !validProviderIssuer(s.OIDCIssuer) || strings.TrimSpace(s.OIDCClientID) == "" || strings.TrimSpace(s.OIDCAudience) == "" {
		return ErrInvalid
	}
	return nil
}

func validInstanceOrigin(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	return (u.Path == "" || u.Path == "/") && (u.Scheme == "https" || u.Scheme == "http")
}

func validProviderIssuer(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	return u.Scheme == "https" || (u.Scheme == "http" && u.Hostname() == "localhost")
}

type AuthenticationSettingsStore interface {
	AuthenticationSettings(context.Context) (AuthenticationSettings, error)
	SaveAuthenticationSettings(context.Context, AuthenticationSettings) error
}

type Passkey struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type PasskeyCeremony struct {
	Token   string
	Options []byte
}

type Passkeys interface {
	BeginPasskey(context.Context, bool) (PasskeyCeremony, error)
	FinishPasskey(context.Context, string, []byte, bool, string) (AccountSession, error)
	ListPasskeys(context.Context) ([]Passkey, error)
	DeletePasskey(context.Context, string) error
}
