#!/bin/bash
# Installs Paddock: builds it from source on this Mac, then runs `paddock setup`.
#
#   /bin/bash -c "$(curl -fsSL https://raw.githubusercontent.com/tbgihu/paddock/main/install.sh)"
#
# That line trusts what GitHub serves at the time. The README says how to check the source's
# signature first (Verify the download), and then run this from the clone.
#
# Needs nothing a Mac doesn't come with: no git, no developer tools. Go is fetched for
# the build only (one version, by its SHA-256) and deleted afterwards. Run on its own, it downloads
# the newest release and runs that one's install.sh. Run from a clone, it builds that clone;
# `paddock update` runs it from the source it has checked, and names that source's commit in
# PADDOCK_COMMIT. Options are passed on to setup (--windows, --no-windows, --org NAME).
set -euo pipefail
REPO=tbgihu/paddock
# The Go that builds Paddock, named here so that a new one arrives only with a signed Paddock. Its hash is go.dev's.
GO_VERSION=go1.27.5
GO_SHA256=fc3e42ad253316ca380b8c79650e5949a2070035240bcba14020400eef19d2b0

[[ $(uname -s) == Darwin && $(uname -m) == arm64 ]] || { echo "Paddock needs a Mac with Apple silicon." >&2; exit 1; }
[[ $EUID -ne 0 ]] || { echo "Run this as yourself, not with sudo: Paddock asks for your password when it needs it." >&2; exit 1; }

work=$(mktemp -d)
trap 'chmod -R u+w "$work" 2>/dev/null; rm -rf "$work"' EXIT
say() { printf '\033[2m%s\033[0m\n' "$*"; }
failed() { echo "Paddock couldn't be installed: the step above failed. Check this Mac's internet connection, then run the same command again." >&2; }
trap failed ERR

here=$(cd "$(dirname "${BASH_SOURCE[0]:-}")" 2>/dev/null && pwd || true)
if [[ -n $here && -f $here/go.mod && -f $here/setup.go ]]; then
  src=$here
  commit=${PADDOCK_COMMIT:-$(git -C "$src" rev-parse HEAD 2>/dev/null || true)}
else
  say "Downloading Paddock…"
  tag=$(curl -fsSL "https://api.github.com/repos/$REPO/releases/latest" | plutil -extract tag_name raw -o - -)
  sha=$(curl -fsSL "https://api.github.com/repos/$REPO/commits/tags/$tag" | plutil -extract sha raw -o - -)
  mkdir "$work/paddock"
  curl -fsSL "https://codeload.github.com/$REPO/tar.gz/$sha" | tar -xzf - -C "$work/paddock" --strip-components 1
  [[ v$(<"$work/paddock/VERSION") == "$tag" ]] || { echo "GitHub's release $tag holds another version of Paddock. Nothing was installed." >&2; exit 1; }
  trap - ERR # it says what failed
  PADDOCK_COMMIT=$sha /bin/bash "$work/paddock/install.sh" "$@"
  exit
fi

say "Fetching Go, to build it (used once, not installed)…"
file=$GO_VERSION.darwin-arm64.tar.gz
curl -fsSL "https://go.dev/dl/$file" -o "$work/$file"
echo "$GO_SHA256  $work/$file" | shasum -a 256 -c - >/dev/null || { echo "Go's download isn't the one Paddock names." >&2; exit 1; }
tar -xzf "$work/$file" -C "$work"

say "Building Paddock $(<"$src/VERSION")…"
export GOTOOLCHAIN=local GOPATH="$work/gopath" GOCACHE="$work/gocache" GOFLAGS=-mod=readonly CGO_ENABLED=0
"$work/go/bin/go" build -C "$src" -trimpath -ldflags "-s -w -X main.sourceCommit=$commit" -o "$work/paddock" .

echo
trap - ERR # setup says in its own words what failed
"$work/paddock" setup "$@"
