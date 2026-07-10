#!/bin/sh
# flybase installer for macOS and Linux.
#
#   curl -fsSL https://<control-plane-host>/install.sh | sh
#
# Downloads the flybase CLI matching your OS/arch from GitHub Releases, verifies
# its SHA-256 against the release checksums, and installs it to a bin directory
# on your PATH.
#
# Env overrides:
#   FLYBASE_VERSION   tag to install (default: latest release)
#   FLYBASE_INSTALL_DIR  install directory (default: /usr/local/bin, else ~/.local/bin)
#   FLYBASE_REPO      GitHub owner/repo (default: JayJamieson/flybase)
set -eu

REPO="${FLYBASE_REPO:-JayJamieson/flybase}"
BIN="flybase"

info() { printf '\033[1;34m==>\033[0m %s\n' "$*"; }
err()  { printf '\033[1;31merror:\033[0m %s\n' "$*" >&2; exit 1; }

command -v curl >/dev/null 2>&1 || err "curl is required"

# Detect OS.
os="$(uname -s)"
case "$os" in
  Linux)  os="linux" ;;
  Darwin) os="darwin" ;;
  *) err "unsupported OS: $os (grab a binary from https://github.com/$REPO/releases)" ;;
esac

# Detect arch.
arch="$(uname -m)"
case "$arch" in
  x86_64|amd64) arch="amd64" ;;
  arm64|aarch64) arch="arm64" ;;
  *) err "unsupported architecture: $arch" ;;
esac

asset="${BIN}-${os}-${arch}"

# Resolve version.
version="${FLYBASE_VERSION:-}"
if [ -z "$version" ]; then
  info "Resolving latest release of $REPO"
  version="$(curl -fsSL "https://api.github.com/repos/$REPO/releases/latest" \
    | grep -m1 '"tag_name"' | cut -d'"' -f4)"
  [ -n "$version" ] || err "could not determine the latest version; set FLYBASE_VERSION"
fi

base="https://github.com/$REPO/releases/download/$version"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

info "Downloading $asset ($version)"
curl -fsSL "$base/$asset" -o "$tmp/$BIN" \
  || err "download failed: $base/$asset"

# Verify checksum when the release publishes checksums.txt.
if curl -fsSL "$base/checksums.txt" -o "$tmp/checksums.txt" 2>/dev/null; then
  want="$(grep " $asset\$" "$tmp/checksums.txt" | awk '{print $1}')"
  if [ -n "$want" ]; then
    if command -v sha256sum >/dev/null 2>&1; then
      got="$(sha256sum "$tmp/$BIN" | awk '{print $1}')"
    else
      got="$(shasum -a 256 "$tmp/$BIN" | awk '{print $1}')"
    fi
    [ "$want" = "$got" ] || err "checksum mismatch for $asset (expected $want, got $got)"
    info "Checksum verified"
  fi
else
  info "No checksums.txt in release; skipping verification"
fi

chmod +x "$tmp/$BIN"

# Choose an install dir on PATH.
dir="${FLYBASE_INSTALL_DIR:-}"
if [ -z "$dir" ]; then
  if [ -w /usr/local/bin ] 2>/dev/null; then
    dir="/usr/local/bin"
  else
    dir="$HOME/.local/bin"
  fi
fi
mkdir -p "$dir"

if mv "$tmp/$BIN" "$dir/$BIN" 2>/dev/null; then
  :
elif command -v sudo >/dev/null 2>&1; then
  info "Writing to $dir with sudo"
  sudo mv "$tmp/$BIN" "$dir/$BIN"
else
  err "cannot write to $dir; set FLYBASE_INSTALL_DIR to a writable directory"
fi

info "Installed $BIN $version to $dir/$BIN"
case ":$PATH:" in
  *":$dir:"*) ;;
  *) printf '\033[1;33mnote:\033[0m %s is not on your PATH. Add it with:\n  export PATH="%s:$PATH"\n' "$dir" "$dir" ;;
esac
"$dir/$BIN" version 2>/dev/null || true
