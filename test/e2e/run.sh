#!/bin/sh
# Runs the end-to-end suite in a privileged Linux container (root inside,
# real kernel: fanotify, tmpfs mounts, users). Extra arguments are passed to
# `go test`, e.g.:  test/e2e/run.sh -run 'TestE2E/permissions'
# Environment: IW_E2E_LOG=1 prints the daemon log tail even on success.
set -eu

cd "$(dirname "$0")/../.."

image="${GO_IMAGE:-golang:1.26-bookworm}"
modcache="$(go env GOMODCACHE 2>/dev/null || true)"
[ -n "$modcache" ] || modcache="$HOME/go/pkg/mod"
mkdir -p "$modcache"

args=""
for a in "$@"; do
	# Quote every argument for the inner shell.
	args="$args '$(printf '%s' "$a" | sed "s/'/'\\\\''/g")'"
done

exec docker run --rm --privileged \
	-v "$PWD":/src \
	-v "$modcache":/go/pkg/mod \
	-v iw-gocache:/root/.cache/go-build \
	-w /src \
	-e IW_E2E_LOG="${IW_E2E_LOG:-}" \
	"$image" \
	sh -c "go test -tags e2e -count=1 -v -timeout 20m ./test/e2e/ $args"
