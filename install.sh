#!/usr/bin/env bash
set -euo pipefail

BIN_PATH="${PODCTL_BIN_PATH:-/usr/local/bin/podctl}"
CONFIG_PATH="${PODCTL_CONFIG_PATH:-/etc/podctl/config.toml}"
COMPLETION_PATH="${PODCTL_COMPLETION_PATH:-/etc/bash_completion.d/podctl}"
STATE_DIR="${PODCTL_STATE_DIR:-/var/lib/podctl/state}"
VARS_PATH="${PODCTL_VARS_PATH:-/etc/podctl/vars.toml}"
SKIP_TESTS=false
TMP_FILES=()

cleanup() {
  local tmp_file=""
  if (( ${#TMP_FILES[@]} > 0 )); then
    for tmp_file in "${TMP_FILES[@]}"; do
      if [[ -n "$tmp_file" && -e "$tmp_file" ]]; then
        # Ignore removal errors during exit cleanup because the directory may already be gone.
        rm -f -- "$tmp_file" 2>/dev/null || true
      fi
    done
  fi
}

on_signal() {
  local exit_code="$1"
  printf '\n[ERROR] A signal stopped the bootstrap installation.\n' >&2
  exit "$exit_code"
}

trap cleanup EXIT
trap 'on_signal 130' INT
trap 'on_signal 143' TERM
trap 'on_signal 129' HUP

usage() {
  cat <<'EOF'
Usage: install.sh [OPTIONS]

Build and install the podctl Go binary and write /etc/podctl/config.toml.
Run as root to install system-wide.

Options:
  --bin <path>         Target path for the podctl binary (default: /usr/local/bin/podctl).
  --config <path>      Target path for host config.toml (default: /etc/podctl/config.toml).
  --completion <path>  Target path for bash completion (default: /etc/bash_completion.d/podctl).
  --skip-tests         Skip go test -race before building podctl.
  -h, --help           Show this help message and exit.
EOF
}

log_info() {
  printf '[INFO] %s\n' "$1"
}

log_error() {
  printf '[ERROR] %s\n' "$1" >&2
}

require_command() {
  local cmd="$1"
  # Discard lookup output because only the exit status shows the command exists.
  if ! command -v "$cmd" >/dev/null 2>&1; then
    log_error "Install the required command: $cmd"
    exit 1
  fi
}

parse_args() {
  while [[ $# -gt 0 ]]; do
    case "$1" in
      --bin)
        if [[ $# -lt 2 || -z "$2" ]]; then
          log_error "Option --bin requires a path."
          exit 1
        fi
        BIN_PATH="$2"
        shift 2
        ;;
      --config)
        if [[ $# -lt 2 || -z "$2" ]]; then
          log_error "Option --config requires a path."
          exit 1
        fi
        CONFIG_PATH="$2"
        shift 2
        ;;
      --completion)
        if [[ $# -lt 2 || -z "$2" ]]; then
          log_error "Option --completion requires a path."
          exit 1
        fi
        COMPLETION_PATH="$2"
        shift 2
        ;;
      --skip-tests)
        SKIP_TESTS=true
        shift
        ;;
      -h|--help)
        usage
        exit 0
        ;;
      *)
        log_error "Unknown option: $1"
        usage >&2
        exit 1
        ;;
    esac
  done
}

check_prerequisites() {
  require_command date
  require_command go
  require_command install
  require_command mktemp
  require_command mv
  require_command cmp
  require_command dirname
  require_command basename
}

compute_build_version() {
  local repo_dir="$1"
  local ts=""
  local rev=""
  ts="$(date -u '+%Y.%m.%d_%H%M')"
  if [[ -d "$repo_dir/.jj" ]] && command -v jj >/dev/null 2>&1; then
    rev="$( (cd "$repo_dir" && jj log -r '@-' --no-graph -T 'commit_id ++ "\n"') 2>/dev/null | head -n 1 | tr -d '[:space:]' )" || rev=""
  elif [[ -e "$repo_dir/.git" ]] && command -v git >/dev/null 2>&1; then
    rev="$( (cd "$repo_dir" && git rev-parse HEAD) 2>/dev/null | tr -d '[:space:]' )" || rev=""
  fi
  if [[ "$rev" =~ ^[0-9a-fA-F]{4,64}$ ]]; then
    rev="${rev,,}"
    printf '%s-%s\n' "$ts" "${rev:0:12}"
  else
    printf '%s\n' "$ts"
  fi
}

validate_no_symlink_ancestors() {
  local target="$1"
  if [[ -z "$target" || "$target" != /* ]]; then
    log_error "Target path must be absolute: $target"
    exit 1
  fi
  while [[ "$target" != "/" && "$target" == */ ]]; do
    target="${target%/}"
  done
  local current=""
  local part=""
  local -a parts=()
  IFS='/' read -r -a parts <<<"${target#/}"
  if (( ${#parts[@]} > 0 )); then
    for part in "${parts[@]}"; do
      if [[ -z "$part" || "$part" == "." ]]; then
        continue
      fi
      if [[ "$part" == ".." ]]; then
        log_error "Target path must not contain parent traversal: $target"
        exit 1
      fi
      current="${current}/${part}"
      if [[ -L "$current" ]]; then
        log_error "Ancestor path must not be a symlink: $current"
        exit 1
      fi
      if [[ -e "$current" && ! -d "$current" ]]; then
        log_error "Ancestor path must be a directory: $current"
        exit 1
      fi
    done
  fi
}

validate_target_path() {
  local dst="$1"
  local label="$2"
  if [[ -z "$dst" || "$dst" != /* ]]; then
    log_error "Path for $label must be absolute: $dst"
    exit 1
  fi
  if [[ "$dst" == */ ]]; then
    log_error "Path for $label must not end with a slash: $dst"
    exit 1
  fi
  local part=""
  local -a parts=()
  IFS='/' read -r -a parts <<<"${dst#/}"
  if (( ${#parts[@]} > 0 )); then
    for part in "${parts[@]}"; do
      if [[ "$part" == ".." ]]; then
        log_error "Path for $label must not contain parent traversal: $dst"
        exit 1
      fi
    done
  fi
  local dst_base=""
  dst_base="$(basename -- "$dst")"
  if [[ "$dst_base" == "." || "$dst_base" == ".." ]]; then
    log_error "Path for $label must name a file: $dst"
    exit 1
  fi
  local dst_dir=""
  dst_dir="$(dirname -- "$dst")"
  validate_no_symlink_ancestors "$dst_dir"
  if [[ -L "$dst" || ( -e "$dst" && ! -f "$dst" ) ]]; then
    log_error "Path for $label must be a regular file: $dst"
    exit 1
  fi
}

escape_toml_string() {
  local val="$1"
  local label="$2"
  if [[ "$val" =~ [[:cntrl:]] ]]; then
    log_error "Path for $label must not contain control characters."
    exit 1
  fi
  val="${val//\\/\\\\}"
  val="${val//\"/\\\"}"
  printf '%s' "$val"
}

install_atomic() {
  local src="$1"
  local dst="$2"
  local perm="$3"
  local dst_dir=""
  local dst_base=""
  local tmp_file=""
  validate_target_path "$dst" "target"
  dst_dir="$(dirname -- "$dst")"
  dst_base="$(basename -- "$dst")"

  mkdir -p -- "$dst_dir"
  if [[ -f "$dst" ]] && cmp -s "$src" "$dst"; then
    chmod "$perm" -- "$dst"
    log_info "File is already current: $dst"
    return 0
  fi

  tmp_file="$(mktemp "$dst_dir/.${dst_base}.tmp.XXXXXX")"
  TMP_FILES+=("$tmp_file")
  install -m "$perm" "$src" "$tmp_file"
  mv -fT -- "$tmp_file" "$dst"
  log_info "Installed file: $dst"
}

main() {
  parse_args "$@"
  check_prerequisites
  validate_target_path "$BIN_PATH" "bin"
  validate_target_path "$CONFIG_PATH" "config"
  validate_target_path "$COMPLETION_PATH" "completion"

  local repo_dir=""
  repo_dir="$(CDPATH='' cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)"

  if [[ ! -f "$repo_dir/go.mod" ]]; then
    log_error "Cannot find go.mod in $repo_dir."
    exit 1
  fi

  if [[ "$SKIP_TESTS" == "false" ]]; then
    log_info "Running Go test suite with race detector."
    (cd "$repo_dir" && go test -race ./...)
  fi

  local build_version=""
  build_version="$(compute_build_version "$repo_dir")"
  local build_tmp=""
  build_tmp="$(mktemp "${TMPDIR:-/tmp}/podctl-build.XXXXXX")"
  TMP_FILES+=("$build_tmp")
  log_info "Building podctl (${build_version}) from $repo_dir."
  (cd "$repo_dir" && go build -o "$build_tmp" -ldflags "-X github.com/podctl/podctl/internal/cli.Version=${build_version}" ./cmd/podctl)

  install_atomic "$build_tmp" "$BIN_PATH" "0755"
  rm -f -- "$build_tmp"
  log_info "Installed podctl binary: $BIN_PATH"

  local comp_tmp=""
  comp_tmp="$(mktemp "${TMPDIR:-/tmp}/podctl-completion.XXXXXX")"
  TMP_FILES+=("$comp_tmp")
  "$BIN_PATH" completion bash >"$comp_tmp"
  install_atomic "$comp_tmp" "$COMPLETION_PATH" "0644"
  rm -f -- "$comp_tmp"

  local cfg_tmp=""
  cfg_tmp="$(mktemp "${TMPDIR:-/tmp}/podctl-config.XXXXXX")"
  TMP_FILES+=("$cfg_tmp")

  local esc_repo=""
  local esc_state=""
  local esc_vars=""
  local esc_bin=""
  esc_repo="$(escape_toml_string "$repo_dir" "repo_path")"
  esc_state="$(escape_toml_string "$STATE_DIR" "state_dir")"
  esc_vars="$(escape_toml_string "$VARS_PATH" "vars_path")"
  esc_bin="$(escape_toml_string "$BIN_PATH" "bin_path")"

  cat >"$cfg_tmp" <<EOF
repo_path = "$esc_repo"
state_dir = "$esc_state"
vars_path = "$esc_vars"
bin_path = "$esc_bin"
EOF

  validate_target_path "$CONFIG_PATH" "config"
  if [[ ! -f "$CONFIG_PATH" ]]; then
    install_atomic "$cfg_tmp" "$CONFIG_PATH" "0644"
  else
    log_info "Preserving existing host config: $CONFIG_PATH"
  fi
  rm -f -- "$cfg_tmp"

  log_info "The bootstrap installation is complete. Run 'sudo $BIN_PATH doctor' first. Next, run 'sudo $BIN_PATH apply'."
}

main "$@"
