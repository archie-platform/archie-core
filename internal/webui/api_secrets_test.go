package webui

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/archie-platform/archie-core/internal/domain/access"
	"github.com/archie-platform/archie-core/internal/domain/org"
	"github.com/archie-platform/archie-core/internal/secret"
)

func TestSecretCheckHTTPBoundary(t *testing.T) {
	owner := access.Principal{Org: org.DefaultOrgID, Memberships: []org.Membership{{OrgID: org.DefaultOrgID, Role: org.RoleOwner}}}
	for _, tc := range []struct {
		name       string
		principal  access.Principal
		body       string
		csrf       bool
		resolveErr error
		want       int
	}{
		{"owner", owner, `{"engine":"env","key":"KEY"}`, true, nil, http.StatusOK},
		{"member", access.Principal{Org: org.DefaultOrgID}, `{"engine":"env","key":"KEY"}`, true, nil, http.StatusForbidden},
		{"invalid", owner, `{"engine":"env"}`, true, nil, http.StatusBadRequest},
		{"cross origin form", owner, `{"engine":"env","key":"KEY"}`, false, nil, http.StatusForbidden},
		{"failure is value free", owner, `{"engine":"env","key":"KEY"}`, true, errors.New("never-return-this-value"), http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := Server{CheckSecret: func(context.Context, secret.SecretRef) (bool, error) { return true, tc.resolveErr }}
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/secret-references/check", strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			if tc.csrf {
				req.Header.Set("X-Archie-CSRF", "1")
			} else {
				req.Header.Set("Origin", "https://outside.example")
			}
			req = req.WithContext(access.WithPrincipal(req.Context(), tc.principal))
			out := httptest.NewRecorder()
			s.handleSecretCheck(out, req)
			if out.Code != tc.want {
				t.Fatalf("status = %d, want %d: %s", out.Code, tc.want, out.Body.String())
			}
			if strings.Contains(out.Body.String(), "never-return-this-value") {
				t.Fatal("secret error leaked")
			}
		})
	}
}
