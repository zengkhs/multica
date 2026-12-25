#!/usr/bin/env bash
# Multica CLI installer for the self-hosted downloads mirror.
#
#   curl -fsSL http://192.168.28.177:30890/downloads/install.sh | bash
#
# Reads `manifest.json` next to this script and installs the CLI build that
# matches the current OS/architecture. Override the mirror with
# `MULTICA_DOWNLOAD_BASE_URL`, the install directory with `MULTICA_BIN_DIR`.
set -euo pipefail

BASE_URL="${MULTICA_DOWNLOAD_BASE_URL:-http://192.168.28.177:30890/downloads}"
BASE_URL="${BASE_URL%/}"

info() { printf '==> %s\n' "$*"; }
ok()   { printf '✓ %s\n' "$*"; }
fail() { printf '✗ %s\n' "$*" >&2; exit 1; }

command_exists() { command -v "$1" >/dev/null 2>&1; }

detect_platform() {
  local os arch
  case "$(uname -s)" in
    Linux)  os="linux" ;;
    Darwin) os="darwin" ;;
    *) fail "Unsupported OS: $(uname -s)" ;;
  esac
  case "$(uname -m)" in
    x86_64|amd64)   arch="amd64" ;;
    arm64|aarch64)  arch="arm64" ;;
    *) fail "Unsupported architecture: $(uname -m)" ;;
  esac
  printf '%s-%s' "$os" "$arch"
}

# Prints four lines: version, artifact url, sha256, entry binary name.
parse_manifest() {
  local manifest_file="$1" platform="$2"
  if command_exists python3; then
    python3 - "$manifest_file" "$platform" <<'PY'
import json, sys
with open(sys.argv[1], "r", encoding="utf-8") as fh:
    manifest = json.load(fh)
cli = manifest.get("cli") or {}
latest = cli.get("latest") or ""
artifact = ((cli.get("artifacts") or {}).get(latest) or {}).get(sys.argv[2]) or {}
print(latest)
print(artifact.get("url", ""))
print(artifact.get("sha256", ""))
print(artifact.get("entry", ""))
PY
    return
  fi
  if command_exists node; then
    MANIFEST_FILE="$manifest_file" PLATFORM="$platform" node -e '
      const fs = require("fs");
      const manifest = JSON.parse(fs.readFileSync(process.env.MANIFEST_FILE, "utf8"));
      const cli = manifest.cli || {};
      const latest = cli.latest || "";
      const artifact = ((cli.artifacts || {})[latest] || {})[process.env.PLATFORM] || {};
      console.log([latest, artifact.url || "", artifact.sha256 || "", artifact.entry || ""].join("\n"));
    '
    return
  fi
  # Last-resort awk parser for the pretty-printed manifest.
  awk -v platform="$platform" '
    /"cli"[[:space:]]*:[[:space:]]*\{/ { in_cli = 1 }
    in_cli && !latest && /"latest"[[:space:]]*:/ {
      line = $0; sub(/.*"latest"[[:space:]]*:[[:space:]]*"/, "", line); sub(/".*/, "", line); latest = line
    }
    in_cli && !in_art && index($0, "\"" platform "\"") && $0 ~ /:[[:space:]]*\{/ { in_art = 1; depth = 0 }
    in_art {
      if ($0 ~ /"url"[[:space:]]*:/)    { v = $0; sub(/.*:[[:space:]]*"/, "", v); sub(/".*/, "", v); url = v }
      if ($0 ~ /"sha256"[[:space:]]*:/) { v = $0; sub(/.*:[[:space:]]*"/, "", v); sub(/".*/, "", v); sha = v }
      if ($0 ~ /"entry"[[:space:]]*:/)  { v = $0; sub(/.*:[[:space:]]*"/, "", v); sub(/".*/, "", v); entry = v }
      depth += gsub(/\{/, "{"); depth -= gsub(/\}/, "}")
      if (depth <= 0 && $0 ~ /\}/) { in_art = 0; exit }
    }
    END { print latest; print url; print sha; print entry }
  ' "$manifest_file"
}

sha256_of() {
  local file="$1"
  if command_exists sha256sum; then
    sha256sum "$file" | awk '{print $1}'
  elif command_exists shasum; then
    shasum -a 256 "$file" | awk '{print $1}'
  else
    printf ''
  fi
}

add_to_path() {
  local dir="$1"
  local line="export PATH=\"$dir:\$PATH\""
  for rc in "$HOME/.bashrc" "$HOME/.zshrc" "$HOME/.profile"; do
    if [ -f "$rc" ] && ! grep -qF "$dir" "$rc"; then
      printf '\n# Added by Multica installer\n%s\n' "$line" >> "$rc"
    fi
  done
}

main() {
  command_exists curl || fail "curl is required."
  command_exists tar || fail "tar is required."

  local platform tmp_dir
  platform="$(detect_platform)"
  tmp_dir="$(mktemp -d)"
  trap 'rm -rf "$tmp_dir"' EXIT

  local manifest_url="${BASE_URL}/manifest.json"
  info "Reading ${manifest_url} ..."
  curl -fsSL "$manifest_url" -o "$tmp_dir/manifest.json" || fail "Could not download ${manifest_url}."

  local version="" artifact_url="" expected_sha="" entry=""
  {
    IFS= read -r version || true
    IFS= read -r artifact_url || true
    IFS= read -r expected_sha || true
    IFS= read -r entry || true
  } < <(parse_manifest "$tmp_dir/manifest.json" "$platform")

  if [ -z "$artifact_url" ]; then
    fail "No Multica CLI build published for ${platform} yet. Check ${BASE_URL}/manifest.json for available builds."
  fi

  if [[ "$artifact_url" =~ ^https?:// ]]; then
    :
  else
    artifact_url="${BASE_URL}/${artifact_url#/}"
  fi

  local archive="$tmp_dir/$(basename "${artifact_url%%\?*}")"
  info "Downloading ${artifact_url} ..."
  curl -fsSL "$artifact_url" -o "$archive" || fail "Failed to download CLI binary."

  if [ -n "$expected_sha" ]; then
    local actual_sha
    actual_sha="$(sha256_of "$archive")"
    if [ -n "$actual_sha" ] && [ "$actual_sha" != "$expected_sha" ]; then
      fail "Checksum mismatch: expected ${expected_sha}, got ${actual_sha}"
    fi
  fi

  local extracted="$tmp_dir/extracted"
  mkdir -p "$extracted"
  case "$archive" in
    *.zip)
      if command_exists unzip; then
        unzip -q "$archive" -d "$extracted"
      elif command_exists python3; then
        python3 -m zipfile -e "$archive" "$extracted"
      else
        fail "unzip is required to extract ${archive}."
      fi
      ;;
    *.tar.gz|*.tgz)
      tar -xzf "$archive" -C "$extracted"
      ;;
    *)
      fail "Unsupported archive format: ${archive}"
      ;;
  esac

  local bin_name="${entry:-multica}"
  local bin_src="$extracted/$bin_name"
  if [ ! -f "$bin_src" ]; then
    bin_src="$(find "$extracted" -type f -name "$bin_name" | head -n 1 || true)"
  fi
  [ -n "$bin_src" ] && [ -f "$bin_src" ] || fail "${bin_name} not found in downloaded archive."

  local bin_dir="${MULTICA_BIN_DIR:-/usr/local/bin}"
  if [ -w "$bin_dir" ]; then
    install -m 755 "$bin_src" "$bin_dir/$bin_name"
  elif command_exists sudo; then
    sudo install -m 755 "$bin_src" "$bin_dir/$bin_name"
  else
    bin_dir="$HOME/.local/bin"
    mkdir -p "$bin_dir"
    install -m 755 "$bin_src" "$bin_dir/$bin_name"
    if ! printf '%s' ":$PATH:" | grep -qF ":$bin_dir:"; then
      export PATH="$bin_dir:$PATH"
      add_to_path "$bin_dir"
    fi
  fi

  ok "Multica CLI ${version} installed to ${bin_dir}/${bin_name}"
  if command_exists "$bin_name"; then
    "$bin_name" version 2>/dev/null | head -n 1 || true
  fi
}

main "$@"
