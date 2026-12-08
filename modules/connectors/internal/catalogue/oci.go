package catalogue

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"time"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"gopkg.in/yaml.v3"
	"oras.land/oras-go/v2/registry"
	"oras.land/oras-go/v2/registry/remote"
	"oras.land/oras-go/v2/registry/remote/auth"
)

const (
	catalogueSignature = "dev.archie.catalogue.signature.v1"
	packageDescriptor  = "dev.archie.package.v1"
	scriptDescriptor   = "dev.archie.script.v1"
	maxManifestBytes   = 256 << 10
)

type publishedPackage struct {
	Name        string `json:"name"`
	Surface     string `json:"surface"`
	Version     string `json:"version"`
	Description string `json:"description"`
	Reference   string `json:"reference"`
	Digest      string `json:"digest"`
}

type packageMetadata struct {
	APIVersion  string `yaml:"apiVersion"`
	DisplayName string `yaml:"displayName"`
	Version     string `yaml:"version"`
	Grants      Grants `yaml:"grants"`
	Authority   struct {
		EgressHosts        []string `yaml:"egressHosts"`
		Env                []string `yaml:"env"`
		CredentialServices []string `yaml:"credentialServices"`
	} `yaml:"authority"`
	Settings      []Setting `yaml:"settings"`
	Contributions struct {
		Extensions []struct {
			Surface string `yaml:"surface"`
			Path    string `yaml:"path"`
		} `yaml:"extensions"`
	} `yaml:"contributes"`
	Files []struct {
		Path string `yaml:"path"`
		Mode uint32 `yaml:"mode"`
	} `yaml:"files"`
}

type ociBinary struct {
	repository *remote.Repository
	layer      ocispec.Descriptor
	path       string
	script     bool
}

func isOCI(loc string) bool {
	ref, err := registry.ParseReference(loc)
	return err == nil && ref.Reference == "" && !strings.Contains(loc, "://")
}

func (f *Fetcher) repository(loc string) (*remote.Repository, error) {
	if !isOCI(loc) {
		return nil, fmt.Errorf("%q is not an OCI repository", loc)
	}
	r, err := remote.NewRepository(loc)
	if err != nil {
		return nil, err
	}
	host := r.Reference.Host()
	if hostname, _, err := net.SplitHostPort(host); err == nil {
		host = hostname
	}
	r.PlainHTTP = loopback(strings.Trim(host, "[]"))
	r.Client = &auth.Client{Client: f.Client, Credential: f.Auth, Cache: auth.NewCache()}
	return r, nil
}

// ReadOCI verifies the catalogue signature, then checks each package manifest
// against the digest in the signed catalogue.
func (f *Fetcher) ReadOCI(ctx context.Context, loc string, key ed25519.PublicKey) (Document, error) {
	r, err := f.repository(loc)
	if err != nil {
		return Document{}, err
	}
	manifest, err := fetchManifest(ctx, r, "latest", "")
	if err != nil {
		return Document{}, err
	}
	body, err := fetchLayer(ctx, r, manifest.Layers[0], maxDocument)
	if err != nil {
		return Document{}, err
	}
	if err := verifySignature(body, []byte(manifest.Annotations[catalogueSignature]), key); err != nil {
		return Document{}, err
	}
	var published struct {
		IssuedAt time.Time          `json:"issued_at"`
		Packages []publishedPackage `json:"packages"`
	}
	if err := json.Unmarshal(body, &published, json.RejectUnknownMembers(true)); err != nil {
		return Document{}, fmt.Errorf("catalogue: %w", err)
	}
	doc := Document{IssuedAt: published.IssuedAt}
	if doc.IssuedAt.IsZero() {
		return Document{}, errors.New("catalogue has no issue time")
	}
	for _, p := range published.Packages {
		if contractOf(p.Surface) == "" {
			continue
		}
		entry, err := f.readPackage(ctx, p)
		if err != nil {
			return Document{}, fmt.Errorf("catalogue package %s: %w", p.Name, err)
		}
		doc.Extensions = append(doc.Extensions, entry)
	}
	return normaliseDocument(doc)
}

func contractOf(surface string) string {
	switch surface {
	case "connectors":
		return "connector"
	case "guards":
		return "guard"
	case "secret-engines":
		return "secretengine"
	default:
		return ""
	}
}

func (f *Fetcher) readPackage(ctx context.Context, p publishedPackage) (Entry, error) {
	if !strings.HasPrefix(p.Digest, "sha256:") {
		return Entry{}, errors.New("package pin must be a SHA-256 digest")
	}
	if _, err := NormalDigest(p.Digest); err != nil {
		return Entry{}, err
	}
	r, err := f.repository(p.Reference)
	if err != nil {
		return Entry{}, err
	}
	manifest, err := fetchManifest(ctx, r, p.Digest, p.Digest)
	if err != nil {
		return Entry{}, err
	}
	if declaration := manifest.Annotations[scriptDescriptor]; declaration != "" {
		return scriptPackageEntry(p, r, manifest.Layers[0], declaration)
	}
	return legacyPackageEntry(p, r, manifest)
}

func scriptPackageEntry(p publishedPackage, r *remote.Repository, layer ocispec.Descriptor, declaration string) (Entry, error) {
	meta, grants, settings, err := ScriptMetadata([]byte(declaration))
	if err != nil {
		return Entry{}, err
	}
	if meta.Name != p.Name || meta.Version != p.Version || scriptContract(meta) != contractOf(p.Surface) {
		return Entry{}, errors.New("script manifest does not match the published extension")
	}
	return Entry{
		Name: p.Name, DisplayName: meta.DisplayName, Description: meta.Description, Contract: scriptContract(meta),
		Versions: []Version{{
			Version: p.Version, Artifact: p.Reference, Digest: p.Digest, Grants: grants, Settings: settings,
			Manifest: []byte(declaration), binary: &ociBinary{repository: r, layer: layer, script: true},
		}},
	}, nil
}

func legacyPackageEntry(p publishedPackage, r *remote.Repository, manifest ocispec.Manifest) (Entry, error) {
	var meta packageMetadata
	if err := yaml.Unmarshal([]byte(manifest.Annotations[packageDescriptor]), &meta); err != nil {
		return Entry{}, err
	}
	contract := contractOf(p.Surface)
	extensions := meta.Contributions.Extensions
	if meta.APIVersion != packageDescriptor || meta.Version != p.Version || len(extensions) != 1 || extensions[0].Surface != contract {
		return Entry{}, errors.New("descriptor does not match the published extension")
	}
	binary := extensions[0].Path
	if binary != "bin/"+p.Name || !entryName.MatchString(p.Name) {
		return Entry{}, errors.New("descriptor does not name the package binary")
	}
	for _, file := range meta.Files {
		if file.Path == binary && file.Mode&0o100 != 0 {
			return packageEntry(p, meta, &ociBinary{repository: r, layer: manifest.Layers[0], path: binary}), nil
		}
	}
	return Entry{}, errors.New("descriptor does not list an executable package binary")
}

func packageEntry(p publishedPackage, meta packageMetadata, binary *ociBinary) Entry {
	grants := Grants{
		Egress:      append(meta.Grants.Egress, meta.Authority.EgressHosts...),
		Env:         append(meta.Grants.Env, meta.Authority.Env...),
		Credentials: append(meta.Grants.Credentials, meta.Authority.CredentialServices...),
	}
	return Entry{
		Name: p.Name, DisplayName: meta.DisplayName, Description: p.Description, Contract: contractOf(p.Surface),
		Versions: []Version{{Version: p.Version, Artifact: p.Reference, Digest: p.Digest, Grants: grants, Settings: meta.Settings, binary: binary}},
	}
}

func fetchManifest(ctx context.Context, r *remote.Repository, ref, pin string) (ocispec.Manifest, error) {
	_, stream, err := r.FetchReference(ctx, ref)
	if err != nil {
		return ocispec.Manifest{}, fmt.Errorf("fetch %s@%s: %w", r.Reference.Repository, ref, err)
	}
	raw, err := readBounded(stream, maxManifestBytes)
	if err != nil {
		return ocispec.Manifest{}, err
	}
	if pin != "" && contentDigest(raw) != pin {
		return ocispec.Manifest{}, errors.New("package manifest digest mismatch")
	}
	var manifest ocispec.Manifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return ocispec.Manifest{}, err
	}
	if manifest.SchemaVersion != 2 || len(manifest.Layers) != 1 {
		return ocispec.Manifest{}, errors.New("expected an OCI manifest with one layer")
	}
	return manifest, nil
}

func fetchLayer(ctx context.Context, r *remote.Repository, layer ocispec.Descriptor, limit int64) ([]byte, error) {
	if layer.Size < 0 || layer.Size > limit {
		return nil, errors.New("OCI layer exceeds the size limit")
	}
	stream, err := r.Fetch(ctx, layer)
	if err != nil {
		return nil, err
	}
	body, err := readBounded(stream, limit)
	if err != nil {
		return nil, err
	}
	if int64(len(body)) != layer.Size || contentDigest(body) != layer.Digest.String() {
		return nil, errors.New("OCI layer digest or size mismatch")
	}
	return body, nil
}

func readBounded(stream io.ReadCloser, limit int64) ([]byte, error) {
	defer func() { _ = stream.Close() }()
	data, err := io.ReadAll(io.LimitReader(stream, limit+1))
	if int64(len(data)) > limit {
		return nil, errors.New("OCI content exceeds the size limit")
	}
	return data, err
}

func contentDigest(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func readBinary(r io.Reader, mediaType, name string) ([]byte, error) {
	switch mediaType {
	case ocispec.MediaTypeImageLayer:
	case ocispec.MediaTypeImageLayerGzip:
		gz, err := gzip.NewReader(r)
		if err != nil {
			return nil, err
		}
		defer func() { _ = gz.Close() }()
		r = gz
	default:
		return nil, fmt.Errorf("unsupported package layer media type %q", mediaType)
	}
	tr := tar.NewReader(io.LimitReader(r, maxArtifact+1))
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil, errors.New("package layer does not contain its binary")
		}
		if err != nil {
			return nil, err
		}
		if h.Name != name {
			continue
		}
		if h.Typeflag != tar.TypeReg || h.Mode&0o100 == 0 || h.Size <= 0 || h.Size > maxArtifact {
			return nil, errors.New("package layer does not contain a regular executable binary")
		}
		return io.ReadAll(tr)
	}
}
