#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."

if [ $# -ne 0 ]; then
  echo "Usage: scripts/check.sh" >&2
  exit 2
fi

if grep -q '^toolchain' go.mod; then
  echo "check: go.mod must not contain a toolchain directive" >&2
  exit 1
fi

if grep -q '^require' go.mod || [ -f go.sum ]; then
  echo "check: agy-proxy must remain zero-dependency (pure Go standard library)" >&2
  exit 1
fi

want_go="go$(sed -n 's/^go \([0-9][0-9.]*\)$/\1/p' go.mod)"
have_go="$(go env GOVERSION 2>/dev/null || true)"
if [ "$have_go" != "$want_go" ]; then
  echo "check: Go toolchain is ${have_go:-missing}, expected $want_go from go.mod" >&2
  exit 1
fi

# Generic check against hardcoded user home paths, private keys, or API token prefixes.
leak_regex='(/(home|Users)/[A-Za-z0-9._-]+/|C:\\Users\\[A-Za-z0-9._-]+\\|-----BEGIN [A-Z ]*PRIVATE KEY-----|gh[pousr]_[A-Za-z0-9]{20,}|AIza[0-9A-Za-z_-]{35})'
leaked=$(git grep -n -I -E "$leak_regex" -- . ':(exclude)scripts/check.sh' || true)
if [ -n "$leaked" ]; then
  printf 'check: hardcoded local path or credential pattern found in repository:\n%s\n' "$leaked" >&2
  exit 1
fi

# Optional untracked local pattern list (.git/info/leak-patterns) for maintainer-specific checks.
if [ -f .git/info/leak-patterns ]; then
  local_leaked=$(git grep -n -I -i -f .git/info/leak-patterns -- . || true)
  if [ -n "$local_leaked" ]; then
    printf 'check: local leak-patterns match found in repository:\n%s\n' "$local_leaked" >&2
    exit 1
  fi
fi

if command -v shellcheck >/dev/null 2>&1; then
  shellcheck -S warning scripts/check.sh
fi

gofmt_bin="$(go env GOROOT)/bin/gofmt"
[ -x "$gofmt_bin" ] || gofmt_bin=gofmt
unformatted=$("$gofmt_bin" -l .)
if [ -n "$unformatted" ]; then
  printf 'check: unformatted Go files:\n%s\n' "$unformatted" >&2
  exit 1
fi

go vet ./...
GOPROXY="file://$(go env GOMODCACHE)/cache/download,$(go env GOPROXY)" go run honnef.co/go/tools/cmd/staticcheck@v0.8.2 ./...

test_flags=(-race)
if [ -n "${CI:-}" ] || [ -n "${GITHUB_ACTIONS:-}" ]; then
  test_flags+=(-count=1)
fi
go test "${test_flags[@]}" ./...

tmpdir="$(mktemp -d)"
trap 'rm -rf "$tmpdir"' EXIT
for target in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64 windows/arm64; do
  goos="${target%/*}"
  goarch="${target#*/}"
  ext=""
  [ "$goos" = "windows" ] && ext=".exe"
  CGO_ENABLED=0 GOOS="$goos" GOARCH="$goarch" go build -trimpath -ldflags="-s -w" -o "$tmpdir/agy-proxy-${goos}-${goarch}${ext}" .
done

echo "check: all checks passed"
