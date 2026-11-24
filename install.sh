#!/bin/bash
# Installs Paddock: builds it from source on this Mac, then runs `paddock setup`.
#
#   /bin/bash -c "$(curl -fsSL https://raw.githubusercontent.com/tbgihu/paddock/main/install.sh)"
#
# Needs nothing a Mac doesn't come with: no git, no developer tools. Go is fetched for
# the build only (checksum-verified) and deleted afterwards. Run from a clone, it builds
# that clone instead; `paddock update` runs it from the source it has checked, and names
# that source's commit in PADDOCK_COMMIT. Options are passed on to setup (--windows,
# --no-windows, --org NAME).
set -euo pipefail
REPO=tbgihu/paddock

[[ $(uname -s) == Darwin && $(uname -m) == arm64 ]] || { echo "Paddock needs a Mac with Apple silicon." >&2; exit 1; }
[[ $EUID -ne 0 ]] || { echo "Run this as yourself, not with sudo: Paddock asks for your password when it needs it." >&2; exit 1; }

work=$(mktemp -d)
trap 'chmod -R u+w "$work" 2>/dev/null; rm -rf "$work"' EXIT
say() { printf '\033[2m%s\033[0m\n' "$*"; }
failed() { echo "Paddock couldn't be installed: the step above failed. Check this Mac's internet connection, then run the same line again." >&2; }
trap failed ERR

here=$(cd "$(dirname "${BASH_SOURCE[0]:-}")" 2>/dev/null && pwd || true)
if [[ -n $here && -f $here/go.mod && -f $here/setup.go ]]; then
  src=$here
  commit=${PADDOCK_COMMIT:-$(git -C "$src" rev-parse HEAD 2>/dev/null || true)}
  rev=${commit:0:7}
  rev=${rev:-local}
else
  say "Downloading Paddock…"
  sha=$(curl -fsSL "https://api.github.com/repos/$REPO/commits/main" | plutil -extract sha raw -o - -)
  curl -fsSL "https://codeload.github.com/$REPO/tar.gz/$sha" | tar -xzf - -C "$work"
  src=$(find "$work" -maxdepth 1 -type d -name '*paddock*' | head -1)
  commit=$sha rev=${sha:0:7}
fi

say "Fetching Go, to build it (used once, not installed)…"
curl -fsSL 'https://go.dev/dl/?mode=json' -o "$work/go.json"
file="" sum=""
for i in $(seq 0 200); do
  f=$(plutil -extract "0.files.$i.filename" raw -o - "$work/go.json" 2>/dev/null) || break
  if [[ $f == *darwin-arm64.tar.gz ]]; then
    file=$f sum=$(plutil -extract "0.files.$i.sha256" raw -o - "$work/go.json")
    break
  fi
done
[[ -n $file ]] || { echo "Couldn't find Go for this Mac on go.dev." >&2; exit 1; }
curl -fsSL "https://go.dev/dl/$file" -o "$work/$file"
echo "$sum  $work/$file" | shasum -a 256 -c - >/dev/null || { echo "Go's download didn't match its checksum." >&2; exit 1; }
tar -xzf "$work/$file" -C "$work"

say "Building Paddock…"
export GOTOOLCHAIN=local GOPATH="$work/gopath" GOCACHE="$work/gocache" GOFLAGS=-mod=readonly CGO_ENABLED=0
"$work/go/bin/go" build -C "$src" -trimpath -ldflags "-s -w -X main.version=$(date -u +%Y.%m.%d)-$rev -X main.sourceCommit=$commit" -o "$work/paddock" .

echo
trap - ERR # setup says in its own words what failed
"$work/paddock" setup "$@"
