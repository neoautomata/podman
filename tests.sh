#!/usr/bin/env bash
set -euo pipefail

REPO_DIR="$(CDPATH='' cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)"
TEST_ROOT="$(mktemp -d)"

cleanup() {
  if [[ -n "$TEST_ROOT" && -d "$TEST_ROOT" ]]; then
    # Ignore removal errors during exit cleanup because the temp directory may already be gone.
    rm -rf -- "$TEST_ROOT" 2>/dev/null || true
  fi
}

on_signal() {
  local exit_code="$1"
  printf '\n[ERROR] A signal stopped the test run.\n' >&2
  exit "$exit_code"
}

trap cleanup EXIT
trap 'on_signal 130' INT
trap 'on_signal 143' TERM
trap 'on_signal 129' HUP

fail() {
  printf '[FAIL] %s\n' "$1" >&2
  exit 1
}

pass() {
  printf '[PASS] %s\n' "$1"
}

assert_contains() {
  local haystack="$1"
  local needle="$2"
  local context="$3"
  if [[ "$haystack" != *"$needle"* ]]; then
    fail "$context: expected '$needle' in output:\n$haystack"
  fi
}

main() {
  printf '==> Running Go unit tests with race detection\n'
  (cd "$REPO_DIR" && go test -race -cover ./...)
  pass "go_unit_tests_race"

  printf '==> Testing install.sh bootstrap compilation and idempotency\n'
  local bin_path="$TEST_ROOT/bin/podctl"
  local cfg_path="$TEST_ROOT/etc/podctl/config.toml"
  PODCTL_STATE_DIR="$TEST_ROOT/state" \
    PODCTL_VARS_PATH="$TEST_ROOT/vars.toml" \
    bash "$REPO_DIR/install.sh" --bin "$bin_path" --config "$cfg_path" --skip-tests >/dev/null

  if [[ ! -x "$bin_path" ]]; then
    fail "install.sh did not create executable podctl binary at $bin_path"
  fi
  if [[ ! -f "$cfg_path" ]]; then
    fail "install.sh did not create host config at $cfg_path"
  fi
  assert_contains "$(cat "$cfg_path")" "repo_path = \"$REPO_DIR\"" "config repo_path"

  # Second run must preserve existing config.toml.
  local rerun_out=""
  rerun_out="$(bash "$REPO_DIR/install.sh" --bin "$bin_path" --config "$cfg_path" --skip-tests 2>&1)"
  assert_contains "$rerun_out" "Preserving existing host config" "install.sh idempotent config"
  pass "bootstrap_install_sh"

  printf '==> Running end-to-end podctl binary integration tests\n'
  local e2e_dir="$TEST_ROOT/e2e"
  local mock_bin="$e2e_dir/mockbin"
  local mock_state="$e2e_dir/mockstate"
  local mock_repo="$e2e_dir/repo"
  local state_dir="$e2e_dir/podctl-state"
  local vars_path="$e2e_dir/vars.toml"
  local host_cfg="$e2e_dir/config.toml"
  local real_uid=""
  local real_gid=""
  real_uid="$(id -u)"
  real_gid="$(id -g)"

  mkdir -p "$mock_bin" "$mock_state/homes" "$mock_state/secrets" "$mock_repo/.git" "$mock_repo/stacks/caddy/templates" "$mock_repo/stacks/vw/drops" "$state_dir"

  # Build a two-stack test repo: central caddy + vw with cross-stack drop and mixed network.
  cat >"$mock_repo/stacks/caddy/caddy.container" <<'EOF'
[Container]
Image=docker.io/library/caddy:2
Pull=missing
EOF
  cat >"$mock_repo/stacks/caddy/templates/Caddyfile.tmpl" <<'EOF'
import /etc/caddy/sites.d/*.caddy
# user={{.User}}
EOF
  cat >"$mock_repo/stacks/caddy/stack.toml" <<'EOF'
name = "caddy"
primary_unit = "caddy.service"
units = ["caddy.container"]

[[templates]]
src = "templates/Caddyfile.tmpl"
dest = "config/Caddyfile"
mode = "0644"

[drop_slots.sites]
dir = "config/sites.d"
file_mode = "0644"
validate_cmd = ["podman", "exec", "caddy", "caddy", "validate"]
reload_cmd = ["podman", "exec", "caddy", "caddy", "reload"]

[update]
mode = "none"
EOF

  cat >"$mock_repo/stacks/vw/vw-internal.network" <<'EOF'
[Network]
Subnet=10.89.100.0/24
Internal=true
EOF
  cat >"$mock_repo/stacks/vw/vw-ts.container" <<'EOF'
[Container]
Image=ghcr.io/tailscale/tailscale:stable
Pull=missing
Network=podman
Network=vw-internal.network:ip=10.89.100.2
EOF
  cat >"$mock_repo/stacks/vw/vw-vw.container" <<'EOF'
[Container]
Image=docker.io/vaultwarden/server:latest
Pull=missing
Network=vw-internal.network
IP=10.89.100.10
EOF
  cat >"$mock_repo/stacks/vw/drops/10-vw.caddy.tmpl" <<'EOF'
{{.HostVars.public_host}} {
  reverse_proxy vw:80
}
EOF
  cat >"$mock_repo/stacks/vw/stack.toml" <<'EOF'
name = "vw"
start_units = ["vw-ts.service", "vw-vw.service"]
units = ["vw-internal.network", "vw-ts.container", "vw-vw.container"]

[[host_vars]]
name = "public_host"
prompt = "Public hostname"

[[drops]]
target_stack = "caddy"
slot = "sites"
filename = "10-vw.caddy"
src = "drops/10-vw.caddy.tmpl"

[update]
mode = "none"
EOF

  cat >"$vars_path" <<'EOF'
[stacks.vw]
public_host = "vault.example.test"
EOF
  chmod 0600 "$vars_path"

  cat >"$host_cfg" <<EOF
repo_path = "$mock_repo"
state_dir = "$state_dir"
vars_path = "$vars_path"
bin_path = "$bin_path"
EOF

  : >"$mock_state/passwd"
  : >"$mock_state/calls.log"

  cat >"$mock_bin/getent" <<'EOF'
#!/bin/bash
set -euo pipefail
if [[ "${1:-}" == "passwd" ]]; then
  u="${@: -1}"
  if [[ -n "$u" && "$u" != "--" ]] && grep -E "^${u}:" "$MOCK_STATE_DIR/passwd"; then
    exit 0
  fi
  exit 2
fi
exit 2
EOF

  cat >"$mock_bin/git" <<'EOF'
#!/bin/bash
set -euo pipefail
printf 'git %s\n' "$*" >> "$MOCK_STATE_DIR/calls.log"
case "${1:-}" in
  status)
    exit 0
    ;;
  rev-parse)
    printf '111111111111\n'
    exit 0
    ;;
  pull)
    exit 0
    ;;
esac
exit 0
EOF

  cat >"$mock_bin/useradd" <<EOF
#!/bin/bash
set -euo pipefail
printf 'useradd %s\n' "\$*" >> "\$MOCK_STATE_DIR/calls.log"
u="\${@: -1}"
mkdir -p "\$MOCK_STATE_DIR/homes/\$u"
printf '%s:x:${real_uid}:${real_gid}:podctl:%s/homes/%s:/usr/sbin/nologin\n' "\$u" "\$MOCK_STATE_DIR" "\$u" >> "\$MOCK_STATE_DIR/passwd"
EOF

  cat >"$mock_bin/passwd" <<'EOF'
#!/bin/bash
set -euo pipefail
printf 'passwd %s\n' "$*" >> "$MOCK_STATE_DIR/calls.log"
EOF

  cat >"$mock_bin/usermod" <<'EOF'
#!/bin/bash
set -euo pipefail
printf 'usermod %s\n' "$*" >> "$MOCK_STATE_DIR/calls.log"
EOF

  cat >"$mock_bin/loginctl" <<'EOF'
#!/bin/bash
set -euo pipefail
printf 'loginctl %s\n' "$*" >> "$MOCK_STATE_DIR/calls.log"
if [[ "${1:-}" == "show-user" ]]; then
  printf 'yes\n'
fi
EOF

  cat >"$mock_bin/runuser" <<'EOF'
#!/bin/bash
set -euo pipefail
u=""
if [[ "${1:-}" == "-u" ]]; then
  u="$2"
fi
printf 'runuser[%s] %s\n' "$u" "$*" >> "$MOCK_STATE_DIR/calls.log"
while [[ $# -gt 0 ]]; do
  if [[ "$1" == "--" ]]; then
    shift
    break
  fi
  shift
done
MOCK_ACTIVE_USER="$u" exec "$@"
EOF

  cat >"$mock_bin/systemctl" <<'EOF'
#!/bin/bash
set -euo pipefail
printf 'systemctl[%s] %s\n' "${MOCK_ACTIVE_USER:-root}" "$*" >> "$MOCK_STATE_DIR/calls.log"
args=("$@")
if [[ "${args[0]:-}" == "--user" ]]; then
  args=("${args[@]:1}")
fi
case "${args[0]:-}" in
  is-active)
    printf 'active\n'
    exit 0
    ;;
  show)
    printf 'active\nrunning\n'
    exit 0
    ;;
  cat|daemon-reload|start|stop|restart|enable|disable)
    exit 0
    ;;
  is-enabled)
    exit 1
    ;;
esac
exit 0
EOF

  cat >"$mock_bin/podman" <<'EOF'
#!/bin/bash
set -euo pipefail
printf 'podman[%s] %s\n' "${MOCK_ACTIVE_USER:-root}" "$*" >> "$MOCK_STATE_DIR/calls.log"
case "${1:-}" in
  --version)
    printf 'podman version 5.3.0\n'
    ;;
  ps)
    if [[ "${MOCK_ACTIVE_USER:-}" == "caddy" ]]; then
      printf '[{"Id":"111111111111","Names":["caddy"],"State":"running","Status":"Up 1h","Health":"healthy","Image":"docker.io/library/caddy:2"}]\n'
    else
      printf '[{"Id":"222222222222","Names":["vw-ts"],"State":"running","Status":"Up 1h","Health":"healthy","Image":"ghcr.io/tailscale/tailscale:stable"},{"Id":"333333333333","Names":["vw-vw"],"State":"running","Status":"Up 1h","Health":"healthy","Image":"docker.io/vaultwarden/server:latest"}]\n'
    fi
    ;;
  exec)
    exit 0
    ;;
esac
EOF

  chmod 0755 "$mock_bin"/*

  # 0. podctl --help exits 0
  local help_out=""
  help_out="$("$bin_path" --help)"
  assert_contains "$help_out" "Usage: podctl" "podctl --help prints usage"
  pass "e2e_help_exit_zero"

  # 1. podctl diff
  local diff_out=""
  diff_out="$(PATH="$mock_bin:$PATH" MOCK_STATE_DIR="$mock_state" "$bin_path" --config "$host_cfg" diff 2>&1)"
  assert_contains "$diff_out" "add" "diff shows planned adds"
  pass "e2e_diff"

  # 2. podctl apply (provisions caddy + vw, drops 10-vw.caddy into caddy, validates & reloads caddy)
  PATH="$mock_bin:$PATH" MOCK_STATE_DIR="$mock_state" "$bin_path" --config "$host_cfg" apply >/dev/null
  if [[ ! -f "$mock_state/homes/caddy/config/Caddyfile" ]]; then
    fail "Caddyfile template was not rendered"
  fi
  if [[ ! -f "$mock_state/homes/caddy/config/sites.d/10-vw.caddy" ]]; then
    fail "cross-stack drop 10-vw.caddy was not installed into caddy"
  fi
  assert_contains "$(cat "$mock_state/homes/caddy/config/sites.d/10-vw.caddy")" "vault.example.test" "drop rendered host var"
  assert_contains "$(cat "$mock_state/calls.log")" "podman[caddy] exec caddy caddy validate" "caddy validate called"
  assert_contains "$(cat "$mock_state/calls.log")" "podman[caddy] exec caddy caddy reload" "caddy reload called"
  pass "e2e_apply_cross_stack_drop_and_mixed_network"

  # 3. podctl ps --json aggregates across both caddy and vw users
  local ps_out=""
  ps_out="$(PATH="$mock_bin:$PATH" MOCK_STATE_DIR="$mock_state" "$bin_path" --config "$host_cfg" --json ps)"
  assert_contains "$ps_out" '"name": "caddy"' "ps includes caddy"
  assert_contains "$ps_out" '"name": "vw-ts"' "ps includes vw-ts"
  assert_contains "$ps_out" '"name": "vw-vw"' "ps includes vw-vw"
  pass "e2e_ps_cross_user"

  # 4. podctl status
  local status_out=""
  status_out="$(PATH="$mock_bin:$PATH" MOCK_STATE_DIR="$mock_state" "$bin_path" --config "$host_cfg" status)"
  assert_contains "$status_out" "caddy.service" "status includes caddy"
  assert_contains "$status_out" "vw-vw.service" "status includes vw-vw"
  pass "e2e_status"

  # 5. podctl --json sync emits valid JSON on stdout with no [INFO] lines
  local sync_out=""
  sync_out="$(PATH="$mock_bin:$PATH" MOCK_STATE_DIR="$mock_state" "$bin_path" --config "$host_cfg" --json sync 2>/dev/null)"
  if [[ "$sync_out" == *"[INFO]"* ]]; then
    fail "podctl --json sync leaked [INFO] to stdout:\n$sync_out"
  fi
  assert_contains "$sync_out" '"changes"' "sync --json emits changes JSON"
  pass "e2e_sync_json"

  # 6. podctl remove vw prunes cross-stack drop and reloads caddy
  local pre_remove_lines=""
  pre_remove_lines="$(wc -l < "$mock_state/calls.log")"
  PATH="$mock_bin:$PATH" MOCK_STATE_DIR="$mock_state" "$bin_path" --config "$host_cfg" remove vw >/dev/null
  if [[ -e "$mock_state/homes/caddy/config/sites.d/10-vw.caddy" ]]; then
    fail "remove vw did not prune 10-vw.caddy from caddy"
  fi
  local post_remove_calls=""
  post_remove_calls="$(tail -n +"$((pre_remove_lines + 1))" "$mock_state/calls.log")"
  assert_contains "$post_remove_calls" "podman[caddy] exec caddy caddy reload" "caddy reload called after remove vw"
  pass "e2e_remove_prunes_cross_stack_drop"

  if command -v caddy >/dev/null 2>&1; then
    printf '==> Validating gw Caddyfile and vw drops with caddy validate\n'
    local caddy_dir="$TEST_ROOT/caddy_validate"
    mkdir -p "$caddy_dir/services" "$caddy_dir/portal-links" "$caddy_dir/certs"
    openssl req -x509 -newkey rsa:2048 \
      -keyout "$caddy_dir/certs/ca.key" \
      -out "$caddy_dir/certs/private-ca.crt" \
      -days 1 -nodes -subj "/CN=podctl-test-ca" >/dev/null 2>&1
    sed \
      -e "s|/etc/caddy/services/\\*.caddy|$caddy_dir/services/*.caddy|g" \
      -e "s|/etc/caddy/portal-links/\\*.caddy|$caddy_dir/portal-links/*.caddy|g" \
      -e "s|/data/certs/private-ca.crt|$caddy_dir/certs/private-ca.crt|g" \
      "$REPO_DIR/stacks/gw/templates/Caddyfile" >"$caddy_dir/Caddyfile"

    local dummy_cf_token=""
    local dummy_jwt_key=""
    dummy_cf_token="$(printf '%040d' 0)"
    dummy_jwt_key="$(printf '%032d' 0)"

    # Validate empty drop directories first (fresh gw deploy with no provider stacks).
    ADMIN_EMAIL="admin@example.test" \
      BASE_DOMAIN="example.test" \
      SITE_DOMAIN="home.example.test" \
      TAILNET_DOMAIN="tail0000.ts.net" \
      PARENT_EMAILS_REGEX='^parent@example\.test$' \
      KID_EMAILS_REGEX='^kid@example\.test$' \
      TRUSTED_PROXIES="100.64.0.0/10 192.168.1.0/24" \
      LOCAL_IP_CIDRS="192.168.1.0/24 10.0.0.0/8" \
      REMOTE_IP_CIDRS="100.64.0.0/10" \
      CLOUDFLARE_API_TOKEN="$dummy_cf_token" \
      GOOGLE_CLIENT_ID="google-test-id" \
      GOOGLE_CLIENT_SECRET="google-test-secret" \
      JWT_SHARED_KEY="$dummy_jwt_key" \
      caddy validate --config "$caddy_dir/Caddyfile" --adapter caddyfile >/dev/null 2>&1

    # Validate with vw route and portal-link drops installed.
    cp "$REPO_DIR/stacks/vw/drops/vw.caddy" "$caddy_dir/services/vw.caddy"
    cp "$REPO_DIR/stacks/vw/drops/vw-links.caddy" "$caddy_dir/portal-links/vw.caddy"
    ADMIN_EMAIL="admin@example.test" \
      BASE_DOMAIN="example.test" \
      SITE_DOMAIN="home.example.test" \
      TAILNET_DOMAIN="tail0000.ts.net" \
      PARENT_EMAILS_REGEX='^parent@example\.test$' \
      KID_EMAILS_REGEX='^kid@example\.test$' \
      TRUSTED_PROXIES="100.64.0.0/10 192.168.1.0/24" \
      LOCAL_IP_CIDRS="192.168.1.0/24 10.0.0.0/8" \
      REMOTE_IP_CIDRS="100.64.0.0/10" \
      CLOUDFLARE_API_TOKEN="$dummy_cf_token" \
      GOOGLE_CLIENT_ID="google-test-id" \
      GOOGLE_CLIENT_SECRET="google-test-secret" \
      JWT_SHARED_KEY="$dummy_jwt_key" \
      caddy validate --config "$caddy_dir/Caddyfile" --adapter caddyfile >/dev/null 2>&1
    pass "e2e_caddy_validate_gw_and_vw"
  fi

  printf 'All integration and unit tests passed.\n'
}

main "$@"
