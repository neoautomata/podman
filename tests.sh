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

  printf '==> Running notify webhook bridge Python unit tests\n'
  (cd "$REPO_DIR" && python3 -m unittest stacks/notify/templates/bridge_test.py)
  pass "notify_bridge_unit_tests"

  printf '==> Testing install.sh bootstrap compilation and idempotency\n'
  local bin_path="$TEST_ROOT/bin/podctl"
  local cfg_path="$TEST_ROOT/etc/podctl/config.toml"
  local comp_path="$TEST_ROOT/etc/bash_completion.d/podctl"
  PODCTL_STATE_DIR="$TEST_ROOT/state" \
    PODCTL_VARS_PATH="$TEST_ROOT/vars.toml" \
    bash "$REPO_DIR/install.sh" --bin "$bin_path" --config "$cfg_path" --completion "$comp_path" --skip-tests >/dev/null

  if [[ ! -x "$bin_path" ]]; then
    fail "install.sh did not create executable podctl binary at $bin_path"
  fi
  local ver_out=""
  ver_out="$("$bin_path" version)"
  if [[ ! "$ver_out" =~ ^podctl\ [0-9]{4}\.[0-9]{2}\.[0-9]{2}_[0-9]{4}(-[0-9a-f]{4,12})?$ ]]; then
    fail "install.sh did not embed expected version format in podctl: $ver_out"
  fi
  if [[ ! -f "$cfg_path" ]]; then
    fail "install.sh did not create host config at $cfg_path"
  fi
  if [[ ! -f "$comp_path" ]]; then
    fail "install.sh did not create bash completion script at $comp_path"
  fi
  assert_contains "$(cat "$cfg_path")" "repo_path = \"$REPO_DIR\"" "config repo_path"

  # Second run must preserve existing config.toml.
  local rerun_out=""
  rerun_out="$(bash "$REPO_DIR/install.sh" --bin "$bin_path" --config "$cfg_path" --completion "$comp_path" --skip-tests 2>&1)"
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

  cat >"$mock_bin/runuser" <<EOF
#!/bin/bash
set -euo pipefail
u=""
if [[ "\${1:-}" == "-u" ]]; then
  u="\$2"
fi
printf 'runuser[%s] %s\n' "\$u" "\$*" >> "\$MOCK_STATE_DIR/calls.log"
while [[ \$# -gt 0 ]]; do
  if [[ "\$1" == "--" ]]; then
    shift
    break
  fi
  shift
done
if [[ "\${1:-}" == "env" ]]; then
  shift
  while [[ \$# -gt 0 ]]; do
    case "\$1" in
      -i)
        shift
        ;;
      --)
        shift
        break
        ;;
      *)
        break
        ;;
    esac
  done
  while [[ \$# -gt 0 && "\$1" == *=* ]]; do
    if [[ "\$1" == PATH=* ]]; then
      export "PATH=$mock_bin:\${1#PATH=}"
    else
      export "\$1"
    fi
    shift
  done
fi
MOCK_ACTIVE_USER="\$u" exec "\$@"
EOF

  cat >"$mock_bin/systemctl" <<'EOF'
#!/bin/bash
set -euo pipefail
user="${MOCK_ACTIVE_USER:-root}"
printf 'systemctl[%s] %s\n' "$user" "$*" >> "$MOCK_STATE_DIR/calls.log"
is_user=0
quiet=0
args=()
for arg in "$@"; do
  case "$arg" in
    --user)
      is_user=1
      ;;
    --quiet|-q)
      quiet=1
      ;;
    *)
      args+=("$arg")
      ;;
  esac
done

action="${args[0]:-}"
unit=""
if [[ "${#args[@]}" -gt 1 ]]; then
  unit="${args[${#args[@]}-1]}"
fi
active_dir="$MOCK_STATE_DIR/active-units/$user"
active_file="$active_dir/$unit"

case "$action" in
  cat)
    if [[ "$is_user" -eq 1 && "$unit" == *.service ]]; then
      base="${unit%.service}"
      unit_dir="$HOME/.config/containers/systemd"
      if [[ ! -f "$unit_dir/$base.container" && ! -f "$unit_dir/$base.service" && ! -f "$unit_dir/$base.pod" && ! -f "$unit_dir/$base.kube" ]]; then
        printf 'No files found for %s in %s\n' "$unit" "$unit_dir" >&2
        exit 1
      fi
    fi
    exit 0
    ;;
  start|restart|reload-or-restart)
    mkdir -p "$active_dir"
    : >"$active_file"
    exit 0
    ;;
  stop)
    rm -f "$active_file"
    exit 0
    ;;
  is-active)
    if [[ -f "$active_file" ]]; then
      if [[ "$quiet" -eq 0 ]]; then
        printf 'active\n'
      fi
      exit 0
    fi
    if [[ "$quiet" -eq 0 ]]; then
      printf 'inactive\n'
    fi
    exit 3
    ;;
  show)
    if [[ -f "$active_file" ]]; then
      printf 'active\nrunning\n'
    else
      printf 'inactive\ndead\n'
    fi
    exit 0
    ;;
  daemon-reload|enable|disable)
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
  image)
    if [[ "${2:-}" == "prune" ]]; then
      if [[ "${MOCK_ACTIVE_USER:-}" == "caddy" ]]; then
        printf 'sha256:111111111111\n'
      else
        printf 'sha256:222222222222\nsha256:333333333333\n'
      fi
    fi
    exit 0
    ;;
  images)
    printf '[{"Id":"sha256:aaaa1111bbbb2222","Names":["docker.io/example/%s:1.0"],"Size":1048576,"CreatedSince":"1 day ago"}]\n' "${MOCK_ACTIVE_USER:-root}"
    exit 0
    ;;
  system)
    if [[ "${2:-}" == "df" ]]; then
      printf '[{"Type":"Images","Total":2,"Active":1,"Size":"256.5MB","Reclaimable":"128.5MB (50%%)"},{"Type":"Containers","Total":1,"Active":1,"Size":"12.5kB","Reclaimable":"0B (0%%)"},{"Type":"Local Volumes","Total":1,"Active":1,"Size":"45.1MB","Reclaimable":"0B (0%%)"}]\n'
    elif [[ "${2:-}" == "info" ]]; then
      printf '{"version":{"Version":"5.3.0"},"store":{"graphDriverName":"overlay"},"host":{"cgroupVersion":"v2","security":{"rootless":true}}}\n'
    fi
    exit 0
    ;;
  volume)
    if [[ "${2:-}" == "ls" ]]; then
      printf '[{"Name":"%s-data","Driver":"local","Mountpoint":"/home/%s/vol"}]\n' "${MOCK_ACTIVE_USER:-root}" "${MOCK_ACTIVE_USER:-root}"
    fi
    exit 0
    ;;
  network)
    if [[ "${2:-}" == "ls" ]]; then
      printf '[{"id":"112233445566","name":"%s-net","driver":"bridge","internal":false,"subnets":[{"subnet":"10.89.0.0/24"}]}]\n' "${MOCK_ACTIVE_USER:-root}"
    fi
    exit 0
    ;;
  pod)
    if [[ "${2:-}" == "ps" ]]; then
      printf '[{"Id":"aabbccddeeff","Name":"%s-pod","Status":"Running","InfraId":"112233445566","Containers":[{}]}]\n' "${MOCK_ACTIVE_USER:-root}"
    fi
    exit 0
    ;;
  stats)
    printf '[{"id":"111122223333","name":"%s","cpu_percent":"0.5%%","mem_usage":"16MiB","mem_percent":"0.5%%","net_io":"1B / 2B","block_io":"0B / 0B","pids":"3"}]\n' "${MOCK_ACTIVE_USER:-root}"
    exit 0
    ;;
  secret)
    if [[ "${2:-}" == "ls" ]]; then
      printf '[{"Spec":{"Name":"vw_domain"}},{"Spec":{"Name":"orphan_secret"}}]\n'
    fi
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

  # 1. podctl --json diff with no installed stacks emits empty changes. Explicit names preview adds.
  local empty_diff_out=""
  local diff_err="$TEST_ROOT/diff.stderr"
  if ! empty_diff_out="$(PATH="$mock_bin:$PATH" MOCK_STATE_DIR="$mock_state" "$bin_path" --config "$host_cfg" --json diff 2>"$diff_err")"; then
    cat "$diff_err" >&2
    fail "bare podctl --json diff exited non-zero"
  fi
  python3 -c '
import json, sys
data = json.loads(sys.stdin.read())
changes = data.get("changes")
assert isinstance(changes, list) and len(changes) == 0, f"expected empty changes on fresh host: {data}"
' <<<"$empty_diff_out"

  local diff_out=""
  if ! diff_out="$(PATH="$mock_bin:$PATH" MOCK_STATE_DIR="$mock_state" "$bin_path" --config "$host_cfg" --json diff caddy vw 2>"$diff_err")"; then
    cat "$diff_err" >&2
    fail "podctl --json diff caddy vw exited non-zero"
  fi
  python3 -c '
import json, sys
data = json.loads(sys.stdin.read())
changes = data.get("changes")
assert isinstance(changes, list) and len(changes) > 0, f"expected non-empty changes: {data}"
actions = {c.get("action") for c in changes}
assert actions == {"add"}, f"expected only add actions, got {actions}"
stacks = {c.get("stack") for c in changes}
assert stacks == {"caddy", "vw"}, f"expected stacks caddy and vw, got {stacks}"
paths = [c.get("path", "") for c in changes]
for suffix in ("caddy.container", "Caddyfile", "vw-vw.container", "10-vw.caddy"):
    assert any(p.endswith(suffix) for p in paths), f"missing {suffix} in diff paths: {paths}"
' <<<"$diff_out"
  pass "e2e_diff"

  # 2. podctl apply requires explicit stack names on first instantiation
  PATH="$mock_bin:$PATH" MOCK_STATE_DIR="$mock_state" "$bin_path" --config "$host_cfg" apply caddy vw >/dev/null
  for expected_file in \
    "$mock_state/homes/caddy/.config/containers/systemd/caddy.container" \
    "$mock_state/homes/vw/.config/containers/systemd/vw-internal.network" \
    "$mock_state/homes/vw/.config/containers/systemd/vw-ts.container" \
    "$mock_state/homes/vw/.config/containers/systemd/vw-vw.container" \
    "$mock_state/homes/caddy/config/Caddyfile" \
    "$mock_state/homes/caddy/config/sites.d/10-vw.caddy" \
    "$state_dir/caddy.json" \
    "$state_dir/vw.json"; do
    if [[ ! -f "$expected_file" ]]; then
      fail "apply did not create expected file: $expected_file"
    fi
  done
  assert_contains "$(cat "$mock_state/homes/caddy/config/sites.d/10-vw.caddy")" "vault.example.test" "drop rendered host var"
  assert_contains "$(cat "$mock_state/calls.log")" "systemctl[caddy] --user start caddy.service" "fresh apply starts caddy.service"
  assert_contains "$(cat "$mock_state/calls.log")" "systemctl[vw] --user start vw-vw.service" "fresh apply starts vw-vw.service"
  assert_contains "$(cat "$mock_state/calls.log")" "podman[caddy] exec caddy caddy validate" "caddy validate called"
  assert_contains "$(cat "$mock_state/calls.log")" "podman[caddy] exec caddy caddy reload" "caddy reload called"
  pass "e2e_apply_cross_stack_drop_and_mixed_network"

  # 2b. Second podctl apply is idempotent (zero changes)
  local apply2_out=""
  local apply2_err="$TEST_ROOT/apply2.stderr"
  if ! apply2_out="$(PATH="$mock_bin:$PATH" MOCK_STATE_DIR="$mock_state" "$bin_path" --config "$host_cfg" --json apply 2>"$apply2_err")"; then
    cat "$apply2_err" >&2
    fail "second podctl --json apply exited non-zero"
  fi
  python3 -c '
import json, sys
data = json.loads(sys.stdin.read())
changes = data.get("changes")
assert isinstance(changes, list) and len(changes) > 0, f"expected managed entries in second apply report, got {data}"
mutated = [c for c in changes if c.get("action") != "unchanged"]
assert len(mutated) == 0, f"expected zero mutations on second apply, got {mutated}"
' <<<"$apply2_out"
  pass "e2e_apply_idempotent"

  # 2c. Updating an active stack unit triggers systemctl restart
  local pre_restart_lines=""
  pre_restart_lines="$(wc -l < "$mock_state/calls.log")"
  printf '# updated\n' >>"$mock_repo/stacks/vw/vw-vw.container"
  PATH="$mock_bin:$PATH" MOCK_STATE_DIR="$mock_state" "$bin_path" --config "$host_cfg" apply vw >/dev/null
  local post_restart_calls=""
  post_restart_calls="$(tail -n +"$((pre_restart_lines + 1))" "$mock_state/calls.log")"
  assert_contains "$post_restart_calls" "systemctl[vw] --user restart vw-vw.service" "rerun apply restarts active vw-vw.service"
  pass "e2e_apply_restarts_active_unit"

  # 3. podctl ps --json aggregates across both caddy and vw users
  local ps_out=""
  ps_out="$(PATH="$mock_bin:$PATH" MOCK_STATE_DIR="$mock_state" "$bin_path" --config "$host_cfg" --json ps)"
  python3 -c '
import json, sys
rows = json.loads(sys.stdin.read())
assert isinstance(rows, list) and len(rows) == 3, f"expected 3 container rows, got {rows}"
names = {r.get("name") for r in rows}
assert names == {"caddy", "vw-ts", "vw-vw"}, f"unexpected container names: {names}"
stacks = {r.get("stack") for r in rows}
assert stacks == {"caddy", "vw"}, f"unexpected stacks: {stacks}"
' <<<"$ps_out"
  pass "e2e_ps_cross_user"

  # 3b. podctl --json image prune -a -f executes across both caddy and vw users
  local prune_out=""
  prune_out="$(PATH="$mock_bin:$PATH" MOCK_STATE_DIR="$mock_state" "$bin_path" --config "$host_cfg" --json image prune -a -f)"
  python3 -c '
import json, sys
rows = json.loads(sys.stdin.read())
assert isinstance(rows, list) and len(rows) == 2, f"expected 2 prune rows, got {rows}"
by_stack = {r.get("stack"): r for r in rows}
assert len(by_stack["caddy"].get("removed", [])) == 1, f"unexpected caddy prune: {by_stack}"
assert len(by_stack["vw"].get("removed", [])) == 2, f"unexpected vw prune: {by_stack}"
' <<<"$prune_out"
  assert_contains "$(cat "$mock_state/calls.log")" "podman[caddy] image prune --all --force" "image prune ran for caddy"
  assert_contains "$(cat "$mock_state/calls.log")" "podman[vw] image prune --all --force" "image prune ran for vw"
  pass "e2e_image_prune_cross_user"

  # 3c. Cross-user operational commands (system df, images, volume ls, network ls, pod ps, stats, secret list --all)
  local ops_df=""
  ops_df="$(PATH="$mock_bin:$PATH" MOCK_STATE_DIR="$mock_state" "$bin_path" --config "$host_cfg" --json system df)"
  local ops_imgs=""
  ops_imgs="$(PATH="$mock_bin:$PATH" MOCK_STATE_DIR="$mock_state" "$bin_path" --config "$host_cfg" --json images)"
  local ops_vols=""
  ops_vols="$(PATH="$mock_bin:$PATH" MOCK_STATE_DIR="$mock_state" "$bin_path" --config "$host_cfg" --json volume ls)"
  local ops_nets=""
  ops_nets="$(PATH="$mock_bin:$PATH" MOCK_STATE_DIR="$mock_state" "$bin_path" --config "$host_cfg" --json network ls)"
  local ops_pods=""
  ops_pods="$(PATH="$mock_bin:$PATH" MOCK_STATE_DIR="$mock_state" "$bin_path" --config "$host_cfg" --json pod ps)"
  local ops_stats=""
  ops_stats="$(PATH="$mock_bin:$PATH" MOCK_STATE_DIR="$mock_state" "$bin_path" --config "$host_cfg" --json stats --no-stream)"
  local ops_secs=""
  ops_secs="$(PATH="$mock_bin:$PATH" MOCK_STATE_DIR="$mock_state" "$bin_path" --config "$host_cfg" --json secret list --all vw)"
  python3 -c '
import json, sys
df, imgs, vols, nets, pods, stats, secs = [json.loads(a) for a in sys.argv[1:]]
assert len(df) == 2 and len(imgs) == 2 and len(vols) == 2 and len(nets) == 2 and len(pods) == 2 and len(stats) == 2
assert any(s.get("name") == "orphan_secret" and s.get("declared") is False for s in secs), f"missing orphan secret: {secs}"
' "$ops_df" "$ops_imgs" "$ops_vols" "$ops_nets" "$ops_pods" "$ops_stats" "$ops_secs"
  pass "e2e_cross_user_podman_ops"

  # 4. podctl status collapses multi-unit stacks to one row per stack
  local status_out=""
  status_out="$(PATH="$mock_bin:$PATH" MOCK_STATE_DIR="$mock_state" "$bin_path" --config "$host_cfg" status)"
  assert_contains "$status_out" "STATE" "status header uses STATE"
  assert_contains "$status_out" "caddy" "status includes caddy"
  assert_contains "$status_out" "vw" "status includes vw"
  if [[ "$status_out" == *"vw-vw.service"* ]]; then
    fail "status should collapse multi-unit stack vw into one row without UNIT column:\n$status_out"
  fi
  pass "e2e_status"

  # 5. podctl --json sync emits valid JSON on stdout with no [INFO] lines
  local sync_out=""
  local sync_err="$TEST_ROOT/sync.stderr"
  if ! sync_out="$(PATH="$mock_bin:$PATH" MOCK_STATE_DIR="$mock_state" "$bin_path" --config "$host_cfg" --json sync 2>"$sync_err")"; then
    cat "$sync_err" >&2
    fail "podctl --json sync exited non-zero"
  fi
  if [[ "$sync_out" == *"[INFO]"* ]]; then
    fail "podctl --json sync leaked [INFO] to stdout:\n$sync_out"
  fi
  assert_contains "$(cat "$sync_err")" "[INFO] Synced" "sync logs progress to stderr"
  python3 -c '
import json, sys
data = json.loads(sys.stdin.read())
assert isinstance(data, dict) and isinstance(data.get("changes"), list), f"unexpected sync JSON: {data}"
' <<<"$sync_out"
  pass "e2e_sync_json"

  # 6. podctl remove vw prunes units, state, and cross-stack drop and reloads caddy
  local pre_remove_lines=""
  pre_remove_lines="$(wc -l < "$mock_state/calls.log")"
  PATH="$mock_bin:$PATH" MOCK_STATE_DIR="$mock_state" "$bin_path" --config "$host_cfg" remove vw >/dev/null
  for removed_file in \
    "$mock_state/homes/vw/.config/containers/systemd/vw-internal.network" \
    "$mock_state/homes/vw/.config/containers/systemd/vw-ts.container" \
    "$mock_state/homes/vw/.config/containers/systemd/vw-vw.container" \
    "$mock_state/homes/caddy/config/sites.d/10-vw.caddy" \
    "$state_dir/vw.json"; do
    if [[ -e "$removed_file" ]]; then
      fail "remove vw did not remove $removed_file"
    fi
  done
  local post_remove_calls=""
  post_remove_calls="$(tail -n +"$((pre_remove_lines + 1))" "$mock_state/calls.log")"
  assert_contains "$post_remove_calls" "systemctl[vw] --user stop vw-vw.service" "remove vw stops vw-vw.service"
  assert_contains "$post_remove_calls" "podman[caddy] exec caddy caddy reload" "caddy reload called after remove vw"
  local post_remove_status=""
  post_remove_status="$(PATH="$mock_bin:$PATH" MOCK_STATE_DIR="$mock_state" "$bin_path" --config "$host_cfg" status)"
  assert_contains "$post_remove_status" "not-applied" "status shows removed vw stack as not-applied"
  pass "e2e_remove_prunes_cross_stack_drop"

  # 7. Bash tab completion script syntax, shellcheck, and dynamic completion behavior
  bash -n "$comp_path"
  if command -v shellcheck >/dev/null 2>&1; then
    shellcheck -s bash "$comp_path"
  fi
  bash -euo pipefail -c '
    source "$1"
    bin="$2"
    cfg="$3"

    COMP_WORDS=("$bin" "ap")
    COMP_CWORD=1
    _podctl_completions
    [[ "${COMPREPLY[*]}" == "apply" ]]

    COMP_WORDS=("$bin" "--config" "$cfg" "status" "")
    COMP_CWORD=4
    _podctl_completions
    [[ "${COMPREPLY[*]}" == "caddy vw" ]]

    COMP_WORDS=("$bin" "--config" "$cfg" "logs" "vw" "")
    COMP_CWORD=5
    _podctl_completions
    [[ "${COMPREPLY[*]}" == "vw-ts vw-vw" ]]

    COMP_WORDS=("$bin" "--config" "$cfg" "apply" "--update-mode" "")
    COMP_CWORD=5
    _podctl_completions
    [[ "${COMPREPLY[*]}" == "delayed podman none" ]]

    COMP_WORDS=("$bin" "--config" "$cfg" "secret" "")
    COMP_CWORD=4
    _podctl_completions
    [[ "${COMPREPLY[*]}" == "list inspect set rm" ]]
  ' _ "$comp_path" "$bin_path" "$host_cfg"
  pass "e2e_bash_completion"

  if command -v caddy >/dev/null 2>&1; then
    printf '==> Validating gw Caddyfile and vw and pm drops with caddy validate\n'
    local caddy_dir="$TEST_ROOT/caddy_validate"
    local caddy_log="$TEST_ROOT/caddy_validate.log"
    mkdir -p "$caddy_dir/services" "$caddy_dir/http-services" "$caddy_dir/portal-links" "$caddy_dir/l4-services" "$caddy_dir/certs"
    openssl req -x509 -newkey rsa:2048 \
      -keyout "$caddy_dir/certs/ca.key" \
      -out "$caddy_dir/certs/private-ca.crt" \
      -days 1 -nodes -subj "/CN=podctl-test-ca" >/dev/null 2>&1
    python3 -c '
import sys
src, dst, domain = sys.argv[1], sys.argv[2], sys.argv[3]
with open(src, encoding="utf-8") as fh:
    text = fh.read()
text = text.replace("{{replace .HostVars.site_domain \".\" \"\\\\.\"}}", domain.replace(".", "\\."))
with open(dst, "w", encoding="utf-8") as fh:
    fh.write(text)
' "$REPO_DIR/stacks/gw/templates/Caddyfile.tmpl" "$caddy_dir/Caddyfile.rendered" "home.example.test"
    sed \
      -e "s|/etc/caddy/services/\\*.caddy|$caddy_dir/services/*.caddy|g" \
      -e "s|/etc/caddy/http-services/\\*.caddy|$caddy_dir/http-services/*.caddy|g" \
      -e "s|/etc/caddy/portal-links/\\*.caddy|$caddy_dir/portal-links/*.caddy|g" \
      -e "s|/etc/caddy/l4-services/\\*.caddy|$caddy_dir/l4-services/*.caddy|g" \
      -e "s|/data/certs/private-ca.crt|$caddy_dir/certs/private-ca.crt|g" \
      "$caddy_dir/Caddyfile.rendered" >"$caddy_dir/Caddyfile"

    local dummy_cf_token=""
    local dummy_jwt_key=""
    dummy_cf_token="$(printf '%040d' 0)"
    dummy_jwt_key="$(printf '%032d' 0)"

    # Validate empty drop directories first (fresh gw deploy with no provider stacks).
    if ! ADMIN_EMAIL="admin@example.test" \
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
      caddy validate --config "$caddy_dir/Caddyfile" --adapter caddyfile >"$caddy_log" 2>&1; then
      cat "$caddy_log" >&2
      fail "caddy validate failed on base gw Caddyfile"
    fi

    # Verify google_portal blocks Google accounts that do not receive authp/user.
    adapted_json="$caddy_dir/caddy-adapted.json"
    if ! ADMIN_EMAIL="admin@example.test" \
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
      caddy adapt --config "$caddy_dir/Caddyfile" --adapter caddyfile >"$adapted_json" 2>"$caddy_log"; then
      cat "$caddy_log" >&2
      fail "caddy adapt failed on base gw Caddyfile"
    fi
    python3 - "$adapted_json" <<'PY' || fail "google_portal missing default-deny block transform"
import json, sys
with open(sys.argv[1], encoding="utf-8") as fh:
    doc = json.load(fh)
portals = doc["apps"]["security"]["config"]["authentication_portals"]
gp = next(p for p in portals if p["name"] == "google_portal")
transforms = gp["user_transformer_configs"]
block_idx = [
    i for i, t in enumerate(transforms)
    if t.get("matchers") == ["no match role authp/user"] and t.get("actions") == ["block"]
]
if not block_idx:
    raise SystemExit("missing no-match-role authp/user block transform")
role_grant_indices = [
    i for i, t in enumerate(transforms)
    if "action add role authp/user" in t.get("actions", [])
]
if not role_grant_indices or block_idx[0] <= max(role_grant_indices):
    raise SystemExit("block transform must appear after all authp/user grant transforms")
PY

    # Validate with vw, pm, iot route, portal-link, and sample http-service drops installed.
    for tmpl_pair in \
      "$REPO_DIR/stacks/vw/drops/vw.caddy.tmpl:$caddy_dir/services/vw.caddy" \
      "$REPO_DIR/stacks/immich/drops/immich.caddy.tmpl:$caddy_dir/services/immich.caddy" \
      "$REPO_DIR/stacks/notify/drops/notify.caddy.tmpl:$caddy_dir/services/notify.caddy" \
      "$REPO_DIR/stacks/pm/drops/pm.caddy.tmpl:$caddy_dir/services/pm.caddy"; do
      python3 -c '
import sys
src, dst, domain = sys.argv[1], sys.argv[2], sys.argv[3]
with open(src, encoding="utf-8") as fh:
    text = fh.read()
text = text.replace("{{replace .HostVars.site_domain \".\" \"\\\\.\"}}", domain.replace(".", "\\."))
with open(dst, "w", encoding="utf-8") as fh:
    fh.write(text)
' "${tmpl_pair%%:*}" "${tmpl_pair#*:}" "home.example.test"
    done
    cp "$REPO_DIR/stacks/vw/drops/vw-links.caddy" "$caddy_dir/portal-links/vw.caddy"
    cp "$REPO_DIR/stacks/immich/drops/immich-links.caddy" "$caddy_dir/portal-links/immich.caddy"
    cp "$REPO_DIR/stacks/pm/drops/pm-links.caddy" "$caddy_dir/portal-links/pm.caddy"
    cp "$REPO_DIR/stacks/brd/drops/brd.caddy" "$caddy_dir/services/brd.caddy"
    cp "$REPO_DIR/stacks/brd/drops/brd-http.caddy" "$caddy_dir/http-services/brd.caddy"
    cp "$REPO_DIR/stacks/brd/drops/brd-links.caddy" "$caddy_dir/portal-links/brd.caddy"
    cp "$REPO_DIR/stacks/fj/drops/fj.caddy" "$caddy_dir/services/fj.caddy"
    cp "$REPO_DIR/stacks/fj/drops/fj-l4.caddy" "$caddy_dir/l4-services/fj.caddy"
    cp "$REPO_DIR/stacks/fj/drops/fj-links.caddy" "$caddy_dir/portal-links/fj.caddy"
    cp "$REPO_DIR/stacks/iot/drops/iot.caddy" "$caddy_dir/services/iot.caddy"
    cp "$REPO_DIR/stacks/iot/drops/iot-links.caddy" "$caddy_dir/portal-links/iot.caddy"
    cp "$REPO_DIR/stacks/mt/drops/mt.caddy" "$caddy_dir/services/mt.caddy"
    cp "$REPO_DIR/stacks/mt/drops/mt-links.caddy" "$caddy_dir/portal-links/mt.caddy"
    cp "$REPO_DIR/stacks/notify/drops/notify-links.caddy" "$caddy_dir/portal-links/notify.caddy"
    cp "$REPO_DIR/stacks/vmetrics/drops/vmetrics.caddy" "$caddy_dir/services/vmetrics.caddy"
    cp "$REPO_DIR/stacks/vmetrics/drops/vmetrics-http.caddy" "$caddy_dir/http-services/vmetrics.caddy"
    cp "$REPO_DIR/stacks/vmetrics/drops/vmetrics-links.caddy" "$caddy_dir/portal-links/vmetrics.caddy"
    printf 'import http_local_ts_proxy testapp testapp 8080\n' >"$caddy_dir/http-services/testapp.caddy"
    if ! ADMIN_EMAIL="admin@example.test" \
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
      caddy validate --config "$caddy_dir/Caddyfile" --adapter caddyfile >"$caddy_log" 2>&1; then
      cat "$caddy_log" >&2
      fail "caddy validate failed with vw and pm drops installed"
    fi
    pass "e2e_caddy_validate_gw_and_vw"
  else
    printf '[SKIP] e2e_caddy_validate_gw_and_vw (caddy binary not found)\n'
  fi

  if [[ "$(id -u)" -eq 0 ]]; then
    printf '==> Running privileged runuser root-only cwd test\n'
    (cd "$REPO_DIR" && go test -race -count=1 -run TestOSRunnerRunAsUserFromRootOnlyDir ./internal/execx)
    pass "e2e_runuser_from_root_only_cwd"
  elif command -v sudo >/dev/null 2>&1 && sudo -n true 2>/dev/null; then
    printf '==> Running privileged runuser root-only cwd test via sudo\n'
    (cd "$REPO_DIR" && sudo -n env "PATH=$PATH" go test -race -count=1 -run TestOSRunnerRunAsUserFromRootOnlyDir ./internal/execx)
    pass "e2e_runuser_from_root_only_cwd"
  else
    printf '[SKIP] e2e_runuser_from_root_only_cwd (root or passwordless sudo not available)\n'
  fi

  printf 'All integration and unit tests passed.\n'
}

main "$@"
