package catalogue

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"oras.land/oras-go/v2/registry/remote/auth"
)

// ErrDigestMismatch means an artifact is not the binary the catalogue pins.
var ErrDigestMismatch = errors.New("the artifact does not match its digest")

const (
	// maxArtifact bounds a binary fetch.
	maxArtifact = 512 << 20
	// maxDocument bounds a catalogue and its signature.
	maxDocument = 1 << 20
)

// Fetcher reads catalogues and artifacts from an OCI repository, https URL,
// or path on this host.
type Fetcher struct {
	// Dir is where verified artifacts are kept, one directory per digest.
	Dir    string
	Client *http.Client
	Auth   auth.CredentialFunc
}

// NewFetcher returns a Fetcher that keeps artifacts under dir.
func NewFetcher(dir string) *Fetcher {
	return &Fetcher{Dir: dir, Client: &http.Client{Timeout: 5 * time.Minute}}
}

// CheckSource accepts OCI repositories, HTTPS URLs, loopback HTTP URLs and absolute paths.
func CheckSource(loc string) error {
	if isOCI(loc) || checkLocation(loc) == nil {
		return nil
	}
	return errors.New("use an OCI repository, an HTTPS URL or an absolute path")
}

func checkLocation(loc string) error {
	if strings.HasPrefix(loc, "/") {
		return nil
	}
	u, err := url.Parse(loc)
	if err != nil || u.Host == "" {
		return errors.New("the location is an https URL or an absolute path")
	}
	if u.Scheme == "https" || (u.Scheme == "http" && loopback(u.Hostname())) {
		return nil
	}
	return errors.New("the location is an https URL or an absolute path")
}

func loopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// Resolve returns ref as an absolute location: a relative reference is read
// from beside base.
func Resolve(base, ref string) (string, error) {
	if strings.HasPrefix(ref, "/") {
		return ref, nil
	}
	if u, err := url.Parse(ref); err == nil && u.Scheme != "" {
		return ref, nil
	}
	if strings.HasPrefix(base, "/") {
		return path.Join(path.Dir(base), ref), nil
	}
	b, err := url.Parse(base)
	if err != nil {
		return "", err
	}
	r, err := b.Parse(ref)
	if err != nil {
		return "", err
	}
	return r.String(), nil
}

func (f *Fetcher) open(ctx context.Context, loc string) (io.ReadCloser, error) {
	if err := checkLocation(loc); err != nil {
		return nil, fmt.Errorf("%q: %w", loc, err)
	}
	if strings.HasPrefix(loc, "/") {
		return os.Open(filepath.Clean(loc))
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, loc, nil)
	if err != nil {
		return nil, err
	}
	resp, err := f.Client.Do(req) //nolint:gosec // the location is the operator's catalogue source or an artifact a signed catalogue names
	if err != nil {
		return nil, fmt.Errorf("fetch %s: %w", loc, err)
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("fetch %s: status %d", loc, resp.StatusCode)
	}
	return resp.Body, nil
}

// Read verifies a catalogue from an OCI repository or a document with a
// detached signature.
func (f *Fetcher) Read(ctx context.Context, loc string, key ed25519.PublicKey) (Document, error) {
	if isOCI(loc) {
		return f.ReadOCI(ctx, loc, key)
	}
	body, err := f.readAll(ctx, loc)
	if err != nil {
		return Document{}, err
	}
	signature, err := f.readAll(ctx, loc+".sig")
	if err != nil {
		return Document{}, err
	}
	return Verify(body, signature, key)
}

func (f *Fetcher) readAll(ctx context.Context, loc string) ([]byte, error) {
	r, err := f.open(ctx, loc)
	if err != nil {
		return nil, err
	}
	defer func() { _ = r.Close() }()
	data, err := io.ReadAll(io.LimitReader(r, maxDocument+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxDocument {
		return nil, fmt.Errorf("%s exceeds the size limit", loc)
	}
	return data, nil
}

// FetchVersion saves the verified binary and returns its path and SHA-256.
// OCI catalogue entries pin the manifest. The host checks the binary's own
// digest before starting it.
func (f *Fetcher) FetchVersion(ctx context.Context, name, location string, v Version) (path, digest string, err error) {
	if b := v.binary; b != nil {
		layer, err := fetchLayer(ctx, b.repository, b.layer, 64<<20)
		if err != nil {
			return "", "", err
		}
		binary := layer
		if !b.script {
			binary, err = readBinary(bytes.NewReader(layer), b.layer.MediaType, b.path)
			if err != nil {
				return "", "", err
			}
		}
		sum := sha256.Sum256(binary)
		digest := hex.EncodeToString(sum[:])
		path, err := f.keep(bytes.NewReader(binary), name, digest)
		return path, digest, err
	}
	loc, err := Resolve(location, v.Artifact)
	if err != nil {
		return "", "", err
	}
	path, err = f.Fetch(ctx, name, loc, v.Digest)
	return path, v.Digest, err
}

// Fetch reads the artifact at loc and keeps it as an executable under Dir,
// named for the extension and its digest. Nothing is kept unless the bytes hash
// to digest, a hex SHA-256. It returns the path of the kept binary.
func (f *Fetcher) Fetch(ctx context.Context, name, loc, digest string) (string, error) {
	want, err := NormalDigest(digest)
	if err != nil {
		return "", err
	}
	dir := filepath.Join(f.Dir, name, want)
	final := filepath.Join(dir, name)
	if got, err := fileDigest(final); err == nil && got == want {
		return final, nil
	}
	src, err := f.open(ctx, loc)
	if err != nil {
		return "", err
	}
	defer func() { _ = src.Close() }()
	return f.keep(src, name, want)
}

func (f *Fetcher) keep(src io.Reader, name, want string) (string, error) {
	dir := filepath.Join(f.Dir, name, want)
	final := filepath.Join(dir, name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(dir, "fetch-*")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), io.LimitReader(src, maxArtifact+1))
	if err != nil {
		_ = tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	if n > maxArtifact {
		return "", errors.New("artifact exceeds the size limit")
	}
	if hex.EncodeToString(h.Sum(nil)) != want {
		return "", ErrDigestMismatch
	}
	if err := os.Chmod(tmp.Name(), 0o700); err != nil { //nolint:gosec // the verified binary must be executable
		return "", err
	}
	if err := os.Rename(tmp.Name(), final); err != nil {
		return "", err
	}
	return final, nil
}

// Forget deletes every artifact kept for name.
func (f *Fetcher) Forget(name string) error {
	return os.RemoveAll(filepath.Join(f.Dir, name))
}

func fileDigest(p string) (string, error) {
	file, err := os.Open(filepath.Clean(p))
	if err != nil {
		return "", err
	}
	defer func() { _ = file.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
