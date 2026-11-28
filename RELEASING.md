# Releasing

One `v*` tag names a release of the `archie` backend. The dashboard is
released from archie-frontend on its own tags, and the Helm chart and Compose
file pin a backend and dashboard pair that work together.

## Cutting a release

```bash
task release RELEASE=minor        # or major, patch, or an exact version
git push origin "$(git describe --exact-match --match 'v*' HEAD)"
```

`task release` refuses a dirty tree, a branch other than `main` and an
existing tag, then tags `vx.y.z`. Push only the new tag: the local clone also
holds tags from the earlier history, which this repository never carries.

## What a release publishes

The tag push runs `.github/workflows/release.yml`:

- **Gate.** `task check TEST_FLAGS=-count=1` and `govulncheck`.
- **Image.** `ghcr.io/archie-platform/archie:v<version>` with an SBOM and
  provenance, signed with cosign keyless signing.
- **Release page.** The commit subjects since the previous tag, with a static
  `linux/amd64` binary and its SHA-256 sum attached.

Actions run the workflow from the tagged commit, so a fix to `release.yml`
reaches a release only if it is an ancestor of the tag. Cut a new release
rather than committing the fix on top of a tagged one.

## Verifying an image

```bash
cosign verify ghcr.io/archie-platform/archie:v1.64.0 \
  --certificate-identity-regexp '^https://github.com/archie-platform/archie-core/' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
```
