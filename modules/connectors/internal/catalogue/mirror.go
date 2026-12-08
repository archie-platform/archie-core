package catalogue

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

// MirrorResult describes the signed offline catalogue written by MirrorToDir.
type MirrorResult struct {
	IssuedAt      time.Time           `json:"issued_at"`
	CataloguePath string              `json:"catalogue_path"`
	SignaturePath string              `json:"signature_path"`
	Mirrored      []MirroredExtension `json:"mirrored"`
}

// MirroredExtension records one extension binary included in the offline mirror.
type MirroredExtension struct {
	Name     string `json:"name"`
	Version  string `json:"version"`
	Contract string `json:"contract"`
	Digest   string `json:"digest"`
	Artifact string `json:"artifact"`
}

// GenerateKeypair creates a fresh Ed25519 signing keypair encoded as base64
// seed (private) and base64 public key.
func GenerateKeypair() (seedBase64, pubBase64 string, err error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return "", "", fmt.Errorf("generate Ed25519 keypair: %w", err)
	}
	return base64.StdEncoding.EncodeToString(priv.Seed()), base64.StdEncoding.EncodeToString(pub), nil
}

// ParsePrivateKey decodes a base64 Ed25519 private key (either a 32-byte seed
// or a 64-byte expanded private key).
func ParsePrivateKey(s string) (ed25519.PrivateKey, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(s))
	if err != nil {
		return nil, errors.New("the signing key must be base64 Ed25519 material")
	}
	switch len(raw) {
	case ed25519.SeedSize:
		return ed25519.NewKeyFromSeed(raw), nil
	case ed25519.PrivateKeySize:
		return ed25519.PrivateKey(raw), nil
	default:
		return nil, errors.New("the signing key must be a 32-byte seed or 64-byte private key")
	}
}

// MirrorToDir downloads and verifies a signed catalogue and all of its extension
// binaries from src, copies them into destDir, and emits a re-signed offline
// catalogue.json and catalogue.json.sig for air-gapped stages.
func (f *Fetcher) MirrorToDir(ctx context.Context, src, destDir string, verifyKey ed25519.PublicKey, signKey ed25519.PrivateKey) (MirrorResult, error) {
	if destDir == "" {
		return MirrorResult{}, errors.New("destination directory is required")
	}
	if len(verifyKey) != ed25519.PublicKeySize {
		return MirrorResult{}, errors.New("valid upstream Ed25519 public key is required")
	}
	if len(signKey) != ed25519.PrivateKeySize {
		return MirrorResult{}, errors.New("valid internal Ed25519 private key is required")
	}

	doc, err := f.Read(ctx, src, verifyKey)
	if err != nil {
		return MirrorResult{}, fmt.Errorf("read upstream catalogue %s: %w", src, err)
	}

	if err := os.MkdirAll(destDir, 0o750); err != nil {
		return MirrorResult{}, fmt.Errorf("create mirror directory: %w", err)
	}
	stagingDir, err := os.MkdirTemp(destDir, ".mirror-stage-*")
	if err != nil {
		return MirrorResult{}, fmt.Errorf("create staging directory: %w", err)
	}
	defer func() { _ = os.RemoveAll(stagingDir) }()

	stageFetcher := &Fetcher{Dir: stagingDir, Client: f.Client, Auth: f.Auth}
	outDoc := Document{
		IssuedAt:   doc.IssuedAt,
		Extensions: make([]Entry, 0, len(doc.Extensions)),
	}
	var mirrored []MirroredExtension

	for _, entry := range doc.Extensions {
		outEntry, items, err := stageFetcher.mirrorEntry(ctx, src, destDir, entry)
		if err != nil {
			return MirrorResult{}, err
		}
		outDoc.Extensions = append(outDoc.Extensions, outEntry)
		mirrored = append(mirrored, items...)
	}

	body, err := json.Marshal(outDoc)
	if err != nil {
		return MirrorResult{}, fmt.Errorf("encode mirrored catalogue: %w", err)
	}
	sig := base64.StdEncoding.EncodeToString(ed25519.Sign(signKey, body))
	catPath := filepath.Join(destDir, "catalogue.json")
	sigPath := filepath.Join(destDir, "catalogue.json.sig")
	if err := writeAtomic(catPath, body, 0o600); err != nil {
		return MirrorResult{}, err
	}
	if err := writeAtomic(sigPath, append([]byte(sig), '\n'), 0o600); err != nil {
		return MirrorResult{}, err
	}
	return MirrorResult{
		IssuedAt:      doc.IssuedAt,
		CataloguePath: catPath,
		SignaturePath: sigPath,
		Mirrored:      mirrored,
	}, nil
}

func (f *Fetcher) mirrorEntry(ctx context.Context, src, destDir string, entry Entry) (Entry, []MirroredExtension, error) {
	if !entryName.MatchString(entry.Name) {
		return Entry{}, nil, fmt.Errorf("extension name %q is invalid", entry.Name)
	}
	versions := make([]Version, 0, len(entry.Versions))
	mirrored := make([]MirroredExtension, 0, len(entry.Versions))
	for _, v := range entry.Versions {
		if err := checkMirrorSegment(v.Version); err != nil {
			return Entry{}, nil, fmt.Errorf("extension %s version %q: %w", entry.Name, v.Version, err)
		}
		fetchedPath, digestHex, err := f.FetchVersion(ctx, entry.Name, src, v)
		if err != nil {
			return Entry{}, nil, fmt.Errorf("fetch %s %s: %w", entry.Name, v.Version, err)
		}
		relArtifact := path.Join("artifacts", entry.Name, v.Version, entry.Name)
		targetPath := filepath.Join(destDir, filepath.FromSlash(relArtifact))
		if err := copyVerifiedExecutable(fetchedPath, targetPath, digestHex); err != nil {
			return Entry{}, nil, fmt.Errorf("stage %s %s: %w", entry.Name, v.Version, err)
		}
		versions = append(versions, Version{
			Version:   v.Version,
			Artifact:  relArtifact,
			Digest:    digestHex,
			Grants:    v.Grants,
			Settings:  v.Settings,
			Manifest:  v.Manifest,
			Released:  v.Released,
			Changes:   v.Changes,
			MinArchie: v.MinArchie,
		})
		mirrored = append(mirrored, MirroredExtension{
			Name:     entry.Name,
			Version:  v.Version,
			Contract: entry.Contract,
			Digest:   digestHex,
			Artifact: relArtifact,
		})
	}
	entry.Versions = versions
	return entry, mirrored, nil
}

func checkMirrorSegment(segment string) error {
	if segment == "" || segment == "." || segment == ".." || strings.ContainsAny(segment, `/\`) {
		return errors.New("version contains a forbidden path segment")
	}
	return nil
}

func copyVerifiedExecutable(srcPath, dstPath, wantDigest string) error {
	if err := os.MkdirAll(filepath.Dir(dstPath), 0o750); err != nil {
		return err
	}
	src, err := os.Open(filepath.Clean(srcPath))
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()

	tmp, err := os.CreateTemp(filepath.Dir(dstPath), ".bin-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()

	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(tmp, h), src); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if hex.EncodeToString(h.Sum(nil)) != wantDigest {
		return ErrDigestMismatch
	}
	if err := os.Chmod(tmpName, 0o700); err != nil { //nolint:gosec // mirrored extension binary must be executable
		return err
	}
	return os.Rename(tmpName, dstPath)
}

func writeAtomic(dstPath string, data []byte, mode os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(dstPath), ".tmp-*")
	if err != nil {
		return fmt.Errorf("write %s: %w", dstPath, err)
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write %s: %w", dstPath, err)
	}
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod %s: %w", dstPath, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close %s: %w", dstPath, err)
	}
	if err := os.Rename(tmpName, dstPath); err != nil {
		return fmt.Errorf("rename %s: %w", dstPath, err)
	}
	return nil
}
