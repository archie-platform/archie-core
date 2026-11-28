package pkghost

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// ErrWebhookRejected means a payload didn't verify, so intake never saw it.
var ErrWebhookRejected = errors.New("webhook payload did not verify")

// Webhook schemes.
const (
	// SchemeHMAC is an HMAC-SHA256 of the raw body, carried in a header.
	SchemeHMAC = "hmac-sha256"
	// SchemeBearer is a shared token the sender puts in a header, as
	// Alertmanager's webhook does.
	SchemeBearer = "bearer"
)

// Webhook is how core verifies a payload before the package parses it.
type Webhook struct {
	// Scheme is SchemeHMAC, the default, or SchemeBearer.
	Scheme string `json:"scheme,omitzero"`
	// Header holds the signature or the token.
	Header string `json:"header"`
	// Prefix is what precedes the signature in the header, such as "sha256=".
	Prefix string `json:"prefix,omitzero"`
	// Encoding is "hex" or "base64".
	Encoding string `json:"encoding,omitzero"`
	// Secret names the secret grant that holds the shared key.
	Secret string `json:"secret"`
}

func (w *Webhook) validate(_ []Setting, secrets []string) error {
	switch {
	case !slices.Contains([]string{"", SchemeHMAC, SchemeBearer}, w.Scheme):
		return fmt.Errorf("scheme %q is %s or %s", w.Scheme, SchemeHMAC, SchemeBearer)
	case w.Header == "":
		return errors.New("header is required")
	case w.Scheme == SchemeBearer && (w.Encoding != "" || w.Prefix == ""):
		return errors.New("a bearer webhook has a prefix such as \"Bearer \" and no encoding")
	case !slices.Contains([]string{"", "hex", "base64"}, w.Encoding):
		return fmt.Errorf("encoding %q is hex or base64", w.Encoding)
	case !slices.Contains(secrets, w.Secret):
		return fmt.Errorf("secret %q must be one of the package's secret grants", w.Secret)
	}
	return nil
}

// Verify checks body against the signature or token in headers, using key. Header
// names match without regard to case. The comparison takes the same time
// whatever the signature, so a failure leaks nothing about the key.
func (w *Webhook) Verify(body []byte, headers map[string]string, key []byte) error {
	var got string
	for name, v := range headers {
		if strings.EqualFold(name, w.Header) {
			got = v
			break
		}
	}
	got, ok := strings.CutPrefix(got, w.Prefix)
	if !ok || got == "" || len(key) == 0 {
		return ErrWebhookRejected
	}
	if w.Scheme == SchemeBearer {
		if subtle.ConstantTimeCompare([]byte(got), key) != 1 {
			return ErrWebhookRejected
		}
		return nil
	}
	mac := hmac.New(sha256.New, key)
	mac.Write(body)
	want := mac.Sum(nil)
	var sig []byte
	var err error
	if w.Encoding == "base64" {
		sig, err = base64.StdEncoding.DecodeString(got)
	} else {
		sig, err = hex.DecodeString(got)
	}
	if err != nil || subtle.ConstantTimeCompare(sig, want) != 1 {
		return ErrWebhookRejected
	}
	return nil
}
