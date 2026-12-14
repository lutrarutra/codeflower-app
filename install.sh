#!/bin/sh
# Installs the code flower app from its latest GitHub release:
#
#   curl -fsSL https://raw.githubusercontent.com/lutrarutra/codeflower-app/main/install.sh | sh
#
# CODEFLOWER_VERSION=v0.1.0 installs that release instead, and
# CODEFLOWER_INSTALL_DIR chooses the folder (default ~/.local/bin).
set -eu

repo=lutrarutra/codeflower-app
version=${CODEFLOWER_VERSION:-latest}
directory=${CODEFLOWER_INSTALL_DIR:-$HOME/.local/bin}

fail() {
  echo "codeflower install: $*" >&2
  exit 1
}

printf '%s\n' \
  "NOTICE: code flower runs autonomous AI agents that may make decisions, run commands," \
  "and continue working without constant supervision. Their use may consume substantial" \
  "model tokens and may incur charges under your provider's plan or API pricing." \
  "" \
  "Sandboxing is intended to limit access, not guarantee safety. Agents can access data" \
  "you mount; read-write mounts may be changed or deleted. Incorrect or overly broad" \
  "mounts may expose or damage data. Carefully review mounts, permissions, and network" \
  "settings before each run, and keep backups of important data." \
  "" \
  "Text an agent reads (files, web pages, papers) can contain instructions that take it" \
  "over (prompt injection). Such an agent can read what its sandbox holds: a sign-in made" \
  "in the agent's own window, a Claude subscription token, or a DeepSeek key. Claude Code's" \
  "and Codex's API keys from the config stay outside the sandbox. Prefer an API key with a" \
  "spending limit; for a Claude subscription, a token from \`claude setup-token\` over a sign-in." \
  "" \
  "You are responsible for your instructions, configuration, mount choices, supervision," \
  "and review of agent actions and results. Do not mount data you are not authorized to" \
  "share. Use of this software is at your own risk. To the extent permitted by law, the" \
  "software is provided as-is, without warranties, and its developers disclaim liability" \
  "for loss, costs, or damages arising from its use." \
  "" \
  "To continue installation, type y and press Enter. Any other response cancels." \
  > /dev/tty || fail "could not show the disclaimer in a terminal"
if ! IFS= read -r answer < /dev/tty; then
  fail "could not read confirmation from a terminal"
fi
[ "$answer" = y ] || fail "installation cancelled"

case $(uname -s) in
  Linux) os=linux ;;
  Darwin) os=darwin ;;
  *) fail "this script supports Linux and macOS; on Windows, run in PowerShell: irm https://raw.githubusercontent.com/$repo/main/install.ps1 | iex" ;;
esac
case $(uname -m) in
  x86_64 | amd64) arch=amd64 ;;
  arm64 | aarch64) arch=arm64 ;;
  *) fail "no build for $(uname -m)" ;;
esac
# A shell under Rosetta reports x86_64 on Apple silicon; the native build is faster.
if [ "$os" = darwin ] && [ "$arch" = amd64 ] && [ "$(sysctl -n hw.optional.arm64 2>/dev/null)" = 1 ]; then
  arch=arm64
fi

# landing() prints the URL a link redirects to.
if command -v curl >/dev/null 2>&1; then
  download() { curl -fsSL -o "$2" "$1"; }
  landing() { curl -fsSL -o /dev/null -w '%{url_effective}' "$1"; }
elif command -v wget >/dev/null 2>&1; then
  download() { wget -q -O "$2" "$1"; }
  landing() { wget -q -O /dev/null --server-response "$1" 2>&1 | sed -n 's/^ *[Ll]ocation: *//p' | tail -n 1 | tr -d '\r'; }
else
  fail "needs curl or wget"
fi

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT INT TERM

# The archives are named after their release, so "latest" is looked up first:
# github.com redirects it to the release's page, ending in its tag. (GitHub's
# API, which says it too, refuses more than 60 lookups an hour from one address,
# as from a cluster's login nodes.)
if [ "$version" = latest ]; then
  page=$(landing "https://github.com/$repo/releases/latest") || fail "could not look up the latest release"
  version=${page##*/}
  case $version in
    v[0-9]*) ;;
    *) fail "could not read the latest release's version from $page" ;;
  esac
fi
base="https://github.com/$repo/releases/download/$version"
archive="codeflower-$version-$os-$arch.tar.gz"

echo "Downloading ${archive}…"
if ! download "$base/$archive" "$work/$archive"; then
  # Releases up to v0.10.0 named their archives without the version.
  archive="codeflower-$os-$arch.tar.gz"
  download "$base/$archive" "$work/$archive" || fail "could not download $base/$archive"
fi
download "$base/SHA256SUMS" "$work/SHA256SUMS" || fail "could not download the checksums"

expected=$(awk -v name="$archive" '$2 == name { print $1 }' "$work/SHA256SUMS")
[ -n "$expected" ] || fail "$archive is not in SHA256SUMS"
if command -v sha256sum >/dev/null 2>&1; then
  actual=$(sha256sum "$work/$archive" | awk '{ print $1 }')
else
  actual=$(shasum -a 256 "$work/$archive" | awk '{ print $1 }')
fi
[ "$actual" = "$expected" ] || fail "checksum mismatch for $archive"

tar -xzf "$work/$archive" -C "$work" codeflower
mkdir -p "$directory"
# Replaced in one step, so a running codeflower keeps its file.
mv -f "$work/codeflower" "$directory/codeflower"
chmod 755 "$directory/codeflower"

echo "Installed $("$directory/codeflower" --version) in $directory"

# On a Linux desktop, the window (codeflower client) also gets an entry in the
# applications menu. Releases up to v0.11.0 have no icon in their archive.
if [ "$os" = linux ] && [ -n "${XDG_CURRENT_DESKTOP:-}${WAYLAND_DISPLAY:-}${DISPLAY:-}" ] &&
  tar -xzf "$work/$archive" -C "$work" codeflower.png 2>/dev/null; then
  data=${XDG_DATA_HOME:-$HOME/.local/share}
  mkdir -p "$data/applications" "$data/icons/hicolor/128x128/apps"
  mv -f "$work/codeflower.png" "$data/icons/hicolor/128x128/apps/codeflower.png"
  cat > "$data/applications/codeflower.desktop" <<DESKTOP
[Desktop Entry]
Type=Application
Name=code flower
Comment=Start code flower sandboxes and connect to them
Exec="$directory/codeflower" client --desktop
Icon=codeflower
Terminal=false
Categories=Development;
DESKTOP
  echo "Added code flower to the applications menu"
fi
case ":$PATH:" in
  *":$directory:"*) ;;
  *)
    echo
    echo "$directory is not on your PATH. Add it, then open a new terminal:"
    case $(basename "${SHELL:-}") in
      zsh) rc='~/.zshrc' ;;
      bash) rc='~/.bashrc' ;;
      *) rc='~/.profile' ;;
    esac
    echo "  echo 'export PATH=\"$directory:\$PATH\"' >> $rc"
    ;;
esac
echo
echo "Next: codeflower check"
