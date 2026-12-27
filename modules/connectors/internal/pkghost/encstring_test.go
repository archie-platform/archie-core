package pkghost

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	json "encoding/json/v2"
	"errors"
	"strings"
	"testing"

	"github.com/archie-platform/archie-core/modules/connectors/internal/script"
)

func encryptEncStringForTest(t *testing.T, key, iv, plain []byte) string {
	t.Helper()
	block, err := aes.NewCipher(key[:32])
	if err != nil {
		t.Fatal(err)
	}
	padLen := aes.BlockSize - (len(plain) % aes.BlockSize)
	padded := append(append([]byte(nil), plain...), bytes.Repeat([]byte{byte(padLen)}, padLen)...)
	ct := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(ct, padded)
	m := hmac.New(sha256.New, key[32:64])
	m.Write(iv)
	m.Write(ct)
	mac := m.Sum(nil)
	return "2." + base64.StdEncoding.EncodeToString(iv) + "|" +
		base64.StdEncoding.EncodeToString(ct) + "|" +
		base64.StdEncoding.EncodeToString(mac)
}

// TestBitwardenAccessTokenDerivationVector guards the HKDF-SHA256 derivation
// against the official test vector from bitwarden/sdk-internal
// (crates/bitwarden-core/src/auth/access_token.rs).
func TestBitwardenAccessTokenDerivationVector(t *testing.T) {
	const (
		//nolint:gosec // official public test vector from bitwarden/sdk-internal
		vectorToken = "0.ec2c1d46-6a4b-4751-a310-af9601317f2d.C2IgxjjLF7qSshsbwe8JGcbM075YXw:X8vbvA0bduihIDe/qrzIQQ=="
		//nolint:gosec // expected derived key for the test vector above
		wantB64 = "H9/oIRLtL9nGCQOVDjSMoEbJsjWXSOCb3qeyDt6ckzS3FhyboEDWyTP/CQfbIszNmAVg2ExFganG1FVFGXO/Jg=="
	)
	for _, tc := range []struct {
		name    string
		token   string
		wantErr bool
	}{
		{name: "padded seed", token: vectorToken},
		{name: "unpadded seed", token: strings.TrimRight(vectorToken, "=")},
		{name: "wrong version", token: "1.ec2c1d46-6a4b-4751-a310-af9601317f2d.secret:X8vbvA0bduihIDe/qrzIQQ==", wantErr: true}, //nolint:gosec // fake malformed token fixture
		{name: "missing seed", token: "0.ec2c1d46-6a4b-4751-a310-af9601317f2d.secret", wantErr: true},                           //nolint:gosec // fake malformed token fixture
		{name: "short seed", token: "0.ec2c1d46-6a4b-4751-a310-af9601317f2d.secret:AAAA", wantErr: true},                        //nolint:gosec // fake malformed token fixture
	} {
		t.Run(tc.name, func(t *testing.T) {
			key, _, err := deriveBitwardenAccessTokenKey([]byte(tc.token))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("deriveBitwardenAccessTokenKey(%q) succeeded, want error", tc.token)
				}
				return
			}
			if err != nil {
				t.Fatalf("deriveBitwardenAccessTokenKey: %v", err)
			}
			if got := base64.StdEncoding.EncodeToString(key); got != wantB64 {
				t.Fatalf("derived key = %q, want %q", got, wantB64)
			}
		})
	}
}

// TestDecryptEncStringVerifiesMACBeforeDecrypting guards the cryptographic
// boundary: only EncString type 2 is accepted, a tampered MAC, IV or
// ciphertext is refused with ErrInvalidMAC before decryption, and valid
// ciphertexts round-trip.
func TestDecryptEncStringVerifiesMACBeforeDecrypting(t *testing.T) {
	//nolint:gosec // official public test vector from bitwarden/sdk-internal
	const vectorToken = "0.ec2c1d46-6a4b-4751-a310-af9601317f2d.C2IgxjjLF7qSshsbwe8JGcbM075YXw:X8vbvA0bduihIDe/qrzIQQ=="
	key, _, err := deriveBitwardenAccessTokenKey([]byte(vectorToken))
	if err != nil {
		t.Fatal(err)
	}
	iv := bytes.Repeat([]byte{0x42}, aes.BlockSize)
	valid := encryptEncStringForTest(t, key, iv, []byte("top-secret-value"))

	parts := strings.Split(strings.TrimPrefix(valid, "2."), "|")
	tamper := func(idx int) string {
		cp := append([]string(nil), parts...)
		raw, err := base64.StdEncoding.DecodeString(cp[idx])
		if err != nil {
			t.Fatal(err)
		}
		raw[0] ^= 0xff
		cp[idx] = base64.StdEncoding.EncodeToString(raw)
		return "2." + strings.Join(cp, "|")
	}

	tests := []struct {
		name      string
		enc       string
		wantPlain string
		wantErr   error
		wantAny   bool
	}{
		{name: "valid encstring", enc: valid, wantPlain: "top-secret-value"},
		{name: "tampered MAC", enc: tamper(2), wantErr: ErrInvalidMAC},
		{name: "tampered ciphertext", enc: tamper(1), wantErr: ErrInvalidMAC},
		{name: "tampered IV", enc: tamper(0), wantErr: ErrInvalidMAC},
		{name: "unauthenticated type 0 refused", enc: "0." + parts[0] + "|" + parts[1], wantAny: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := decryptEncString(key, tc.enc, 4096)
			switch {
			case tc.wantErr != nil:
				if !errors.Is(err, tc.wantErr) || len(got) != 0 {
					t.Fatalf("decryptEncString = (%q, %v), want (nil, %v)", got, err, tc.wantErr)
				}
			case tc.wantAny:
				if err == nil || len(got) != 0 {
					t.Fatalf("decryptEncString = (%q, %v), want error", got, err)
				}
			default:
				if err != nil || string(got) != tc.wantPlain {
					t.Fatalf("decryptEncString = (%q, %v), want %q", got, err, tc.wantPlain)
				}
			}
		})
	}
}

type mapSecretReader map[string]string

func (m mapSecretReader) Secret(_ context.Context, ref string) ([]byte, error) {
	return []byte(m[ref]), nil
}

type recordCollector struct{ records []Record }

func (c *recordCollector) Record(_ context.Context, r Record) { c.records = append(c.records, r) }

// TestHostCryptoDecryptEncStringScrubsPlaintext guards the host function
// boundary: crypto.decrypt opens a wrapped Bitwarden organization key inside
// the host using a granted credential slot, refuses ungranted slots and
// tampered MACs, and remembers the plaintext so it never appears in records.
func TestHostCryptoDecryptEncStringScrubsPlaintext(t *testing.T) {
	//nolint:gosec // plainly fake Bitwarden access token for unit testing
	const accessToken = "0.ec2c1d46-6a4b-4751-a310-af9601317f2d.fake-client-secret-never-logged:X8vbvA0bduihIDe/qrzIQQ=="
	tokenKey, _, err := deriveBitwardenAccessTokenKey([]byte(accessToken))
	if err != nil {
		t.Fatal(err)
	}
	orgKey := make([]byte, 64)
	for i := range orgKey {
		orgKey[i] = byte(i + 1)
	}
	envJSON, err := json.Marshal(map[string]string{"encryptionKey": base64.StdEncoding.EncodeToString(orgKey)})
	if err != nil {
		t.Fatal(err)
	}
	iv := bytes.Repeat([]byte{0x11}, aes.BlockSize)
	envelope := encryptEncStringForTest(t, tokenKey, iv, envJSON)
	secretCT := encryptEncStringForTest(t, orgKey, iv, []byte("plaintext-must-be-scrubbed"))

	man, err := ParseManifest([]byte(`{
		"name": "test-bws",
		"version": "0.1.0",
		"display_name": "Test BWS",
		"description": "Test",
		"grants": {"secrets": ["bws.access_token"]},
		"operations": [{
			"name": "read",
			"description": "read",
			"class": "secret",
			"input": {"type": "object"},
			"effect": {"read_only": true, "secret_access": true, "summary": "read"}
		}]
	}`))
	if err != nil {
		t.Fatal(err)
	}
	src := `function run(req) {
		var p = crypto.decrypt(req.input.ref, req.input.ct, req.input.env);
		log("info", "saw " + p);
		return { output: p };
	}`
	rt, err := script.New(script.DefaultLimits).Load(t.Context(), man.Name, src)
	if err != nil {
		t.Fatal(err)
	}
	pkg, err := New(man, rt)
	if err != nil {
		t.Fatal(err)
	}
	rec := &recordCollector{}
	hf := NewHostFunctions(man, Backends{
		Secrets: mapSecretReader{"bws.access_token": accessToken},
		Record:  rec,
	}, DefaultHostLimits)
	if err := hf.Bind(rt); err != nil {
		t.Fatal(err)
	}

	in, _ := json.Marshal(map[string]string{"ref": "bws.access_token", "ct": secretCT, "env": envelope})
	out, err := pkg.Run(t.Context(), Call{Operation: "read", Input: in, Digest: Digest("read", in)})
	if err != nil {
		t.Fatalf("pkg.Run: %v", err)
	}
	if out.Value != "plaintext-must-be-scrubbed" || !out.Secret {
		t.Fatalf("out = %+v, want decrypted secret", out)
	}
	for _, r := range rec.records {
		combined := string(r.Request) + string(r.Response) + r.Error
		for _, leaked := range []string{"plaintext-must-be-scrubbed", "fake-client-secret-never-logged", "X8vbvA0bduihIDe/qrzIQQ=="} {
			if strings.Contains(combined, leaked) {
				t.Errorf("record %s leaked %q", r.Function, leaked)
			}
		}
	}

	// Ungranted slot must be refused.
	badSlot, _ := json.Marshal(map[string]string{"ref": "other.slot", "ct": secretCT, "env": envelope})
	if _, err := pkg.Run(t.Context(), Call{Operation: "read", Input: badSlot, Digest: Digest("read", badSlot)}); err == nil {
		t.Fatal("ungranted credential slot succeeded, want error")
	}

	// Tampered MAC must fail.
	parts := strings.Split(strings.TrimPrefix(secretCT, "2."), "|")
	macBytes, _ := base64.StdEncoding.DecodeString(parts[2])
	macBytes[0] ^= 0xff
	tampered := "2." + parts[0] + "|" + parts[1] + "|" + base64.StdEncoding.EncodeToString(macBytes)
	badMAC, _ := json.Marshal(map[string]string{"ref": "bws.access_token", "ct": tampered, "env": envelope})
	if _, err := pkg.Run(t.Context(), Call{Operation: "read", Input: badMAC, Digest: Digest("read", badMAC)}); err == nil {
		t.Fatal("tampered MAC succeeded, want error")
	}
}
