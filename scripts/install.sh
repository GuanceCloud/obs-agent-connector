#!/usr/bin/env sh
set -eu

APP_NAME="obs-agent-connector"
VERSION="${VERSION:-latest}"
INSTALL_DIR="${INSTALL_DIR:-}"
CONFIG_DIR="${CONFIG_DIR:-$HOME/.obs-agent-connector}"
CONFIG_DIR_EXPLICIT=0
if [ -n "${OBS_AGENT_CONNECTOR_CONFIG:-}" ]; then
  CONFIG_DIR="$(dirname "$OBS_AGENT_CONNECTOR_CONFIG")"
fi
DOWNLOAD_BASE_URL="${DOWNLOAD_BASE_URL:-${OBS_AGENT_CONNECTOR_OSS_ENDPOINT:-}}"
PLUGIN_SOURCE="${PLUGIN_SOURCE:-}"
PLUGIN_BASE_URL="${PLUGIN_BASE_URL:-}"
ENDPOINT="${ENDPOINT:-}"
X_TOKEN="${X_TOKEN:-}"
GLOBAL_TAGS_LINES=""
BINARY_ONLY=0
SCRIPT_PATH=""
PATH_RC_FILE=""
PATH_EXPORT_LINE=""
PATH_RELOAD_CMD=""

case "${0:-}" in
  ""|"-"|sh|*/sh) ;;
  /*)
    if [ -f "$0" ]; then
      SCRIPT_PATH="$0"
    fi
    ;;
  *)
    if [ -f "./$0" ]; then
      SCRIPT_PATH="./$0"
    elif [ -f "$0" ]; then
      SCRIPT_PATH="$0"
    fi
    ;;
esac

usage() {
  cat <<EOF
Usage:
  install.sh [--version <tag|latest>] [--install-dir <path>] [--config-dir <path>] [--download-base-url <url>] [--endpoint <url>] [--x-token <token>] [--plugin-source <oss|github>] [--plugin-base-url <url>] [--tag <key=value>]... [--binary-only]
EOF
}

shell_rc_file() {
  shell_name="$(basename "${SHELL:-}")"
  case "$shell_name" in
    zsh) printf '%s\n' "$HOME/.zshrc" ;;
    bash) printf '%s\n' "$HOME/.bashrc" ;;
    *) printf '%s\n' "$HOME/.profile" ;;
  esac
}

shell_reload_command() {
  shell_name="$(basename "${SHELL:-}")"
  case "$shell_name" in
    zsh) printf '%s\n' "source ~/.zshrc" ;;
    bash) printf '%s\n' "source ~/.bashrc" ;;
    *) printf '%s\n' ". ~/.profile" ;;
  esac
}

json_get() {
  key="$1"
  path="$2"
  if [ ! -f "$path" ]; then
    return 0
  fi
  sed -n "s/.*\"$key\"[[:space:]]*:[[:space:]]*\"\\([^\"]*\\)\".*/\\1/p" "$path" | head -n 1
}

json_escape() {
  printf '%s' "$1" | sed 's/\\/\\\\/g; s/"/\\"/g'
}

append_global_tag() {
  value="$1"
  if [ -n "${GLOBAL_TAGS_LINES}" ]; then
    GLOBAL_TAGS_LINES="${GLOBAL_TAGS_LINES}
${value}"
  else
    GLOBAL_TAGS_LINES="${value}"
  fi
}

json_array_from_lines() {
  lines="$1"
  if [ -z "$lines" ]; then
    printf '[]'
    return
  fi
  first=1
  printf '['
  printf '%s\n' "$lines" | while IFS= read -r line; do
    [ -n "$line" ] || continue
    escaped="$(json_escape "$line")"
    if [ "$first" -eq 1 ]; then
      first=0
      printf '"%s"' "$escaped"
    else
      printf ',"%s"' "$escaped"
    fi
  done
  printf ']'
}

download_base_from_endpoint() {
  endpoint_value="$1"
  endpoint_host="$(printf '%s\n' "$endpoint_value" | sed -n 's#^[A-Za-z][A-Za-z0-9+.-]*://\([^/@]*@\)\?\([^/:]*\).*#\2#p')"
  endpoint_host="${endpoint_host%.}"
  root_domain="$(printf '%s\n' "$endpoint_host" | awk -F. 'NF >= 2 { print $(NF-1) "." $NF }')"
  if [ -n "$root_domain" ]; then
    printf 'https://static.%s/obs-agent-connector\n' "$root_domain"
  fi
}

plugin_base_from_download_base() {
  value="$1"
  value="${value%/}"
  case "$value" in
    https://github.com/*/releases/download/*|http://github.com/*/releases/download/*)
      printf '\n'
      ;;
    */*)
	  printf '%s/agent_plugins\n' "${value%/*}"
      ;;
    *)
      printf '%s\n' "$value"
      ;;
  esac
}

normalize_oss_plugin_base() {
  value="${1%/}"
  case "$value" in
    */agent_plugins) printf '%s\n' "$value" ;;
    *) printf '%s/agent_plugins\n' "$value" ;;
  esac
}

calculate_sha256() {
  checksum_target="$1"
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$checksum_target" | awk '{print tolower($1)}'
    return
  fi
  if command -v shasum >/dev/null 2>&1; then
    shasum -a 256 "$checksum_target" | awk '{print tolower($1)}'
    return
  fi
  if command -v openssl >/dev/null 2>&1; then
    openssl dgst -sha256 "$checksum_target" | awk '{print tolower($NF)}'
    return
  fi
  echo "A SHA-256 tool is required: sha256sum, shasum, or openssl" >&2
  return 1
}

cache_busted_url() {
  cache_url="$1"
  cache_key="$2"
  case "$cache_url" in
    http://*|https://*) printf '%s?v=%s\n' "$cache_url" "$cache_key" ;;
    *) printf '%s\n' "$cache_url" ;;
  esac
}

while [ "$#" -gt 0 ]; do
  case "$1" in
    --version) shift; VERSION="$1" ;;
    --version=*) VERSION="${1#*=}" ;;
    --install-dir) shift; INSTALL_DIR="$1" ;;
    --install-dir=*) INSTALL_DIR="${1#*=}" ;;
    --config-dir) shift; CONFIG_DIR="$1"; CONFIG_DIR_EXPLICIT=1 ;;
    --config-dir=*) CONFIG_DIR="${1#*=}"; CONFIG_DIR_EXPLICIT=1 ;;
    --download-base-url) shift; DOWNLOAD_BASE_URL="$1" ;;
    --download-base-url=*) DOWNLOAD_BASE_URL="${1#*=}" ;;
    --plugin-source) shift; PLUGIN_SOURCE="$1" ;;
    --plugin-source=*) PLUGIN_SOURCE="${1#*=}" ;;
    --plugin-base-url) shift; PLUGIN_BASE_URL="$1" ;;
    --plugin-base-url=*) PLUGIN_BASE_URL="${1#*=}" ;;
    --tag) shift; append_global_tag "$1" ;;
    --tag=*) append_global_tag "${1#*=}" ;;
    --endpoint) shift; ENDPOINT="$1" ;;
    --endpoint=*) ENDPOINT="${1#*=}" ;;
    --x-token) shift; X_TOKEN="$1" ;;
    --x-token=*) X_TOKEN="${1#*=}" ;;
    --binary-only) BINARY_ONLY=1 ;;
    -h|--help) usage; exit 0 ;;
    *) echo "Unknown argument: $1" >&2; exit 2 ;;
  esac
  shift
done

endpoint_was_provided="$ENDPOINT"

if [ -z "${INSTALL_DIR}" ]; then
  if [ -w /usr/local/bin ]; then
    INSTALL_DIR="/usr/local/bin"
  else
    INSTALL_DIR="$HOME/.local/bin"
  fi
fi

config_path="${CONFIG_DIR}/config.json"
if [ "$CONFIG_DIR_EXPLICIT" -eq 0 ] && [ -n "${OBS_AGENT_CONNECTOR_CONFIG:-}" ]; then
  config_path="$OBS_AGENT_CONNECTOR_CONFIG"
fi
receiver_config_path="$(dirname "$config_path")/receiver/config.json"
if [ -z "${DOWNLOAD_BASE_URL}" ]; then
  if [ -n "${endpoint_was_provided}" ]; then
    DOWNLOAD_BASE_URL="$(download_base_from_endpoint "${ENDPOINT}")"
  else
    DOWNLOAD_BASE_URL="$(download_base_from_endpoint "${ENDPOINT}")"
  fi
fi
if [ -z "${PLUGIN_SOURCE}" ]; then
  PLUGIN_SOURCE="oss"
fi
if [ -z "${PLUGIN_BASE_URL}" ]; then
  if [ "${PLUGIN_SOURCE}" = "oss" ]; then
    PLUGIN_BASE_URL="$(plugin_base_from_download_base "${DOWNLOAD_BASE_URL}")"
    if [ -z "${PLUGIN_BASE_URL}" ]; then
      PLUGIN_BASE_URL="$(plugin_base_from_download_base "$(download_base_from_endpoint "${ENDPOINT}")")"
    fi
    if [ -z "${PLUGIN_BASE_URL}" ]; then
      PLUGIN_BASE_URL="https://static.guance.com/agent_plugins"
    fi
  fi
fi

if [ -z "${DOWNLOAD_BASE_URL}" ]; then
  echo "download_base_url is required; pass --download-base-url <url> or set DOWNLOAD_BASE_URL / OBS_AGENT_CONNECTOR_OSS_ENDPOINT" >&2
  exit 2
fi
if [ "${BINARY_ONLY}" -eq 0 ] && [ -z "${ENDPOINT}" ]; then
  echo "endpoint is required; pass --endpoint <url>" >&2
  exit 2
fi
if [ "${BINARY_ONLY}" -eq 0 ] && [ -z "${X_TOKEN}" ]; then
  echo "x-token is required; pass --x-token <token>" >&2
  exit 2
fi
if [ "${PLUGIN_SOURCE}" = "github" ] && [ -z "${PLUGIN_BASE_URL}" ]; then
  echo "plugin_base_url is required when plugin_source=github; pass --plugin-base-url <url>" >&2
  exit 2
fi
if [ "${PLUGIN_SOURCE}" = "oss" ]; then
  PLUGIN_BASE_URL="$(normalize_oss_plugin_base "${PLUGIN_BASE_URL}")"
fi
if [ -n "${GLOBAL_TAGS_LINES}" ]; then
  old_ifs="${IFS}"
  IFS='
'
  for assignment in ${GLOBAL_TAGS_LINES}; do
    [ -n "$assignment" ] || continue
    case "$assignment" in
      *=*) ;;
      *)
        echo "tag must use KEY=VALUE format: $assignment" >&2
        IFS="${old_ifs}"
        exit 2
        ;;
    esac
  done
  IFS="${old_ifs}"
fi

DOWNLOAD_BASE_URL="${DOWNLOAD_BASE_URL%/}"
PLUGIN_BASE_URL="${PLUGIN_BASE_URL%/}"

latest_version() {
  latest_cache_key="$(date +%s)"
  curl -fsSL "$(cache_busted_url "${DOWNLOAD_BASE_URL}/latest.txt" "$latest_cache_key")" | tr -d '\r' | head -n 1
}

current_version="$VERSION"
if [ "$current_version" = "latest" ]; then
  current_version="$(latest_version)"
  if [ -z "$current_version" ]; then
    echo "Failed to resolve latest version from ${DOWNLOAD_BASE_URL}/latest.txt" >&2
    exit 1
  fi
fi

os_name="$(uname -s)"
arch_name="$(uname -m)"

case "$os_name" in
  Darwin) goos="darwin" ;;
  Linux) goos="linux" ;;
  *) echo "Unsupported OS: $os_name" >&2; exit 1 ;;
esac

case "$arch_name" in
  arm64|aarch64) goarch="arm64" ;;
  x86_64|amd64) goarch="amd64" ;;
  *) echo "Unsupported architecture: $arch_name" >&2; exit 1 ;;
esac

asset_name="${APP_NAME}-${goos}-${goarch}.tar.gz"
binary_name="${APP_NAME}-${goos}-${goarch}"
download_url="$(cache_busted_url "${DOWNLOAD_BASE_URL}/${asset_name}" "$current_version")"
checksums_url="$(cache_busted_url "${DOWNLOAD_BASE_URL}/SHA256SUMS" "$current_version")"

tmp_dir="$(mktemp -d)"
receiver_upgrade_pending=0
receiver_binary_changed=0
receiver_old_capable=0
receiver_resume_owned=0
staged_binary=""
cleanup_install() {
  install_exit_code="$?"
  trap - EXIT INT TERM
  set +e
  if [ "$receiver_upgrade_pending" -eq 1 ]; then
    receiver_rollback_safe=1
    if [ "$receiver_binary_changed" -eq 1 ] && [ "${receiver_new_capable:-0}" -eq 1 ]; then
      if ! "$INSTALL_DIR/$APP_NAME" receiver prepare-upgrade; then
        receiver_rollback_safe=0
        printf 'Could not stop the new receiver; the executable was not rolled back.\n' >&2
      fi
    fi
    if [ "$receiver_rollback_safe" -eq 1 ] && [ "$receiver_binary_changed" -eq 1 ] && [ -f "$tmp_dir/previous-binary" ]; then
      rollback_binary="$(mktemp "$INSTALL_DIR/.obs-agent-connector-rollback.XXXXXX")"
      if install -m 0755 "$tmp_dir/previous-binary" "$rollback_binary" && mv -f "$rollback_binary" "$INSTALL_DIR/$APP_NAME"; then
        printf 'Restored the previous connector binary after installation failed.\n' >&2
      else
        printf 'Failed to restore the previous connector binary.\n' >&2
      fi
      rm -f "$rollback_binary"
    fi
    if [ "$receiver_rollback_safe" -eq 1 ] && [ "$receiver_old_capable" -eq 1 ]; then
      if [ "$receiver_resume_owned" -eq 1 ]; then
        "$INSTALL_DIR/$APP_NAME" receiver reconcile || printf 'Failed to restore the previous receiver service.\n' >&2
      else
        "$INSTALL_DIR/$APP_NAME" receiver reconcile --config "$receiver_config_path" || printf 'Failed to restore the previous receiver service.\n' >&2
      fi
    fi
  fi
  if [ -n "$staged_binary" ]; then rm -f "$staged_binary"; fi
  rm -rf "$tmp_dir"
  exit "$install_exit_code"
}
trap cleanup_install EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

mkdir -p "$INSTALL_DIR" "$CONFIG_DIR"

curl -fsSL -o "$tmp_dir/$asset_name" "$download_url"
curl -fsSL -o "$tmp_dir/SHA256SUMS" "$checksums_url"

expected_checksum="$(awk -v name="$asset_name" '{ file=$2; sub(/^\*/, "", file); if (file == name) { print tolower($1); exit } }' "$tmp_dir/SHA256SUMS")"
if [ -z "$expected_checksum" ]; then
  echo "Checksum entry not found for ${asset_name}" >&2
  exit 1
fi
actual_checksum="$(calculate_sha256 "$tmp_dir/$asset_name")"
if [ "$actual_checksum" != "$expected_checksum" ]; then
  echo "Checksum verification failed for ${asset_name}" >&2
  exit 1
fi
printf 'Verified SHA-256 for %s\n' "$asset_name"

tar -xzf "$tmp_dir/$asset_name" -C "$tmp_dir"

if [ "${BINARY_ONLY}" -eq 0 ]; then
  probe_config_path="$tmp_dir/capability-probe-config.json"
  if ! "$tmp_dir/$binary_name" internal merge-config \
    --path "$probe_config_path" \
    --download-base-url "https://example.invalid/obs-agent-connector" \
    --plugin-source "oss" \
    --plugin-base-url "https://example.invalid" \
    --endpoint "https://example.invalid" \
    --x-token "capability-probe" >/dev/null 2>&1; then
    echo "Downloaded $APP_NAME $current_version is incompatible with this installer (missing internal merge-config support)." >&2
    echo "Use the installer from the same published release, or build the current source tree for development validation." >&2
    exit 1
  fi
  rm -f "$probe_config_path"
fi

receiver_new_capable=0
if "$tmp_dir/$binary_name" receiver --help >/dev/null 2>&1; then receiver_new_capable=1; fi
receiver_in_place_restart=0
if [ "$receiver_new_capable" -eq 1 ]; then
  if receiver_capabilities="$("$tmp_dir/$binary_name" receiver capabilities 2>/dev/null)"; then
    # Older binaries may return success and ordinary help for an unknown
    # command. Only accept the documented JSON object, with JSON whitespace.
    if printf '%s' "$receiver_capabilities" | tr '\r\n' '  ' | LC_ALL=C grep -Eq '^[[:space:]]*\{[[:space:]]*"in_place_restart"[[:space:]]*:[[:space:]]*true[[:space:]]*\}[[:space:]]*$'; then
      receiver_in_place_restart=1
    fi
  fi
fi
if [ -f "$HOME/.obs-agent-connector/receiver/service-owner.json" ]; then
  receiver_resume_owned=1
  if [ "$receiver_new_capable" -eq 0 ]; then
    echo "The downloaded release cannot preserve the installed shared receiver service." >&2
    exit 1
  fi
fi
staged_binary="$(mktemp "$INSTALL_DIR/.obs-agent-connector-new.XXXXXX")"
install -m 0755 "$tmp_dir/$binary_name" "$staged_binary"
if [ -f "$INSTALL_DIR/$APP_NAME" ]; then
  cp -p "$INSTALL_DIR/$APP_NAME" "$tmp_dir/previous-binary"
  if "$INSTALL_DIR/$APP_NAME" receiver --help >/dev/null 2>&1; then
    receiver_old_capable=1
    receiver_upgrade_pending=1
    if [ "$receiver_in_place_restart" -eq 0 ]; then
      "$INSTALL_DIR/$APP_NAME" receiver prepare-upgrade
    fi
  elif [ "$receiver_resume_owned" -eq 1 ]; then
    echo "The installed binary cannot safely stop the registered receiver service." >&2
    exit 1
  fi
fi
mv -f "$staged_binary" "$INSTALL_DIR/$APP_NAME"
staged_binary=""
receiver_binary_changed=1

if [ "${BINARY_ONLY}" -eq 0 ]; then
  "$INSTALL_DIR/$APP_NAME" internal merge-config \
    --path "$config_path" \
    --download-base-url "$DOWNLOAD_BASE_URL" \
    --plugin-source "$PLUGIN_SOURCE" \
    --plugin-base-url "$PLUGIN_BASE_URL" \
    --endpoint "$ENDPOINT" \
    --x-token "$X_TOKEN" \
    --global-tags "$GLOBAL_TAGS_LINES"
fi

# This also runs for --binary-only self-updates. An absent or disabled receiver
# config is a no-op, so Hook-only installations do not start a service.
if [ "$receiver_new_capable" -eq 1 ]; then
  receiver_upgrade_pending=1
  if [ "$receiver_resume_owned" -eq 1 ]; then
    "$INSTALL_DIR/$APP_NAME" receiver reconcile
  else
    "$INSTALL_DIR/$APP_NAME" receiver reconcile --config "$receiver_config_path"
  fi
fi
receiver_upgrade_pending=0

printf 'Installed %s %s to %s\n' "$APP_NAME" "$current_version" "$INSTALL_DIR/$APP_NAME"
if [ "${BINARY_ONLY}" -eq 0 ]; then
  printf 'Wrote config to %s\n' "$config_path"
fi

case ":$PATH:" in
  *":$INSTALL_DIR:"*) ;;
  *)
    PATH_RC_FILE="$(shell_rc_file)"
    PATH_EXPORT_LINE="export PATH=\"$INSTALL_DIR:\$PATH\""
    PATH_RELOAD_CMD="$(shell_reload_command)"
    if [ -n "$PATH_RC_FILE" ]; then
      if [ ! -f "$PATH_RC_FILE" ] || ! grep -Fqs "$PATH_EXPORT_LINE" "$PATH_RC_FILE"; then
        printf '\n%s\n' "$PATH_EXPORT_LINE" >> "$PATH_RC_FILE"
        printf 'Added %s to PATH in %s\n' "$INSTALL_DIR" "$PATH_RC_FILE"
      else
        printf 'PATH already configured in %s\n' "$PATH_RC_FILE"
      fi
      printf 'Run %s to use %s in the current shell\n' "$PATH_RELOAD_CMD" "$APP_NAME"
    else
      printf 'Add %s to PATH if needed.\n' "$INSTALL_DIR"
    fi
    ;;
esac

if [ -n "$SCRIPT_PATH" ] && [ -f "$SCRIPT_PATH" ]; then
  rm -f "$SCRIPT_PATH"
fi
