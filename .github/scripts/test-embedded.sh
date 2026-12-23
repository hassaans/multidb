#!/usr/bin/env bash
# go test -race ./... on the embedded Postgres. Postgres refuses to run as root, which is
# what the self-hosted runner is, so there the compiled tests run as "nobody" instead.
set -euo pipefail
unset MULTIDB_TEST_DSN

if [ "$(id -u)" -ne 0 ]; then
  exec go test -race -count=1 ./...
fi

# One directory for the binaries and TMPDIR: the shared /tmp may hold a root-owned cache.
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
chmod 755 "$work"
mkdir "$work/tmp" "$work/bin"
chown nobody "$work/tmp"

packages=$(go list -f '{{if or .TestGoFiles .XTestGoFiles}}{{.ImportPath}} {{.Dir}}{{end}}' ./...)
status=0
while read -r pkg dir; do
  bin="$work/bin/$(echo "$pkg" | tr / _).test"
  go test -race -c -o "$bin" "$pkg"
  echo "=== $pkg"
  (cd "$dir" && runuser -u nobody -- env HOME="$work/tmp" TMPDIR="$work/tmp" "$bin" -test.count=1 -test.timeout=10m) || status=1
done <<<"$packages"
exit "$status"
