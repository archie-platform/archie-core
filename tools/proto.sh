#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "$0")/.."

case "${1:-}" in
  install)
    # buf ships checksummed release binaries; building it from source is slower.
    buf_version=v1.71.0
    buf_asset="buf-$(uname -s)-$(uname -m)"
    bin_dir="$(go env GOBIN)"
    bin_dir="${bin_dir:-$(go env GOPATH)/bin}"
    download=$(mktemp -d)
    trap 'rm -rf "$download"' EXIT
    base="https://github.com/bufbuild/buf/releases/download/${buf_version}"
    curl -fsSL -o "$download/$buf_asset" "$base/$buf_asset"
    curl -fsSL -o "$download/sha256.txt" "$base/sha256.txt"
    (cd "$download" && grep " ${buf_asset}\$" sha256.txt | sha256sum -c --quiet -)
    mkdir -p "$bin_dir"
    install -m 0755 "$download/$buf_asset" "$bin_dir/buf"
    go install google.golang.org/protobuf/cmd/protoc-gen-go@v1.36.11
    go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@v1.6.2
    ;;
  generate)
    (cd proto && buf generate)
    gofumpt -w internal/contracts
    ;;
  lint)
    (cd proto && buf lint)
    # A missing main ref is an error; only the initial introduction of proto
    # has no published contract to compare. Tags in CI also need this ref.
    git rev-parse --verify refs/heads/main >/dev/null
    if git cat-file -e main:proto/buf.yaml 2>/dev/null; then
      # Compare against an export of main, not the git dir: buf clones a git
      # input, which git refuses when the checkout's owner differs from the
      # runner's (a task container's gate runs as root).
      baseline=$(mktemp -d)
      trap 'rm -rf "$baseline"' EXIT
      git archive main proto | tar -x -C "$baseline"
      buf breaking proto --against "$baseline/proto"
    else
      echo 'No proto baseline on main yet; checking the first contract with buf lint.'
    fi
    ;;
  check)
    bash tools/proto.sh generate
    git diff --exit-code -- internal/contracts
    if [[ -n "$(git ls-files --others --exclude-standard -- internal/contracts)" ]]; then
      echo 'Generated contracts are untracked; add them before running proto:check.' >&2
      exit 1
    fi
    ;;
  *)
    echo 'usage: bash tools/proto.sh {install|generate|lint|check}' >&2
    exit 2
    ;;
esac
