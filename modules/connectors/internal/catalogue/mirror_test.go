package catalogue

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestMirrorToDirOfflineVerification(t *testing.T) {
	upPub, upPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	wrongPub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	seedB64, mirrorPubB64, err := GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	mirrorSignKey, err := ParsePrivateKey(seedB64)
	if err != nil {
		t.Fatal(err)
	}
	mirrorPubKey, err := ParseKey(mirrorPubB64)
	if err != nil {
		t.Fatal(err)
	}

	upstreamDir := t.TempDir()
	binBytes := []byte("#!/bin/sh\necho mirrored\n")
	sum := sha256.Sum256(binBytes)
	digestHex := hex.EncodeToString(sum[:])
	binPath := filepath.Join(upstreamDir, "vault-bin")
	if err := os.WriteFile(binPath, binBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	body := []byte(`{"issued_at":"2026-11-27T00:00:00Z","extensions":[{"name":"vault","display_name":"Vault","description":"KV secrets","contract":"secretengine","versions":[{"version":"1.2.0","artifact":"vault-bin","digest":"` + digestHex + `"}]}]}`)
	catFile := filepath.Join(upstreamDir, "catalogue.json")
	if err := os.WriteFile(catFile, body, 0o600); err != nil {
		t.Fatal(err)
	}
	sigFile := catFile + ".sig"
	if err := os.WriteFile(sigFile, []byte(base64.StdEncoding.EncodeToString(ed25519.Sign(upPriv, body))), 0o600); err != nil {
		t.Fatal(err)
	}

	fetcher := NewFetcher("")
	mirrorDir := filepath.Join(t.TempDir(), "airgap")

	// A forged upstream signature must fail closed before writing anything.
	if _, err := fetcher.MirrorToDir(t.Context(), catFile, mirrorDir, mirrorPubKey, mirrorSignKey); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("expected ErrBadSignature with wrong key, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(mirrorDir, "catalogue.json")); !os.IsNotExist(err) {
		t.Fatalf("failed mirror created catalogue.json")
	}

	res, err := fetcher.MirrorToDir(t.Context(), catFile, mirrorDir, upPub, mirrorSignKey)
	if err != nil {
		t.Fatalf("MirrorToDir: %v", err)
	}
	if len(res.Mirrored) != 1 || res.Mirrored[0].Digest != digestHex {
		t.Fatalf("unexpected mirror result: %+v", res)
	}

	// Delete the upstream source completely to prove offline independence.
	if err := os.RemoveAll(upstreamDir); err != nil {
		t.Fatal(err)
	}

	offline := NewFetcher(filepath.Join(t.TempDir(), "installed"))
	doc, err := offline.Read(t.Context(), res.CataloguePath, mirrorPubKey)
	if err != nil {
		t.Fatalf("offline Read: %v", err)
	}
	entry, ok := doc.Entry("vault")
	if !ok {
		t.Fatal("mirrored catalogue missing vault")
	}
	v, ok := entry.Version("1.2.0")
	if !ok {
		t.Fatal("mirrored catalogue missing version 1.2.0")
	}
	gotPath, gotDigest, err := offline.FetchVersion(t.Context(), entry.Name, res.CataloguePath, v)
	if err != nil {
		t.Fatalf("offline FetchVersion: %v", err)
	}
	if gotDigest != digestHex {
		t.Fatalf("FetchVersion digest = %q, want %q", gotDigest, digestHex)
	}
	gotBytes, err := os.ReadFile(gotPath) //nolint:gosec // test fixture output under t.TempDir
	if err != nil || string(gotBytes) != string(binBytes) {
		t.Fatalf("mirrored binary mismatch: %v", err)
	}

	// Ensure wrongPub still rejects against the newly signed mirror.
	if _, err := offline.Read(t.Context(), res.CataloguePath, wrongPub); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("expected ErrBadSignature with wrong key on mirror, got %v", err)
	}
}
