#!/usr/bin/env bash
# Phase 8 Full Validation Matrix Runner (AGENT.md Section 12.4 & 12.6)
#
# Executes all 13 deployment validation scenarios against the live local
# infrastructure and verifies zero-downtime probe results (0 non-2xx, 0 conn errors).
#
# Usage:
#   ./scripts/verify_phase8.sh [--vault-password-file PATH]
#
# Secrets are never passed via command-line arguments: if no vault password file
# is provided or sudo requires a password, the script prompts securely via TTY
# and stores temporary passfiles with mode 0600 (shredded/removed on exit).

set -euo pipefail

PROJECT_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$PROJECT_ROOT"

VAULT_PASS_FILE=""
while [[ $# -gt 0 ]]; do
  case "$1" in
    --vault-password-file)
      VAULT_PASS_FILE="$2"
      shift 2
      ;;
    -h|--help)
      sed -n '2,14p' "$0"
      exit 0
      ;;
    *)
      echo "Unknown argument: $1" >&2
      exit 2
      ;;
  esac
done

TMP_DIR="$(mktemp -d /tmp/chirp-phase8.XXXXXX)"
chmod 700 "$TMP_DIR"
TMP_BECOME_PASS=""
TMP_VAULT_PASS=""
BROKEN_NGINX_CONF="/etc/nginx/conf.d/zzz_phase8_broken.conf"

run_sudo() {
  if [[ -n "$TMP_BECOME_PASS" && -f "$TMP_BECOME_PASS" ]]; then
    sudo -S -p "" "$@" < "$TMP_BECOME_PASS"
  else
    sudo "$@"
  fi
}

cleanup() {
  set +e
  if [[ -f "$BROKEN_NGINX_CONF" ]]; then
    run_sudo rm -f "$BROKEN_NGINX_CONF" >/dev/null 2>&1 || true
    run_sudo nginx -t >/dev/null 2>&1 && run_sudo systemctl reload nginx >/dev/null 2>&1 || true
  fi
  if ! systemctl is-active --quiet chirp-mission-control.service 2>/dev/null; then
    run_sudo systemctl start chirp-mission-control.service >/dev/null 2>&1 || true
  fi
  rm -rf "$TMP_DIR"
}
trap cleanup EXIT

# ---------------------------------------------------------------------------
# Credential setup (no secrets in argv)
# ---------------------------------------------------------------------------
ANSIBLE_EXTRA_ARGS=()

if [[ -n "$VAULT_PASS_FILE" ]]; then
  if [[ ! -r "$VAULT_PASS_FILE" ]]; then
    echo "ERROR: Vault password file not readable: $VAULT_PASS_FILE" >&2
    exit 1
  fi
  ANSIBLE_EXTRA_ARGS+=(--vault-password-file "$VAULT_PASS_FILE")
else
  # Test if .vault_pass works first
  if [[ -r "$PROJECT_ROOT/.vault_pass" ]] && ansible-vault view "$PROJECT_ROOT/group_vars/vault.yml" --vault-password-file "$PROJECT_ROOT/.vault_pass" >/dev/null 2>&1; then
    ANSIBLE_EXTRA_ARGS+=(--vault-password-file "$PROJECT_ROOT/.vault_pass")
  else
    read -r -s -p "Ansible Vault password: " _vp
    echo ""
    TMP_VAULT_PASS="$TMP_DIR/vault_pass"
    (umask 077; printf '%s\n' "$_vp" > "$TMP_VAULT_PASS")
    unset _vp
    if ! ansible-vault view "$PROJECT_ROOT/group_vars/vault.yml" --vault-password-file "$TMP_VAULT_PASS" >/dev/null 2>&1; then
      echo "ERROR: Provided Ansible Vault password could not decrypt group_vars/vault.yml" >&2
      exit 1
    fi
    ANSIBLE_EXTRA_ARGS+=(--vault-password-file "$TMP_VAULT_PASS")
  fi
fi

if ! sudo -n true 2>/dev/null; then
  read -r -s -p "sudo (become) password: " _bp
  echo ""
  TMP_BECOME_PASS="$TMP_DIR/become_pass"
  (umask 077; printf '%s\n' "$_bp" > "$TMP_BECOME_PASS")
  if ! sudo -S -v < "$TMP_BECOME_PASS" 2>/dev/null; then
    echo "ERROR: sudo authentication failed" >&2
    exit 1
  fi
  unset _bp
  ANSIBLE_EXTRA_ARGS+=(--become-password-file "$TMP_BECOME_PASS")
fi

# ---------------------------------------------------------------------------
# Helpers & result tracking
# ---------------------------------------------------------------------------
declare -a RESULTS=()
declare -a PROBE_RUNS=()
FAILURES=0

record_pass() {
  local id="$1" name="$2" detail="$3"
  echo -e "\n[PASS] Scenario ${id}: ${name} — ${detail}"
  RESULTS+=("PASS | #${id} | ${name} | ${detail}")
}

record_fail() {
  local id="$1" name="$2" detail="$3"
  echo -e "\n[FAIL] Scenario ${id}: ${name} — ${detail}" >&2
  RESULTS+=("FAIL | #${id} | ${name} | ${detail}")
  FAILURES=$((FAILURES + 1))
}

run_ansible() {
  ansible-playbook "${ANSIBLE_EXTRA_ARGS[@]}" "$@"
}

read_state_field() {
  local field="$1"
  sudo python3 -c "import json,sys; d=json.load(open('/var/lib/chirp-deploy/state.json')); print(eval(sys.argv[1], {'d': d}))" "$field"
}

latest_run_dir() {
  ls -1dt /var/lib/chirp-deploy/runs/dep-* 2>/dev/null | head -n 1
}

check_probe_for_run() {
  local run_dir="$1"
  local probe_json="${run_dir}/k6_probe.json"
  if [[ -f "$probe_json" ]]; then
    PROBE_RUNS+=("$probe_json")
  fi
}

mc_latest_field() {
  local expr="$1"
  curl -fsS http://127.0.0.1:9090/api/state | python3 -c "import json,sys; d=json.load(sys.stdin); print(eval(sys.argv[1], {'d': d}))" "$expr"
}

db_counts() {
  docker compose exec -T postgres psql -tAc "SELECT (SELECT COUNT(*) FROM users) || ':' || (SELECT COUNT(*) FROM tweets);" -U chirp -d chirp
}

echo "====================================================================="
echo " Chirp Automated Canary Deployment — Phase 8 Validation Matrix (13)"
echo "====================================================================="

# ---------------------------------------------------------------------------
# Scenario 1: Bootstrap fresh environment
# ---------------------------------------------------------------------------
echo -e "\n>>> Scenario 1: Bootstrap fresh environment"
sudo rm -f /var/lib/chirp-deploy/state.json
if run_ansible playbooks/00_bootstrap.yml >"$TMP_DIR/s01.log" 2>&1; then
  s_slot="$(read_state_field "d['stable_slot']")"
  s_mode="$(read_state_field "d['stable_app_mode']")"
  w_a="$(read_state_field "d['weights']['chirp-a']")"
  w_b="$(read_state_field "d['weights']['chirp-b']")"
  hdr_slot="$(curl -fsSI http://127.0.0.1:8080/health | awk -F': ' 'tolower($1)=="x-deploy-slot"{gsub(/\r/,"",$2); print $2}')"
  hdr_ver="$(curl -fsSI http://127.0.0.1:8080/health | awk -F': ' 'tolower($1)=="x-app-version"{gsub(/\r/,"",$2); print $2}')"
  mc_ok="$(curl -fsS http://127.0.0.1:9090/health | grep -c '"ok"' || true)"
  if [[ "$s_slot" == "chirp-a" && "$s_mode" == "v1" && "$w_a" == "100" && "$w_b" == "0" && "$hdr_slot" == "chirp-a" && "$hdr_ver" == "v1" && "$mc_ok" -ge 1 ]]; then
    record_pass 1 "Bootstrap fresh environment" "stable=${s_slot}/${s_mode} weights=${w_a}/${w_b}, all services healthy"
  else
    record_fail 1 "Bootstrap fresh environment" "unexpected state slot=${s_slot}/${hdr_slot} mode=${s_mode}/${hdr_ver} weights=${w_a}/${w_b}"
  fi
else
  record_fail 1 "Bootstrap fresh environment" "00_bootstrap.yml failed (see $TMP_DIR/s01.log)"
  tail -n 30 "$TMP_DIR/s01.log"
fi

# ---------------------------------------------------------------------------
# Scenario 13: Re-run bootstrap (idempotency & no duplicates)
# ---------------------------------------------------------------------------
echo -e "\n>>> Scenario 13: Re-run bootstrap"
counts_before="$(db_counts)"
if run_ansible playbooks/00_bootstrap.yml >"$TMP_DIR/s13.log" 2>&1; then
  counts_after="$(db_counts)"
  if [[ "$counts_before" == "$counts_after" ]] && curl -fsS http://127.0.0.1:8080/health >/dev/null && curl -fsS http://127.0.0.1:9090/health >/dev/null; then
    record_pass 13 "Re-run bootstrap" "idempotent; users:tweets unchanged (${counts_after}), services healthy"
  else
    record_fail 13 "Re-run bootstrap" "counts changed (${counts_before} -> ${counts_after}) or health check failed"
  fi
else
  record_fail 13 "Re-run bootstrap" "second 00_bootstrap.yml failed (see $TMP_DIR/s13.log)"
fi

# ---------------------------------------------------------------------------
# Scenario 4: A/A calibration (same v1 build in both slots -> PASS)
# ---------------------------------------------------------------------------
echo -e "\n>>> Scenario 4: A/A calibration (v1 vs v1)"
if run_ansible playbooks/site.yml -e app_mode=v1 -e build=v1 -e promotion_step=100 >"$TMP_DIR/s04.log" 2>&1; then
  run_dir="$(latest_run_dir)"
  check_probe_for_run "$run_dir"
  cp -f "${run_dir}/k6_canary.json" "${run_dir}/k6_aa.json" 2>/dev/null || true
  phase="$(mc_latest_field "d['phase']")"
  sla_res="$(mc_latest_field "d['sla_result']")"
  s_slot="$(read_state_field "d['stable_slot']")"
  if [[ "$phase" == "PROMOTED" && "$sla_res" == "PASS" && "$s_slot" == "chirp-b" ]]; then
    record_pass 4 "A/A: same v1 build in both slots" "sla=${sla_res}, phase=${phase}, flipped to ${s_slot} (run=${run_dir##*/})"
  else
    record_fail 4 "A/A: same v1 build in both slots" "phase=${phase} sla=${sla_res} stable=${s_slot}"
  fi
else
  record_fail 4 "A/A: same v1 build in both slots" "site.yml failed (see $TMP_DIR/s04.log)"
  tail -n 30 "$TMP_DIR/s04.log"
fi

# ---------------------------------------------------------------------------
# Scenario 2: Deploy v2_buggy -> Timeline SLA failure and automatic rollback
# ---------------------------------------------------------------------------
echo -e "\n>>> Scenario 2: Deploy v2_buggy (regression & rollback)"
stable_before="$(read_state_field "d['stable_slot']")"
if run_ansible playbooks/site.yml -e app_mode=v2_buggy -e build=v2_buggy >"$TMP_DIR/s02.log" 2>&1; then
  run_dir="$(latest_run_dir)"
  check_probe_for_run "$run_dir"
  phase="$(mc_latest_field "d['phase']")"
  sla_res="$(mc_latest_field "d['sla_result']")"
  reason="$(mc_latest_field "d['reason']")"
  stable_after="$(read_state_field "d['stable_slot']")"
  if [[ "$phase" == "ROLLED_BACK" && "$sla_res" == "FAIL" && "$stable_after" == "$stable_before" && "$reason" == *"timeline"* ]]; then
    record_pass 2 "Deploy v2_buggy" "phase=${phase}, sla=${sla_res}, stable preserved=${stable_after}"
  else
    record_fail 2 "Deploy v2_buggy" "phase=${phase} sla=${sla_res} stable=${stable_after} reason=${reason}"
  fi
else
  record_fail 2 "Deploy v2_buggy" "rollback play exited non-zero (see $TMP_DIR/s02.log)"
  tail -n 30 "$TMP_DIR/s02.log"
fi

# ---------------------------------------------------------------------------
# Scenario 3: Deploy v2_fast -> SLA pass and promotion
# ---------------------------------------------------------------------------
echo -e "\n>>> Scenario 3: Deploy v2_fast (SLA pass & promotion)"
stable_before="$(read_state_field "d['stable_slot']")"
if run_ansible playbooks/site.yml -e app_mode=v2_fast -e build=v2_fast >"$TMP_DIR/s03.log" 2>&1; then
  run_dir="$(latest_run_dir)"
  check_probe_for_run "$run_dir"
  phase="$(mc_latest_field "d['phase']")"
  sla_res="$(mc_latest_field "d['sla_result']")"
  stable_after="$(read_state_field "d['stable_slot']")"
  stable_mode="$(read_state_field "d['stable_app_mode']")"
  if [[ "$phase" == "PROMOTED" && "$sla_res" == "PASS" && "$stable_after" != "$stable_before" && "$stable_mode" == "v2_fast" ]]; then
    record_pass 3 "Deploy v2_fast" "phase=${phase}, sla=${sla_res}, flipped ${stable_before} -> ${stable_after}"
  else
    record_fail 3 "Deploy v2_fast" "phase=${phase} sla=${sla_res} stable=${stable_after}/${stable_mode}"
  fi
else
  record_fail 3 "Deploy v2_fast" "v2_fast deploy failed (see $TMP_DIR/s03.log)"
  tail -n 30 "$TMP_DIR/s03.log"
fi

# ---------------------------------------------------------------------------
# Scenario 5: Deploy again after a promotion (inactive slot; active untouched)
# ---------------------------------------------------------------------------
echo -e "\n>>> Scenario 5: Deploy again after promotion"
active_slot="$(read_state_field "d['stable_slot']")"
inactive_slot="$(read_state_field "d['canary_slot']")"
pid_before="$(systemctl show -p MainPID --value "${active_slot}.service")"
ts_before="$(systemctl show -p ActiveEnterTimestamp --value "${active_slot}.service")"
if run_ansible playbooks/site.yml -e app_mode=v2_fast -e build=v2_fast_r2 -e promotion_step=100 >"$TMP_DIR/s05.log" 2>&1; then
  run_dir="$(latest_run_dir)"
  check_probe_for_run "$run_dir"
  pid_after="$(systemctl show -p MainPID --value "${active_slot}.service")"
  ts_after="$(systemctl show -p ActiveEnterTimestamp --value "${active_slot}.service")"
  new_stable="$(read_state_field "d['stable_slot']")"
  if [[ "$new_stable" == "$inactive_slot" && "$pid_before" == "$pid_after" && "$ts_before" == "$ts_after" ]]; then
    record_pass 5 "Deploy again after promotion" "targeted ${inactive_slot}, promoted cleanly, ${active_slot} PID=${pid_before} never restarted"
  else
    record_fail 5 "Deploy again after promotion" "new_stable=${new_stable} expected=${inactive_slot}; PID ${pid_before}->${pid_after}"
  fi
else
  record_fail 5 "Deploy again after promotion" "second deploy failed (see $TMP_DIR/s05.log)"
fi

# ---------------------------------------------------------------------------
# Scenario 6: Canary health check fails before traffic shift -> ABORTED
# ---------------------------------------------------------------------------
echo -e "\n>>> Scenario 6: Canary health check failure before traffic shift"
stable_before="$(read_state_field "d['stable_slot']")"
weights_before="$(read_state_field "d['weights']")"
if run_ansible playbooks/site.yml -e app_mode=v2_fast -e build=v2_badhealth -e postgres_port=1 >"$TMP_DIR/s06.log" 2>&1; then
  record_fail 6 "Canary health check fails" "expected non-zero exit on canary health failure, got 0"
else
  run_dir="$(latest_run_dir)"
  check_probe_for_run "$run_dir"
  phase="$(mc_latest_field "d['phase']")"
  stable_after="$(read_state_field "d['stable_slot']")"
  weights_after="$(read_state_field "d['weights']")"
  if [[ "$phase" == "ABORTED" && "$stable_after" == "$stable_before" && "$weights_after" == "$weights_before" ]]; then
    record_pass 6 "Canary health check fails" "phase=${phase}, stable=${stable_after} and weights=${weights_after} untouched"
  else
    record_fail 6 "Canary health check fails" "phase=${phase}, stable=${stable_after}, weights=${weights_after}"
  fi
fi

# ---------------------------------------------------------------------------
# Scenario 7: k6 execution fails or sample floor missed -> ABORTED/INVALID
# ---------------------------------------------------------------------------
echo -e "\n>>> Scenario 7: k6 sample floor missed & k6 execution failure"
s7_ok=true
# 7a: sample floor missed
if run_ansible playbooks/site.yml -e app_mode=v2_fast -e build=v2_short -e k6_warmup=2s -e k6_measure_start=3s -e k6_duration=2s -e k6_rate=10 >"$TMP_DIR/s07a.log" 2>&1; then
  s7_ok=false
  s7_detail="7a unexpectedly exited 0"
else
  check_probe_for_run "$(latest_run_dir)"
  p7a="$(mc_latest_field "d['phase']")"
  r7a="$(mc_latest_field "d['sla_result']")"
  if [[ "$p7a" != "ABORTED" || "$r7a" != "INVALID" ]]; then
    s7_ok=false
    s7_detail="7a got phase=${p7a} sla=${r7a}"
  fi
fi
# 7b: k6 execution failure
if [[ "$s7_ok" == "true" ]]; then
  if run_ansible playbooks/site.yml -e app_mode=v2_fast -e build=v2_k6err -e k6_warmup=notaduration >"$TMP_DIR/s07b.log" 2>&1; then
    s7_ok=false
    s7_detail="7b unexpectedly exited 0"
  else
    check_probe_for_run "$(latest_run_dir)"
    p7b="$(mc_latest_field "d['phase']")"
    r7b="$(mc_latest_field "d['sla_result']")"
    if [[ "$p7b" != "ABORTED" || "$r7b" != "INVALID" ]]; then
      s7_ok=false
      s7_detail="7b got phase=${p7b} sla=${r7b}"
    fi
  fi
fi
if [[ "$s7_ok" == "true" ]]; then
  record_pass 7 "k6 fails / sample floor missed" "both sub-tests yielded phase=ABORTED, sla=INVALID (never PASS)"
else
  record_fail 7 "k6 fails / sample floor missed" "${s7_detail}"
fi

# ---------------------------------------------------------------------------
# Scenario 8: Invalid Nginx configuration -> previous working config preserved
# ---------------------------------------------------------------------------
echo -e "\n>>> Scenario 8: Invalid Nginx config preserves previous working config"
conf_sha_before="$(sha256sum /etc/nginx/conf.d/chirp.conf | awk '{print $1}')"
cat >"$TMP_DIR/s08_bad_nginx.yml" <<YAML
---
- name: Test invalid Nginx config rollback in load_balancer role
  hosts: localhost
  gather_facts: false
  become: false
  vars_files:
    - ${PROJECT_ROOT}/group_vars/all.yml
  tasks:
    - name: Invoke load_balancer with invalid keepalive_timeout directive
      ansible.builtin.include_role:
        name: load_balancer
      vars:
        nginx_keepalive_timeout: "INVALID_DIRECTIVE_VALUE"
YAML
if run_ansible "$TMP_DIR/s08_bad_nginx.yml" >"$TMP_DIR/s08.log" 2>&1; then
  record_fail 8 "Nginx configuration invalid" "expected failure on invalid nginx config, got exit 0"
else
  conf_sha_after="$(sha256sum /etc/nginx/conf.d/chirp.conf | awk '{print $1}')"
  if [[ "$conf_sha_before" == "$conf_sha_after" ]] && sudo nginx -t >/dev/null 2>&1 && curl -fsS http://127.0.0.1:8080/health >/dev/null; then
    record_pass 8 "Nginx configuration invalid" "chirp.conf SHA-256 preserved (${conf_sha_after:0:12}), nginx -t OK, :8080 healthy"
  else
    record_fail 8 "Nginx configuration invalid" "config changed or nginx unhealthy after failed validation"
  fi
fi

# ---------------------------------------------------------------------------
# Scenario 9: Failure during rescue -> final outcome FAILED (never ROLLED_BACK)
# ---------------------------------------------------------------------------
echo -e "\n>>> Scenario 9: Failure during rescue -> FAILED"
run_ansible playbooks/site.yml -e app_mode=v2_buggy -e build=v2_rescue_fail >"$TMP_DIR/s09.log" 2>&1 &
s09_pid=$!

# Wait until CANARY_BENCHMARK begins (preflight nginx -t has already passed)
injected=false
for _ in $(seq 1 120); do
  if ! kill -0 "$s09_pid" 2>/dev/null; then
    break
  fi
  cur_phase="$(mc_latest_field "d['phase']" 2>/dev/null || true)"
  cur_build="$(mc_latest_field "d['events'][0]['build'] if d.get('events') else ''" 2>/dev/null || true)"
  if [[ "$cur_build" == "v2_rescue_fail" && "$cur_phase" == "CANARY_BENCHMARK" ]]; then
    echo "invalid_directive_for_phase8_rescue_test;" | sudo tee "$BROKEN_NGINX_CONF" >/dev/null
    injected=true
    break
  fi
  sleep 0.5
done

set +e
wait "$s09_pid"
s09_rc=$?
set -e

# Immediately remove injected bad nginx conf and confirm nginx -t healthy again
sudo rm -f "$BROKEN_NGINX_CONF"
sudo nginx -t >/dev/null 2>&1 && sudo systemctl reload nginx >/dev/null 2>&1 || true

check_probe_for_run "$(latest_run_dir)"
phase="$(mc_latest_field "d['phase']")"
if [[ "$injected" == "true" && "$s09_rc" -ne 0 && "$phase" == "FAILED" ]]; then
  record_pass 9 "Failure during rescue" "rescue nginx -t failed -> phase=FAILED (exit=${s09_rc}), never falsely ROLLED_BACK"
else
  record_fail 9 "Failure during rescue" "injected=${injected} rc=${s09_rc} phase=${phase} (see $TMP_DIR/s09.log)"
fi

# ---------------------------------------------------------------------------
# Scenario 10: Mission Control unavailable during deploy -> continues + warning
# ---------------------------------------------------------------------------
echo -e "\n>>> Scenario 10: Mission Control unavailable during deploy"
sudo systemctl stop chirp-mission-control.service
if run_ansible playbooks/site.yml -e app_mode=v2_fast -e build=v2_nomc -e promotion_step=100 >"$TMP_DIR/s10.log" 2>&1; then
  check_probe_for_run "$(latest_run_dir)"
  warn_count="$(grep -c "WARNING: Mission Control notification failed" "$TMP_DIR/s10.log" || true)"
  sudo systemctl start chirp-mission-control.service
  sleep 1
  if [[ "$warn_count" -ge 1 ]] && curl -fsS http://127.0.0.1:9090/api/state >/dev/null; then
    record_pass 10 "Mission Control unavailable" "deploy succeeded with ${warn_count} warning(s); Mission Control restarted & reconstructed state"
  else
    record_fail 10 "Mission Control unavailable" "warn_count=${warn_count} or Mission Control restart check failed"
  fi
else
  sudo systemctl start chirp-mission-control.service || true
  record_fail 10 "Mission Control unavailable" "deploy failed when Mission Control was stopped (see $TMP_DIR/s10.log)"
fi

# ---------------------------------------------------------------------------
# Scenario 11: Concurrent deployment attempt -> second run fails preflight
# ---------------------------------------------------------------------------
echo -e "\n>>> Scenario 11: Concurrent deployment attempt"
run_ansible playbooks/site.yml -e app_mode=v2_fast -e build=v2_conc1 -e promotion_step=100 >"$TMP_DIR/s11_run1.log" 2>&1 &
r1_pid=$!

# Wait for lock acquisition by Run 1
sleep 4

set +e
run_ansible playbooks/site.yml -e app_mode=v2_buggy -e build=v2_conc2 >"$TMP_DIR/s11_run2.log" 2>&1
r2_rc=$?
wait "$r1_pid"
r1_rc=$?
set -e

check_probe_for_run "$(latest_run_dir)"
if [[ "$r2_rc" -ne 0 ]] && grep -q "LOCKED: another deployment already holds the lock" "$TMP_DIR/s11_run2.log" && [[ "$r1_rc" -eq 0 ]]; then
  record_pass 11 "Concurrent deployment attempt" "second run blocked by flock (rc=${r2_rc}); first run promoted cleanly (rc=0)"
else
  record_fail 11 "Concurrent deployment attempt" "r1_rc=${r1_rc} r2_rc=${r2_rc} (see $TMP_DIR/s11_run1.log and $TMP_DIR/s11_run2.log)"
fi

# ---------------------------------------------------------------------------
# Scenario 12: Continuous availability probe across all deployments
# ---------------------------------------------------------------------------
echo -e "\n>>> Scenario 12: Continuous availability probe verification"
probe_report="$(python3 - "${PROBE_RUNS[@]}" <<'PY'
import json, sys
paths = sys.argv[1:]
total_reqs = 0
total_non2xx = 0
total_conn = 0
all_pass = len(paths) > 0
for p in paths:
    with open(p) as f:
        d = json.load(f)
    total_reqs += int(d.get("total_requests", 0))
    total_non2xx += int(d.get("non_2xx_responses", 0))
    total_conn += int(d.get("connection_errors", 0))
    if not d.get("zero_downtime_passed", False):
        all_pass = False
print(f"{'PASS' if (all_pass and total_reqs > 0 and total_non2xx == 0 and total_conn == 0) else 'FAIL'}|{len(paths)}|{total_reqs}|{total_non2xx}|{total_conn}")
PY
)"
IFS='|' read -r p_status p_files p_reqs p_non2xx p_conn <<< "$probe_report"
if [[ "$p_status" == "PASS" ]]; then
  record_pass 12 "Continuous availability probe" "${p_files} runs, ${p_reqs} total probe requests, non_2xx=${p_non2xx}, conn_errors=${p_conn}"
else
  record_fail 12 "Continuous availability probe" "runs=${p_files} reqs=${p_reqs} non_2xx=${p_non2xx} conn_errors=${p_conn}"
fi

# ---------------------------------------------------------------------------
# Final summary table
# ---------------------------------------------------------------------------
echo ""
echo "====================================================================="
echo " Phase 8 Validation Summary"
echo "====================================================================="
for line in "${RESULTS[@]}"; do
  echo "  $line"
done
echo "====================================================================="
if [[ "$FAILURES" -eq 0 ]]; then
  echo "ALL 13 SCENARIOS PASSED!"
  exit 0
else
  echo "${FAILURES} SCENARIO(S) FAILED." >&2
  exit 1
fi
