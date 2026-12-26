#!/usr/bin/env bash
set -euo pipefail

# Isolated tests for scripts/deploy.sh using a temporary git repo, fake
# systemctl/gh/go/curl binaries, and zero live service mutations.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
DEPLOY_SCRIPT="${SCRIPT_DIR}/deploy.sh"

PASS=0
FAIL=0

assert_eq() {
  local actual="$1"
  local expected="$2"
  local msg="$3"
  if [[ "${actual}" != "${expected}" ]]; then
    echo "FAIL: ${msg} (expected '${expected}', got '${actual}')" >&2
    return 1
  fi
}

assert_contains() {
  local haystack="$1"
  local needle="$2"
  local msg="$3"
  if ! printf '%s' "${haystack}" | grep -qF -- "${needle}"; then
    echo "FAIL: ${msg} (missing '${needle}')" >&2
    echo "--- output ---" >&2
    echo "${haystack}" >&2
    echo "--------------" >&2
    return 1
  fi
}

assert_not_contains() {
  local haystack="$1"
  local needle="$2"
  local msg="$3"
  if printf '%s' "${haystack}" | grep -qF -- "${needle}"; then
    echo "FAIL: ${msg} (unexpectedly found '${needle}')" >&2
    echo "--- output ---" >&2
    echo "${haystack}" >&2
    echo "--------------" >&2
    return 1
  fi
}

# Build a fresh isolated sandbox directory with a local bare origin, working repo,
# fake binaries (systemctl, go, gh, curl), and installed gateway 1.3.0.
make_sandbox() {
  local sb
  # Under /tmp, not TMPDIR: deploy.sh refuses a build base with writable
  # ancestors, which an inherited TMPDIR may have.
  sb="$(mktemp -d /tmp/ao-deploy-test-XXXXXX)"
  mkdir -p "${sb}/bin" "${sb}/home/orchestrator-eval/bin" "${sb}/home/.local/lib/ao-operator-gateway/releases/1.3.0" \
    "${sb}/home/.ao/deploy" "${sb}/build-tmp" "${sb}/state" "${sb}/logs"

  # Create a fake git repository with base commit (simulating 82abdb5 + gateway 1.3.0).
  git init --bare "${sb}/origin.git" >/dev/null 2>&1
  git init -b main "${sb}/repo" >/dev/null 2>&1
  git -C "${sb}/repo" config user.email "test@example.com"
  git -C "${sb}/repo" config user.name "Test"
  git -C "${sb}/repo" remote add origin "${sb}/origin.git"

  mkdir -p "${sb}/repo/backend/cmd/ao" "${sb}/repo/backend/internal/storage/sqlite/migrations" \
    "${sb}/repo/operator-gateway/tests" "${sb}/repo/frontend/src/api" "${sb}/repo/docs"
  printf 'module example.com/ao/backend\n\ngo 1.24\n' > "${sb}/repo/backend/go.mod"
  printf 'package main\nfunc main() {}\n' > "${sb}/repo/backend/cmd/ao/main.go"
  printf 'package main\n// base\n' > "${sb}/repo/backend/cmd/ao/helper.go"
  printf '1.3.0\n' > "${sb}/repo/operator-gateway/VERSION"
  printf '# gateway 1.3.0\n' > "${sb}/repo/operator-gateway/gateway.py"
  printf '# policy\n' > "${sb}/repo/operator-gateway/policy.py"
  printf '# merge\n' > "${sb}/repo/operator-gateway/merge_gate.py"
  printf '# register\n' > "${sb}/repo/operator-gateway/register_gate.py"
  printf '# send\n' > "${sb}/repo/operator-gateway/send_gate.py"
  printf '{"version":1,"exact":{"GET":["/healthz"]},"patterns":[]}\n' > "${sb}/repo/operator-gateway/allowlist.json"
  printf '[Unit]\nDescription=fake\n' > "${sb}/repo/operator-gateway/ao-operator-gateway.service"
  printf '# README\n' > "${sb}/repo/operator-gateway/README.md"
  cat > "${sb}/repo/operator-gateway/package.py" <<'PY'
import hashlib, pathlib, sys
ROOT = pathlib.Path(__file__).resolve().parent
RELEASE_FILES = (
    "VERSION", "gateway.py", "policy.py", "merge_gate.py",
    "register_gate.py", "send_gate.py", "allowlist.json",
    "ao-operator-gateway.service", "README.md",
)
out = pathlib.Path(sys.argv[1])
out.mkdir(parents=True, exist_ok=True)
ver = (ROOT / "VERSION").read_text().strip()
arch = out / f"ao-operator-gateway-{ver}.tar.gz"
# Simple payload for fake deploy.py: version + gateway.py marker
data = (f"VER={ver}\n" + (ROOT / "gateway.py").read_text()).encode()
arch.write_bytes(data)
sha = hashlib.sha256(data).hexdigest()
pathlib.Path(f"{arch}.sha256").write_text(f"{sha}  {arch.name}\n")
PY
  cat > "${sb}/repo/operator-gateway/deploy.py" <<'PY'
import os, pathlib, sys
home = pathlib.Path(os.environ["HOME"])
root = home / ".local/lib/ao-operator-gateway"
log = pathlib.Path(os.environ["FAKE_LOG_DIR"]) / "actions.log"
cmd = sys.argv[1]
arg = sys.argv[2]
with log.open("a") as f:
    f.write(f"deploy.py {cmd} {arg}\n")
if cmd == "install":
    if os.environ.get("FAKE_GW_INSTALL_PARTIAL_FAIL") == "1":
        arch = pathlib.Path(arg)
        ver = arch.name.removeprefix("ao-operator-gateway-").removesuffix(".tar.gz")
        rel = root / "releases" / ver
        rel.mkdir(parents=True, exist_ok=True)
        src_dir = pathlib.Path(os.environ["FAKE_REPO_DIR"]) / "operator-gateway"
        for name in (
            "VERSION", "gateway.py", "policy.py", "merge_gate.py",
            "register_gate.py", "send_gate.py", "allowlist.json",
            "ao-operator-gateway.service", "README.md",
        ):
            (rel / name).write_bytes((src_dir / name).read_bytes())
        unit_dir = home / ".config/systemd/user"
        unit_dir.mkdir(parents=True, exist_ok=True)
        (unit_dir / "ao-operator-gateway.service").write_text("[Unit]\nDescription=fake\n")
        cur = root / "current"
        if cur.is_symlink() or cur.exists():
            cur.unlink()
        cur.symlink_to(f"releases/{ver}")
        sys.stderr.write("simulated partial gateway activation failure\n")
        raise SystemExit(1)
    if os.environ.get("FAKE_GW_INSTALL_FAIL") == "1":
        sys.stderr.write("simulated gateway install failure\n")
        raise SystemExit(1)
    arch = pathlib.Path(arg)
    ver = arch.name.removeprefix("ao-operator-gateway-").removesuffix(".tar.gz")
    rel = root / "releases" / ver
    if rel.exists() or rel.is_symlink():
        sys.stderr.write(f"release already exists: {ver}\n")
        raise SystemExit(1)
    rel.mkdir(parents=True, exist_ok=True)
    src_dir = pathlib.Path(os.environ["FAKE_REPO_DIR"]) / "operator-gateway"
    for name in (
        "VERSION", "gateway.py", "policy.py", "merge_gate.py",
        "register_gate.py", "send_gate.py", "allowlist.json",
        "ao-operator-gateway.service", "README.md",
    ):
        (rel / name).write_bytes((src_dir / name).read_bytes())
    cur = root / "current"
    if cur.is_symlink() or cur.exists():
        cur.unlink()
    cur.symlink_to(f"releases/{ver}")
elif cmd == "rollback":
    if os.environ.get("FAKE_TERM_ON_GW_ROLLBACK") == "1":
        marker = pathlib.Path(os.environ["FAKE_LOG_DIR"]) / "termed_gw_rb"
        if not marker.exists():
            marker.write_text("1")
            os.kill(os.getppid(), 15)
    if os.environ.get("FAKE_GW_ROLLBACK_FAIL") == "1":
        sys.stderr.write("simulated gateway rollback failure\n")
        raise SystemExit(1)
    cur = root / "current"
    if cur.is_symlink() or cur.exists():
        cur.unlink()
    cur.symlink_to(f"releases/{arg}")
PY
  cat > "${sb}/repo/operator-gateway/tests/test_fake.py" <<'PY'
import os, pathlib, unittest
class T(unittest.TestCase):
    def test_tmp(self):
        log = pathlib.Path(os.environ["FAKE_LOG_DIR"]) / "env.log"
        with log.open("a") as f:
            f.write(f"gw-test TMPDIR={os.environ.get('TMPDIR','')} GOTMPDIR={os.environ.get('GOTMPDIR','')}\n")
        self.assertTrue(True)
PY
  printf '// schema\n' > "${sb}/repo/frontend/src/api/schema.ts"
  printf '# docs\n' > "${sb}/repo/docs/note.md"

  git -C "${sb}/repo" add -A
  git -C "${sb}/repo" commit -m "base commit (1.3.0)" >/dev/null
  git -C "${sb}/repo" push -u origin main >/dev/null 2>&1
  local base_sha
  base_sha="$(git -C "${sb}/repo" rev-parse HEAD)"
  printf '%s\n' "${base_sha}" > "${sb}/base_sha"

  # Install matching gateway 1.3.0 release files.
  for f in VERSION gateway.py policy.py merge_gate.py register_gate.py send_gate.py allowlist.json ao-operator-gateway.service README.md; do
    cp "${sb}/repo/operator-gateway/${f}" "${sb}/home/.local/lib/ao-operator-gateway/releases/1.3.0/${f}"
  done
  ln -sfn "releases/1.3.0" "${sb}/home/.local/lib/ao-operator-gateway/current"

  # Install fake live daemon binary reporting base_sha.
  cat > "${sb}/home/orchestrator-eval/bin/ao" <<EOF
#!/usr/bin/env bash
echo "dev commit ${base_sha}"
EOF
  chmod 755 "${sb}/home/orchestrator-eval/bin/ao"

  # Temporary daemon database in WAL mode with a goose version table.
  mkdir -p "${sb}/data"
  python3 - "${sb}/data/ao.db" <<'PY'
import sqlite3, sys
c = sqlite3.connect(sys.argv[1])
c.execute("PRAGMA journal_mode=WAL")
c.executescript("""
CREATE TABLE goose_db_version (version_id INTEGER, is_applied INTEGER);
INSERT INTO goose_db_version VALUES (0, 1), (7, 1);
CREATE TABLE a (n INTEGER);
CREATE TABLE b (n INTEGER);
""")
c.close()
PY

  # Fake systemctl.
  cat > "${sb}/bin/systemctl" <<'EOF'
#!/usr/bin/env bash
log="${FAKE_LOG_DIR}/actions.log"
if [[ "${1:-}" == "--user" ]]; then shift; fi
case "${1:-}" in
  is-active)
    if [[ "${2:-}" == "ao-operator-gateway.service" && -f "${FAKE_LOG_DIR}/gw_disabled" ]]; then
      echo "inactive"
      exit 3
    fi
    echo "active"
    ;;
  disable)
    echo "systemctl disable ${*:2}" >> "${log}"
    if [[ "$*" == *"ao-operator-gateway.service"* ]]; then
      : > "${FAKE_LOG_DIR}/gw_disabled"
    fi
    ;;
  show)
    if [[ "$*" == *"MainPID"* ]]; then echo "${FAKE_MAIN_PID:-0}"; fi ;;
  restart)
    echo "systemctl restart ${2:-}" >> "${log}"
    if [[ "${FAKE_TERM_ON_DAEMON_RESTART:-0}" == "1" ]]; then
      marker="${FAKE_LOG_DIR}/termed_once"
      if [[ ! -e "${marker}" ]]; then
        : > "${marker}"
        kill -TERM "${PPID}"
      fi
    fi
    # Fail only on the first restart call when FAKE_DAEMON_RESTART_FAIL_ONCE=1
    if [[ "${FAKE_DAEMON_RESTART_FAIL_ONCE:-0}" == "1" ]]; then
      marker="${FAKE_LOG_DIR}/restart_failed_once"
      if [[ ! -e "${marker}" ]]; then
        : > "${marker}"
        exit 1
      fi
    fi
    if [[ "${FAKE_DAEMON_RESTART_FAIL:-0}" == "1" ]]; then
      exit 1
    fi
    ;;
  *) echo "systemctl $*" >> "${log}" ;;
esac
EOF
  chmod 755 "${sb}/bin/systemctl"

  # Fake go binary capturing TMPDIR, GOTMPDIR, and umask.
  cat > "${sb}/bin/go" <<'EOF'
#!/usr/bin/env bash
log="${FAKE_LOG_DIR}/env.log"
case "${1:-}" in
  version)
    # ao revision discovery using realistic `go version -m` formatting.
    if [[ "${2:-}" == "-m" && -f "${3:-}" ]]; then
      case "${FAKE_GO_META_MODE:-normal}" in
        fail)
          echo "go: failed to read build info" >&2
          exit 1
          ;;
        missing)
          printf '%s: go1.24.0\n' "${3}"
          printf '\tmod\tgithub.com/aoagents/agent-orchestrator/backend\t(devel)\n'
          printf '\tbuild\tvcs=git\n'
          printf '\tbuild\tvcs.modified=false\n'
          exit 0
          ;;
        empty)
          printf '%s: go1.24.0\n' "${3}"
          printf '\tbuild\tvcs.revision=\n'
          printf '\tbuild\tvcs.modified=false\n'
          exit 0
          ;;
        malformed)
          printf '%s: go1.24.0\n' "${3}"
          printf '\tbuild\tvcs.revision=not-a-valid-sha\n'
          printf '\tbuild\tvcs.modified=false\n'
          exit 0
          ;;
        wrong_key)
          rev="$(grep -oE '[0-9a-f]{40}' "${3}" | head -n1 || true)"
          printf '%s: go1.24.0\n' "${3}"
          printf '\tbuild\tvcs.revision_extra=%s\n' "${rev:-deadbeefdeadbeefdeadbeefdeadbeefdeadbeef}"
          printf '\tbuild\tother.vcs.revision=%s\n' "${rev:-deadbeefdeadbeefdeadbeefdeadbeefdeadbeef}"
          printf '\tbuild\tvcs.modified=false\n'
          exit 0
          ;;
        spaces)
          rev="$(grep -oE '[0-9a-f]{40}' "${3}" | head -n1 || true)"
          if [[ -n "${rev}" ]]; then
            printf '%s: go1.24.0\n' "${3}"
            printf '  mod  github.com/aoagents/agent-orchestrator/backend  (devel)\n'
            printf '  build  vcs=git\n'
            printf '  build  vcs.revision=%s\n' "${rev}"
            printf '  build  vcs.time=2026-12-21T00:00:00Z\n'
            printf '  build  vcs.modified=false\n'
          fi
          exit 0
          ;;
        *)
          rev="$(grep -oE '[0-9a-f]{40}' "${3}" | head -n1 || true)"
          if [[ -n "${rev}" ]]; then
            printf '%s: go1.24.0\n' "${3}"
            printf '\tpath\tgithub.com/aoagents/agent-orchestrator/backend/cmd/ao\n'
            printf '\tmod\tgithub.com/aoagents/agent-orchestrator/backend\t(devel)\n'
            printf '\tbuild\tvcs=git\n'
            printf '\tbuild\tvcs.revision=%s\n' "${rev}"
            printf '\tbuild\tvcs.time=2026-12-21T00:00:00Z\n'
            printf '\tbuild\tvcs.modified=false\n'
          fi
          exit 0
          ;;
      esac
    fi
    exit 0
    ;;
  test)
    echo "go-test TMPDIR=${TMPDIR:-} GOTMPDIR=${GOTMPDIR:-} umask=$(umask)" >> "${log}"
    if [[ "${FAKE_GO_QUOTA_FAIL:-0}" == "1" ]]; then
      echo "compile: writing output: write ${GOTMPDIR}/go-build123/a: disk quota exceeded" >&2
      exit 2
    fi
    exit 0
    ;;
  build)
    echo "go-build TMPDIR=${TMPDIR:-} GOTMPDIR=${GOTMPDIR:-} umask=$(umask)" >> "${log}"
    if [[ "${FAKE_GO_QUOTA_FAIL:-0}" == "1" ]]; then
      echo "compile: writing output: write ${GOTMPDIR}/go-build123/a: disk quota exceeded" >&2
      exit 2
    fi
    out=""
    sha=""
    prev=""
    for arg in "$@"; do
      if [[ "${prev}" == "-o" ]]; then out="${arg}"; fi
      if [[ "${arg}" == *"Commit="* ]]; then
        sha="$(printf '%s' "${arg}" | sed -n 's/.*Commit=\([0-9a-f]\{40\}\).*/\1/p')"
      fi
      prev="${arg}"
    done
    [[ -n "${sha}" ]] || sha="$(git rev-parse HEAD 2>/dev/null || echo unknown)"
    printf '#!/usr/bin/env bash\necho "dev commit %s"\n' "${sha}" > "${out}"
    chmod 755 "${out}"
    exit 0
    ;;
esac
EOF
  chmod 755 "${sb}/bin/go"

  # Fake gh binary returning check-runs JSON.
  cat > "${sb}/bin/gh" <<'EOF'
#!/usr/bin/env bash
state="${FAKE_CI_STATE:-success}"
case "${state}" in
  missing)
    printf '{"check_runs":[]}\n'
    ;;
  pending)
    printf '{"check_runs":[{"name":"ci-ok","status":"in_progress","conclusion":null,"started_at":"2026-12-21T00:00:00Z"}]}\n'
    ;;
  failure)
    printf '{"check_runs":[{"name":"ci-ok","status":"completed","conclusion":"failure","started_at":"2026-12-21T00:00:00Z"}]}\n'
    ;;
  *)
    printf '{"check_runs":[{"name":"ci-ok","status":"completed","conclusion":"success","started_at":"2026-12-21T00:00:00Z"}]}\n'
    ;;
esac
EOF
  chmod 755 "${sb}/bin/gh"

  # Fake curl binary simulating daemon + gateway HTTP probes.
  cat > "${sb}/bin/curl" <<'EOF'
#!/usr/bin/env bash
url=""
method="GET"
body=""
write_code=0
for arg in "$@"; do
  if [[ "${prev:-}" == "-X" ]]; then method="${arg}"; fi
  if [[ "${prev:-}" == "-d" ]]; then body="${arg}"; fi
  if [[ "${arg}" == "http://"* ]]; then url="${arg}"; fi
  if [[ "${arg}" == "%{http_code}" ]]; then write_code=1; fi
  prev="${arg}"
done
if [[ "${method}" == "POST" ]]; then
  echo "POST ${url} body=${body}" >> "${FAKE_LOG_DIR}/probes.log"
fi
count_file="${FAKE_LOG_DIR}/curl_calls"
calls=0
[[ -f "${count_file}" ]] && calls="$(cat "${count_file}")"
calls=$((calls + 1))

# Determine active gateway version for realistic post-switch & post-rollback simulation.
gw_cur_ver=""
if [[ -L "${HOME}/.local/lib/ao-operator-gateway/current" ]]; then
  gw_cur_ver="$(readlink "${HOME}/.local/lib/ao-operator-gateway/current" | sed 's|^releases/||')"
fi
is_upgraded=0
[[ "${gw_cur_ver}" != "1.3.0" && -n "${gw_cur_ver}" ]] && is_upgraded=1

if [[ "${method}" == "POST" ]]; then
  # Mixed auth states by default: merge=401, register=403, send=403.
  if [[ "${url}" == *"/merge"* ]]; then
    if [[ "${FAKE_AUTH_DRIFT_MERGE:-0}" == "1" && "${is_upgraded}" -eq 1 ]]; then
      printf '200'
    else
      printf '%s' "${FAKE_AUTH_MERGE:-401}"
    fi
  elif [[ "${url}" == *"/register"* ]]; then
    if [[ "${FAKE_AUTH_DRIFT_REGISTER:-0}" == "1" && "${is_upgraded}" -eq 1 ]]; then
      printf '401'
    else
      printf '%s' "${FAKE_AUTH_REGISTER:-403}"
    fi
  elif [[ "${url}" == *"/send"* ]]; then
    printf '%s' "${FAKE_AUTH_SEND:-403}"
  else
    printf '403'
  fi
  exit 0
fi

if [[ "${url}" == *"/api/v1/sessions"* ]]; then
  printf '[{"id":"s1","status":"working"},{"id":"s2","status":"done"}]\n'
  exit 0
fi

if [[ "${write_code}" -eq 1 ]]; then
  if [[ "${url}" == *":3311/"* && "${FAKE_GW_HEALTH_FAIL:-0}" == "1" && "${is_upgraded}" -eq 1 ]]; then
    printf '503'
  elif [[ "${url}" == *":3301/"* && "${FAKE_DAEMON_HEALTH_FAIL:-0}" == "1" && "${is_upgraded}" -eq 1 ]]; then
    printf '503'
  else
    printf '200'
  fi
fi
EOF
  chmod 755 "${sb}/bin/curl"

  # Write default config for sandbox.
  cat > "${sb}/config" <<EOF
AO_REPO_DIR=${sb}/repo
AO_BIN=${sb}/home/orchestrator-eval/bin/ao
AO_SERVICE=ao-orchestrator-eval.service
AO_DAEMON_PORT=3301
AO_GATEWAY_SERVICE=ao-operator-gateway.service
AO_GATEWAY_PORT=3311
AO_GATEWAY_ROOT=${sb}/home/.local/lib/ao-operator-gateway
AO_DEPLOY_STATE_DIR=${sb}/state
AO_BUILD_TMP_BASE=${sb}/build-tmp
AO_GITHUB_REPO=example/ao
AO_REQUIRED_CHECKS=ci-ok
AO_DEPLOY_DATA_DIR=${sb}/data
AO_DEPLOY_DB_BACKUP_RESERVE_BYTES=1048576
EOF

  printf '%s' "${sb}"
}

run_deploy() {
  local sb="$1"
  shift
  env \
    PATH="${sb}/bin:${PATH}" \
    HOME="${sb}/home" \
    FAKE_LOG_DIR="${sb}/logs" \
    FAKE_REPO_DIR="${sb}/repo" \
    TMPDIR="${FAKE_INHERITED_TMPDIR:-${TMPDIR:-/tmp}}" \
    bash "${DEPLOY_SCRIPT}" --config "${sb}/config" "$@"
}

run_test() {
  local name="$1"
  local fn="$2"
  local sb
  sb="$(make_sandbox)"
  local rc=0
  # Not "( ... ) || rc=$?": that would switch errexit off inside the test, so a
  # failed assertion followed by a passing one would still report PASS.
  set +e
  (set -euo pipefail; "${fn}" "${sb}")
  rc=$?
  set -e
  if [[ "${rc}" -eq 0 ]]; then
    echo "PASS: ${name}"
    PASS=$((PASS + 1))
  else
    echo "FAIL: ${name}" >&2
    FAIL=$((FAIL + 1))
  fi
  rm -rf "${sb}"
}

# --- Test cases ---

test_plan_and_check_no_service_mutations() {
  local sb="$1"
  # Create combined upgrade commit (like 82abdb5 + 1.3.0 -> b70e401 + 1.3.1).
  printf 'package main\n// v2\n' > "${sb}/repo/backend/cmd/ao/helper.go"
  printf '1.3.1\n' > "${sb}/repo/operator-gateway/VERSION"
  printf '# gateway 1.3.1\n' > "${sb}/repo/operator-gateway/gateway.py"
  git -C "${sb}/repo" add -A
  git -C "${sb}/repo" commit -m "combined 1.3.1" >/dev/null
  git -C "${sb}/repo" push origin main >/dev/null 2>&1

  # Default mode is --plan.
  local out
  out="$(run_deploy "${sb}" 2>&1)"
  assert_contains "${out}" "AO Deploy (plan)" "default mode is plan"
  assert_contains "${out}" "REBUILD & RESTART" "plans daemon rebuild"
  assert_contains "${out}" "TEST, PACKAGE & UPGRADE" "plans gateway upgrade"
  assert_contains "${out}" "1 active session(s)" "reports active work"
  [[ ! -s "${sb}/logs/actions.log" ]] || { echo "plan mutated services" >&2; return 1; }

  # --check builds/tests but does not switch services.
  local check_out
  check_out="$(run_deploy "${sb}" --check 2>&1)"
  assert_contains "${check_out}" "Check complete" "check completes"
  [[ ! -s "${sb}/logs/actions.log" ]] || { echo "check mutated services" >&2; return 1; }
}

test_combined_upgrade_order_and_noop_rollback() {
  local sb="$1"
  printf 'package main\n// v2\n' > "${sb}/repo/backend/cmd/ao/helper.go"
  printf '1.3.1\n' > "${sb}/repo/operator-gateway/VERSION"
  printf '# gateway 1.3.1\n' > "${sb}/repo/operator-gateway/gateway.py"
  git -C "${sb}/repo" add -A
  git -C "${sb}/repo" commit -m "combined 1.3.1" >/dev/null
  git -C "${sb}/repo" push origin main >/dev/null 2>&1

  local out
  out="$(run_deploy "${sb}" --apply 2>&1)"
  assert_contains "${out}" "Apply succeeded" "combined apply succeeds"
  assert_contains "${out}" "Recovery command:" "prints recovery command"
  assert_contains "${out}" "merge=401, register=403, send=403" "preserves mixed auth states"

  # Daemon must switch BEFORE gateway.
  local first second
  first="$(sed -n '1p' "${sb}/logs/actions.log")"
  second="$(sed -n '2p' "${sb}/logs/actions.log")"
  assert_contains "${first}" "systemctl restart ao-orchestrator-eval.service" "daemon switched first"
  assert_contains "${second}" "deploy.py install" "gateway switched second"

  # Repeat apply is a no-op.
  : > "${sb}/logs/actions.log"
  local noop_out
  noop_out="$(run_deploy "${sb}" --apply 2>&1)"
  assert_contains "${noop_out}" "no-op" "repeat apply is noop"
  [[ ! -s "${sb}/logs/actions.log" ]] || { echo "noop touched services" >&2; return 1; }

  # Manual rollback skips the noop and rolls back the combined transition in reverse order.
  local rb_out
  rb_out="$(run_deploy "${sb}" --rollback 2>&1)"
  assert_contains "${rb_out}" "Rollback succeeded" "manual rollback succeeds"
  first="$(sed -n '1p' "${sb}/logs/actions.log")"
  second="$(sed -n '2p' "${sb}/logs/actions.log")"
  assert_contains "${first}" "deploy.py rollback 1.3.0" "gateway rolled back first"
  assert_contains "${second}" "systemctl restart ao-orchestrator-eval.service" "daemon rolled back second"
}

test_component_only_upgrades() {
  local sb="$1"
  # Daemon-only change.
  printf 'package main\n// daemon-only\n' > "${sb}/repo/backend/cmd/ao/helper.go"
  git -C "${sb}/repo" add -A
  git -C "${sb}/repo" commit -m "daemon only" >/dev/null
  git -C "${sb}/repo" push origin main >/dev/null 2>&1

  local out
  out="$(run_deploy "${sb}" --apply 2>&1)"
  assert_contains "${out}" "Apply succeeded" "daemon-only apply succeeds"
  assert_not_contains "$(cat "${sb}/logs/actions.log")" "deploy.py" "gateway untouched on daemon-only"

  # Gateway-only change.
  : > "${sb}/logs/actions.log"
  printf '1.3.1\n' > "${sb}/repo/operator-gateway/VERSION"
  printf '# gateway 1.3.1\n' > "${sb}/repo/operator-gateway/gateway.py"
  git -C "${sb}/repo" add -A
  git -C "${sb}/repo" commit -m "gateway only" >/dev/null
  git -C "${sb}/repo" push origin main >/dev/null 2>&1

  out="$(run_deploy "${sb}" --apply 2>&1)"
  assert_contains "${out}" "Apply succeeded" "gateway-only apply succeeds"
  assert_not_contains "$(cat "${sb}/logs/actions.log")" "systemctl restart" "daemon untouched on gateway-only"
  assert_contains "$(cat "${sb}/logs/actions.log")" "deploy.py install" "gateway installed"
}

test_skip_non_runtime_and_conflict() {
  local sb="$1"
  # Docs + frontend schema only -> no-op.
  printf '// updated schema\n' > "${sb}/repo/frontend/src/api/schema.ts"
  printf '# updated docs\n' > "${sb}/repo/docs/note.md"
  git -C "${sb}/repo" add -A
  git -C "${sb}/repo" commit -m "docs and schema only" >/dev/null
  git -C "${sb}/repo" push origin main >/dev/null 2>&1

  local out
  out="$(run_deploy "${sb}" --apply 2>&1)"
  assert_contains "${out}" "no-op" "docs/schema-only is noop"
  [[ ! -s "${sb}/logs/actions.log" ]] || { echo "docs-only mutated services" >&2; return 1; }

  # Gateway version/content conflict: same VERSION 1.3.0, different gateway.py.
  printf '# modified without bump\n' > "${sb}/repo/operator-gateway/gateway.py"
  git -C "${sb}/repo" add -A
  git -C "${sb}/repo" commit -m "conflict" >/dev/null
  git -C "${sb}/repo" push origin main >/dev/null 2>&1

  local rc=0
  out="$(run_deploy "${sb}" --plan 2>&1)" || rc=$?
  assert_eq "${rc}" "1" "conflict exits 1"
  assert_contains "${out}" "version/content conflict" "conflict reported"
}

test_ci_refusal() {
  local sb="$1"
  printf 'package main\n// ci-test\n' > "${sb}/repo/backend/cmd/ao/helper.go"
  git -C "${sb}/repo" add -A
  git -C "${sb}/repo" commit -m "ci test" >/dev/null
  git -C "${sb}/repo" push origin main >/dev/null 2>&1

  local state rc out
  for state in missing pending failure; do
    rc=0
    out="$(FAKE_CI_STATE="${state}" run_deploy "${sb}" --apply 2>&1)" || rc=$?
    assert_eq "${rc}" "1" "CI ${state} refuses apply"
    [[ ! -s "${sb}/logs/actions.log" ]] || { echo "CI ${state} mutated services" >&2; return 1; }
  done
}

test_lock_contention() {
  local sb="$1"
  mkdir -p "${sb}/state"
  if command -v flock >/dev/null 2>&1; then
    exec 8>"${sb}/state/deploy.lock"
    flock -n 8
  else
    mkdir -p "${sb}/state/deploy.lock.d"
  fi

  local rc=0 out
  out="$(run_deploy "${sb}" --check 2>&1)" || rc=$?
  if command -v flock >/dev/null 2>&1; then
    exec 8>&-
  else
    rmdir "${sb}/state/deploy.lock.d"
  fi
  assert_eq "${rc}" "1" "lock contention exits 1"
  assert_contains "${out}" "holds the lock" "lock contention message"
}

test_failed_second_switch_and_health_rollback() {
  local sb="$1"
  printf 'package main\n// v2\n' > "${sb}/repo/backend/cmd/ao/helper.go"
  printf '1.3.1\n' > "${sb}/repo/operator-gateway/VERSION"
  printf '# gateway 1.3.1\n' > "${sb}/repo/operator-gateway/gateway.py"
  git -C "${sb}/repo" add -A
  git -C "${sb}/repo" commit -m "v2" >/dev/null
  git -C "${sb}/repo" push origin main >/dev/null 2>&1

  # Failed second switch (gateway install fails after daemon restarted).
  local rc=0 out
  out="$(FAKE_GW_INSTALL_FAIL=1 run_deploy "${sb}" --apply 2>&1)" || rc=$?
  assert_eq "${rc}" "1" "failed second switch exits 1"
  assert_contains "${out}" "Automatic rollback completed" "daemon rolled back automatically"

  # Failed auth verification triggers reverse rollback (gateway then daemon).
  : > "${sb}/logs/actions.log"
  rc=0
  out="$(FAKE_AUTH_DRIFT_REGISTER=1 run_deploy "${sb}" --apply 2>&1)" || rc=$?
  assert_eq "${rc}" "1" "auth drift exits 1"
  assert_contains "${out}" "anonymous denial changed" "detects auth drift"
  assert_contains "${out}" "Automatic rollback completed" "auto rollback on auth drift"
}

test_build_tmp_isolation_and_quota() {
  local sb="$1"
  local custom_base="${sb}/custom-tmp-base"
  mkdir -p "${custom_base}/sibling-keep"
  printf 'keep me\n' > "${custom_base}/sibling-keep/sentinel"

  printf 'package main\n// tmp-test\n' > "${sb}/repo/backend/cmd/ao/helper.go"
  printf '1.3.1\n' > "${sb}/repo/operator-gateway/VERSION"
  printf '# gateway 1.3.1\n' > "${sb}/repo/operator-gateway/gateway.py"
  git -C "${sb}/repo" add -A
  git -C "${sb}/repo" commit -m "tmp test" >/dev/null
  git -C "${sb}/repo" push origin main >/dev/null 2>&1

  # Make inherited TMPDIR point to a nonexistent path to prove no /tmp fallback.
  local out
  out="$(AO_BUILD_TMP_BASE="${custom_base}" FAKE_INHERITED_TMPDIR="${sb}/nonexistent-tmp" \
    run_deploy "${sb}" --check 2>&1)"
  assert_contains "${out}" "Build temp dir: ${custom_base}/ao-deploy-" "prints custom build tmp dir"
  assert_contains "$(cat "${sb}/logs/env.log")" "TMPDIR=${custom_base}/ao-deploy-" "TMPDIR passed to subprocesses"
  assert_contains "$(cat "${sb}/logs/env.log")" "GOTMPDIR=${custom_base}/ao-deploy-" "GOTMPDIR passed to subprocesses"
  assert_contains "$(cat "${sb}/logs/env.log")" "umask=0022" "umask 022 scoped to go build/test"

  # Sibling sentinel preserved and per-run dir cleaned.
  [[ -f "${custom_base}/sibling-keep/sentinel" ]] || { echo "sibling sentinel deleted" >&2; return 1; }
  local leftovers
  leftovers="$(find "${custom_base}" -maxdepth 1 -name 'ao-deploy-*')"
  [[ -z "${leftovers}" ]] || { echo "leftover temp dir: ${leftovers}" >&2; return 1; }

  # Simulated quota failure leaves services untouched and points to AO_BUILD_TMP_BASE.
  local rc=0
  out="$(AO_BUILD_TMP_BASE="${custom_base}" FAKE_GO_QUOTA_FAIL=1 \
    run_deploy "${sb}" --apply 2>&1)" || rc=$?
  assert_eq "${rc}" "2" "quota failure preserves non-zero exit status"
  assert_contains "${out}" "AO_BUILD_TMP_BASE" "explains how to override AO_BUILD_TMP_BASE"
  assert_contains "${out}" "Refusing to fall back to /tmp" "refuses /tmp fallback"
  [[ ! -s "${sb}/logs/actions.log" ]] || { echo "quota failure touched services" >&2; return 1; }
  [[ -f "${custom_base}/sibling-keep/sentinel" ]] || { echo "sibling sentinel deleted on failure" >&2; return 1; }
}

test_build_tmp_base_permissions() {
  local sb="$1" out code
  # A no-op check never creates build temp storage, so give it a backend delta.
  printf 'package main\n// v2\n' > "${sb}/repo/backend/cmd/ao/helper.go"
  git -C "${sb}/repo" commit -am "backend change" >/dev/null
  git -C "${sb}/repo" push origin main >/dev/null 2>&1

  # A group-writable base left by an earlier run under umask 002 is tightened.
  chmod 775 "${sb}/build-tmp"
  out="$(run_deploy "${sb}" --check 2>&1)" || return 1
  assert_eq "$(stat -c %a "${sb}/build-tmp")" "700" "pre-existing base dir tightened" || return 1

  # Missing parents are created private too.
  out="$(umask 002 && AO_BUILD_TMP_BASE="${sb}/nested/base" run_deploy "${sb}" --check 2>&1)" || return 1
  assert_eq "$(stat -c %a "${sb}/nested")" "700" "created parent is private" || return 1
  assert_eq "$(stat -c %a "${sb}/nested/base")" "700" "created base is private" || return 1

  # A writable, non-sticky ancestor would let another user swap the base, also
  # when it is only reached through a symlink.
  mkdir -p "${sb}/shared/base"
  chmod 775 "${sb}/shared/base"
  chmod 777 "${sb}/shared"
  ln -s "${sb}/shared/base" "${sb}/link"
  local unsafe
  for unsafe in "${sb}/shared/base" "${sb}/link"; do
    code=0
    out="$(AO_BUILD_TMP_BASE="${unsafe}" run_deploy "${sb}" --check 2>&1)" || code=$?
    assert_eq "${code}" "1" "writable ancestor refused: ${unsafe}" || return 1
    assert_contains "${out}" "writable ancestor: ${sb}/shared" "names the unsafe ancestor" || return 1
  done
  assert_eq "$(stat -c %a "${sb}/shared/base")" "775" "refused base left alone" || return 1
  assert_eq "$(ls -A "${sb}/shared/base")" "" "nothing created under refused base" || return 1

  # The filesystem root is never a base.
  code=0
  out="$(AO_BUILD_TMP_BASE=/ run_deploy "${sb}" --check 2>&1)" || code=$?
  assert_eq "${code}" "1" "filesystem root refused" || return 1
  assert_contains "${out}" "must not be the filesystem root" "explains the root refusal" || return 1

  # As root, system directories such as /var pass the ownership check, so an
  # existing base's mode is never changed. A fake id simulates the root deploy.
  printf '#!/bin/sh\n[ "$*" = -u ] && { echo 0; exit; }\nexec %s "$@"\n' "$(command -v id)" > "${sb}/bin/id"
  chmod 755 "${sb}/bin/id"
  mkdir "${sb}/system"
  chmod 755 "${sb}/system"
  code=0
  out="$(AO_BUILD_TMP_BASE="${sb}/system" run_deploy "${sb}" --check 2>&1)" || code=$?
  assert_eq "${code}" "1" "root refuses a non-private existing base" || return 1
  assert_contains "${out}" "must already be mode 0700" "explains the mode refusal" || return 1
  assert_eq "$(stat -c %a "${sb}/system")" "755" "existing mode unchanged as root" || return 1
  out="$(AO_BUILD_TMP_BASE="${sb}/root-new" run_deploy "${sb}" --check 2>&1)" || return 1
  rm "${sb}/bin/id"

  # A shared directory is refused and left alone.
  local tmp_mode
  tmp_mode="$(stat -c %a /tmp)"
  code=0
  out="$(AO_BUILD_TMP_BASE=/tmp run_deploy "${sb}" --check 2>&1)" || code=$?
  assert_eq "${code}" "1" "shared base dir refused" || return 1
  assert_contains "${out}" "must be a private directory owned by" "explains the refusal" || return 1
  assert_eq "$(stat -c %a /tmp)" "${tmp_mode}" "shared dir mode unchanged"
}

test_migration_flag_blocks_rollback() {
  local sb="$1"
  printf 'CREATE TABLE t(id INT);\n' > "${sb}/repo/backend/internal/storage/sqlite/migrations/20261221000000000_test.sql"
  git -C "${sb}/repo" add -A
  git -C "${sb}/repo" commit -m "add migration" >/dev/null
  git -C "${sb}/repo" push origin main >/dev/null 2>&1

  local out
  out="$(run_deploy "${sb}" --apply 2>&1)"
  assert_contains "${out}" "SQLite migration(s) detected" "flags migration"

  local rc=0
  out="$(run_deploy "${sb}" --rollback 2>&1)" || rc=$?
  assert_eq "${rc}" "1" "migration rollback blocked"
  assert_contains "${out}" "blocked for DB safety" "explains DB safety block"
}

test_stale_tracking_ref_resolves_fetched_tip() {
  local sb="$1"
  local base_sha new_sha
  base_sha="$(cat "${sb}/base_sha")"

  # Advance origin/main from a separate clone so repo's refs/remotes/origin/main stays stale.
  git clone -b main "${sb}/origin.git" "${sb}/other" >/dev/null 2>&1
  git -C "${sb}/other" config user.email "test@example.com"
  git -C "${sb}/other" config user.name "Test"
  printf 'package main\n// remote tip\n' > "${sb}/other/backend/cmd/ao/helper.go"
  git -C "${sb}/other" add -A
  git -C "${sb}/other" commit -m "remote advance" >/dev/null
  git -C "${sb}/other" push origin main >/dev/null 2>&1
  new_sha="$(git -C "${sb}/other" rev-parse HEAD)"

  # Ensure local tracking ref is strictly stale at base_sha.
  git -C "${sb}/repo" update-ref refs/remotes/origin/main "${base_sha}"
  # Disable default remote fetch refspec to simulate a repo where plain `git fetch origin main`
  # updates FETCH_HEAD without refreshing refs/remotes/origin/main.
  git -C "${sb}/repo" config --unset-all remote.origin.fetch

  local out
  out="$(run_deploy "${sb}" --plan 2>&1)"
  assert_contains "${out}" "Target SHA:      ${new_sha}" "resolves just-fetched commit despite stale tracking ref"
  assert_not_contains "${out}" "Target SHA:      ${base_sha}" "does not select stale tracking ref"
}

test_unknown_prior_revision_blocks_rollback() {
  local sb="$1"
  # Simulate live daemon binary with no embedded or printable revision.
  cat > "${sb}/home/orchestrator-eval/bin/ao" <<'EOF'
#!/usr/bin/env bash
echo "dev"
EOF
  chmod 755 "${sb}/home/orchestrator-eval/bin/ao"

  printf 'package main\n// v2 no migration\n' > "${sb}/repo/backend/cmd/ao/helper.go"
  git -C "${sb}/repo" add -A
  git -C "${sb}/repo" commit -m "v2" >/dev/null
  git -C "${sb}/repo" push origin main >/dev/null 2>&1

  local out
  out="$(run_deploy "${sb}" --apply 2>&1)"
  assert_contains "${out}" "migration status cannot be verified" "warns on unknown prior revision"
  assert_contains "${out}" "Apply succeeded" "apply still succeeds"

  local rc=0
  out="$(run_deploy "${sb}" --rollback 2>&1)" || rc=$?
  assert_eq "${rc}" "1" "unknown prior revision blocks rollback by default"
  assert_contains "${out}" "blocked for DB safety" "explains fail-closed migration guard"
}

test_restart_failure_restores_daemon_binary() {
  local sb="$1"
  local base_sha
  base_sha="$(cat "${sb}/base_sha")"
  printf 'package main\n// v2\n' > "${sb}/repo/backend/cmd/ao/helper.go"
  git -C "${sb}/repo" add -A
  git -C "${sb}/repo" commit -m "v2" >/dev/null
  git -C "${sb}/repo" push origin main >/dev/null 2>&1

  local rc=0 out
  out="$(FAKE_DAEMON_RESTART_FAIL_ONCE=1 run_deploy "${sb}" --apply 2>&1)" || rc=$?
  assert_eq "${rc}" "1" "restart failure exits 1"
  assert_contains "${out}" "Automatic rollback completed" "rolls back on restart failure"
  assert_contains "$("${sb}/home/orchestrator-eval/bin/ao" version)" "${base_sha}" "restored original daemon binary"
}

test_partial_gateway_install_failure_rolls_back_both() {
  local sb="$1"
  local base_sha
  base_sha="$(cat "${sb}/base_sha")"
  printf 'package main\n// v2\n' > "${sb}/repo/backend/cmd/ao/helper.go"
  printf '1.3.1\n' > "${sb}/repo/operator-gateway/VERSION"
  printf '# gateway 1.3.1\n' > "${sb}/repo/operator-gateway/gateway.py"
  git -C "${sb}/repo" add -A
  git -C "${sb}/repo" commit -m "v2 combined" >/dev/null
  git -C "${sb}/repo" push origin main >/dev/null 2>&1

  local rc=0 out
  out="$(FAKE_GW_INSTALL_PARTIAL_FAIL=1 run_deploy "${sb}" --apply 2>&1)" || rc=$?
  assert_eq "${rc}" "1" "partial gateway install failure exits 1"
  assert_contains "${out}" "Rolling back operator-gateway to 1.3.0" "attempts gateway rollback after nonzero install"
  assert_contains "${out}" "Automatic rollback completed" "both components rolled back and verified"
  assert_eq "$(readlink "${sb}/home/.local/lib/ao-operator-gateway/current")" "releases/1.3.0" "gateway restored to 1.3.0"
  assert_contains "$("${sb}/home/orchestrator-eval/bin/ao" version)" "${base_sha}" "daemon restored to base SHA"
}

test_interrupt_between_switches_rolls_back_and_records() {
  local sb="$1"
  local base_sha
  base_sha="$(cat "${sb}/base_sha")"
  printf 'package main\n// v2\n' > "${sb}/repo/backend/cmd/ao/helper.go"
  printf '1.3.1\n' > "${sb}/repo/operator-gateway/VERSION"
  printf '# gateway 1.3.1\n' > "${sb}/repo/operator-gateway/gateway.py"
  git -C "${sb}/repo" add -A
  git -C "${sb}/repo" commit -m "v2 combined interrupt" >/dev/null
  git -C "${sb}/repo" push origin main >/dev/null 2>&1

  local rc=0 out
  out="$(FAKE_TERM_ON_DAEMON_RESTART=1 run_deploy "${sb}" --apply 2>&1)" || rc=$?
  assert_eq "${rc}" "143" "SIGTERM exits 143 after rollback"
  assert_contains "${out}" "deferring exit until rollback and history recording complete" "defers SIGTERM during apply"
  assert_contains "${out}" "interrupted by SIGTERM before gateway activation" "stops before gateway activation"
  assert_contains "${out}" "Automatic rollback completed" "rolls back daemon cleanly"
  assert_not_contains "$(cat "${sb}/logs/actions.log")" "deploy.py install" "gateway was never switched"
  assert_contains "$("${sb}/home/orchestrator-eval/bin/ao" version)" "${base_sha}" "daemon binary restored to base SHA"
  assert_contains "$(cat "${sb}/state/history.jsonl")" '"status":"rolled_back"' "records rolled_back in history"
  local leftovers
  leftovers="$(find "${sb}/build-tmp" -maxdepth 1 -name 'ao-deploy-*')"
  [[ -z "${leftovers}" ]] || { echo "leftover temp dir after SIGTERM: ${leftovers}" >&2; return 1; }
}

test_first_time_gateway_install_partial_fail_rolls_back() {
  local sb="$1"
  rm -rf "${sb}/home/.local/lib/ao-operator-gateway/current" "${sb}/home/.local/lib/ao-operator-gateway/releases"
  mkdir -p "${sb}/home/.local/lib/ao-operator-gateway"

  local rc=0 out
  out="$(FAKE_GW_INSTALL_PARTIAL_FAIL=1 run_deploy "${sb}" --apply 2>&1)" || rc=$?
  assert_eq "${rc}" "1" "first-time partial gateway failure exits 1"
  assert_contains "${out}" "Deactivating first-time operator-gateway install" "deactivates first-time install"
  assert_contains "${out}" "Automatic rollback completed" "first-time rollback completes cleanly"
  [[ ! -e "${sb}/home/.local/lib/ao-operator-gateway/current" && ! -L "${sb}/home/.local/lib/ao-operator-gateway/current" ]] \
    || { echo "current symlink still present after first-time rollback" >&2; return 1; }
  [[ ! -e "${sb}/home/.config/systemd/user/ao-operator-gateway.service" ]] \
    || { echo "unit file still present after first-time rollback" >&2; return 1; }
  assert_contains "$(cat "${sb}/state/history.jsonl")" '"status":"rolled_back"' "records rolled_back not rollback_failed"
}

test_upgrade_rollback_reapply_gateway() {
  local sb="$1"
  printf '1.3.1\n' > "${sb}/repo/operator-gateway/VERSION"
  printf '# gateway 1.3.1\n' > "${sb}/repo/operator-gateway/gateway.py"
  git -C "${sb}/repo" add -A
  git -C "${sb}/repo" commit -m "gateway 1.3.1" >/dev/null
  git -C "${sb}/repo" push origin main >/dev/null 2>&1

  # Initial upgrade 1.3.0 -> 1.3.1 succeeds via install.
  local out
  out="$(run_deploy "${sb}" --apply 2>&1)"
  assert_contains "${out}" "Apply succeeded" "initial gateway upgrade succeeds"
  assert_eq "$(readlink "${sb}/home/.local/lib/ao-operator-gateway/current")" "releases/1.3.1" "at 1.3.1"

  # Roll back to 1.3.0 (releases/1.3.1 remains on disk with matching contents).
  out="$(run_deploy "${sb}" --rollback 2>&1)"
  assert_contains "${out}" "Rollback succeeded" "rollback to 1.3.0 succeeds"
  assert_eq "$(readlink "${sb}/home/.local/lib/ao-operator-gateway/current")" "releases/1.3.0" "back at 1.3.0"
  [[ -d "${sb}/home/.local/lib/ao-operator-gateway/releases/1.3.1" ]] \
    || { echo "releases/1.3.1 should still exist after rollback" >&2; return 1; }

  # Reapply 1.3.1 reuses existing matching release via deploy.py rollback instead of failing in _write_release.
  : > "${sb}/logs/actions.log"
  out="$(run_deploy "${sb}" --apply 2>&1)"
  assert_contains "${out}" "existing matching release releases/1.3.1 will be reactivated" "plan notes reuse"
  assert_contains "${out}" "Reusing validated existing release operator-gateway 1.3.1" "reuses existing release"
  assert_contains "${out}" "Apply succeeded" "reapply succeeds"
  assert_contains "$(cat "${sb}/logs/actions.log")" "deploy.py rollback 1.3.1" "calls deploy.py rollback 1.3.1"
  assert_eq "$(readlink "${sb}/home/.local/lib/ao-operator-gateway/current")" "releases/1.3.1" "reactivated 1.3.1"
}

test_explicit_ref_stale_tracking_ref() {
  local sb="$1"
  local base_sha new_sha
  base_sha="$(cat "${sb}/base_sha")"

  git clone -b main "${sb}/origin.git" "${sb}/other" >/dev/null 2>&1
  git -C "${sb}/other" config user.email "test@example.com"
  git -C "${sb}/other" config user.name "Test"
  printf 'package main\n// remote explicit ref tip\n' > "${sb}/other/backend/cmd/ao/helper.go"
  git -C "${sb}/other" add -A
  git -C "${sb}/other" commit -m "remote advance explicit" >/dev/null
  git -C "${sb}/other" push origin main >/dev/null 2>&1
  new_sha="$(git -C "${sb}/other" rev-parse HEAD)"

  # Make both local main and refs/remotes/origin/main stale at base_sha.
  git -C "${sb}/repo" update-ref refs/remotes/origin/main "${base_sha}"
  local out
  out="$(run_deploy "${sb}" --plan --ref origin/main 2>&1)"
  assert_contains "${out}" "Target SHA:      ${new_sha}" "--ref origin/main resolves fetched tip"
  assert_not_contains "${out}" "Target SHA:      ${base_sha}" "--ref origin/main skips stale tracking ref"

  git -C "${sb}/repo" update-ref refs/remotes/origin/main "${base_sha}"
  out="$(run_deploy "${sb}" --plan --ref main 2>&1)"
  assert_contains "${out}" "Target SHA:      ${new_sha}" "--ref main resolves fetched tip"
  assert_not_contains "${out}" "Target SHA:      ${base_sha}" "--ref main skips stale local branch"
}

test_manual_rollback_defers_signal() {
  local sb="$1"
  local base_sha
  base_sha="$(cat "${sb}/base_sha")"
  printf 'package main\n// v2\n' > "${sb}/repo/backend/cmd/ao/helper.go"
  printf '1.3.1\n' > "${sb}/repo/operator-gateway/VERSION"
  printf '# gateway 1.3.1\n' > "${sb}/repo/operator-gateway/gateway.py"
  git -C "${sb}/repo" add -A
  git -C "${sb}/repo" commit -m "v2 combined" >/dev/null
  git -C "${sb}/repo" push origin main >/dev/null 2>&1

  local out
  out="$(run_deploy "${sb}" --apply 2>&1)"
  assert_contains "${out}" "Apply succeeded" "initial combined apply succeeds"

  local rc=0
  out="$(FAKE_TERM_ON_GW_ROLLBACK=1 run_deploy "${sb}" --rollback 2>&1)" || rc=$?
  assert_eq "${rc}" "143" "manual rollback preserves SIGTERM exit 143"
  assert_contains "${out}" "Rollback succeeded." "finishes both restores before exiting"
  assert_eq "$(readlink "${sb}/home/.local/lib/ao-operator-gateway/current")" "releases/1.3.0" "gateway rolled back"
  assert_contains "$("${sb}/home/orchestrator-eval/bin/ao" version)" "${base_sha}" "daemon rolled back too"
  assert_contains "$(tail -n1 "${sb}/state/history.jsonl")" '"action":"rollback","status":"success"' "records rollback history"
}

test_rejects_unsupported_gateway_overrides() {
  local sb="$1"
  printf '1.3.1\n' > "${sb}/repo/operator-gateway/VERSION"
  printf '# gateway 1.3.1\n' > "${sb}/repo/operator-gateway/gateway.py"
  git -C "${sb}/repo" add -A
  git -C "${sb}/repo" commit -m "gw 1.3.1" >/dev/null
  git -C "${sb}/repo" push origin main >/dev/null 2>&1

  local rc=0 out
  rc=0
  out="$(AO_DEPLOY_GATEWAY_ROOT="${sb}/alt-gw-root" run_deploy "${sb}" --apply 2>&1)" || rc=$?
  assert_eq "${rc}" "1" "non-default AO_GATEWAY_ROOT rejected"
  assert_contains "${out}" "unsupported AO_GATEWAY_ROOT override" "explains root mismatch"

  rc=0
  out="$(AO_DEPLOY_GATEWAY_SERVICE="custom-gw.service" run_deploy "${sb}" --apply 2>&1)" || rc=$?
  assert_eq "${rc}" "1" "non-default AO_GATEWAY_SERVICE rejected"
  assert_contains "${out}" "unsupported AO_GATEWAY_SERVICE override" "explains service mismatch"

  rc=0
  out="$(AO_DEPLOY_GATEWAY_PORT="4411" run_deploy "${sb}" --apply 2>&1)" || rc=$?
  assert_eq "${rc}" "1" "non-default AO_GATEWAY_PORT rejected"
  assert_contains "${out}" "unsupported AO_GATEWAY_PORT override" "explains port mismatch"

  [[ ! -s "${sb}/logs/actions.log" ]] || { echo "override rejection mutated services" >&2; return 1; }
}

test_first_install_refuses_preexisting_unmanaged_unit() {
  local sb="$1"
  rm -rf "${sb}/home/.local/lib/ao-operator-gateway/current" "${sb}/home/.local/lib/ao-operator-gateway/releases"
  mkdir -p "${sb}/home/.local/lib/ao-operator-gateway" "${sb}/home/.config/systemd/user"
  printf '[Unit]\nDescription=pre-existing unmanaged\n' > "${sb}/home/.config/systemd/user/ao-operator-gateway.service"

  local rc=0 out
  out="$(run_deploy "${sb}" --apply 2>&1)" || rc=$?
  assert_eq "${rc}" "1" "refuses pre-existing unmanaged unit"
  assert_contains "${out}" "unmanaged gateway state" "reports unmanaged gateway state"
  [[ -f "${sb}/home/.config/systemd/user/ao-operator-gateway.service" ]] \
    || { echo "pre-existing unit file was removed" >&2; return 1; }
  [[ ! -s "${sb}/logs/actions.log" ]] || { echo "unmanaged unit check touched services" >&2; return 1; }
}

test_retry_after_failed_first_install_reuses_release() {
  local sb="$1"
  rm -rf "${sb}/home/.local/lib/ao-operator-gateway/current" "${sb}/home/.local/lib/ao-operator-gateway/releases"
  mkdir -p "${sb}/home/.local/lib/ao-operator-gateway"

  # First attempt partially activates then fails, leaving releases/1.3.0 behind.
  local rc=0 out
  out="$(FAKE_GW_INSTALL_PARTIAL_FAIL=1 run_deploy "${sb}" --apply 2>&1)" || rc=$?
  assert_eq "${rc}" "1" "first install partial failure exits 1"
  assert_contains "${out}" "Automatic rollback completed" "first install cleaned up"
  [[ -d "${sb}/home/.local/lib/ao-operator-gateway/releases/1.3.0" ]] \
    || { echo "expected releases/1.3.0 to exist after partial first install" >&2; return 1; }

  # Retry same target reuses validated releases/1.3.0 via deploy.py rollback instead of failing in _write_release.
  : > "${sb}/logs/actions.log"
  rm -f "${sb}/logs/gw_disabled"
  out="$(run_deploy "${sb}" --apply 2>&1)"
  assert_contains "${out}" "existing matching release releases/1.3.0 will be reactivated" "plan detects existing matching release"
  assert_contains "${out}" "Reusing validated existing release operator-gateway 1.3.0" "reuses existing release on retry"
  assert_contains "${out}" "Apply succeeded" "retry after failed first install succeeds"
  assert_contains "$(cat "${sb}/logs/actions.log")" "deploy.py rollback 1.3.0" "calls deploy.py rollback 1.3.0"
  assert_eq "$(readlink "${sb}/home/.local/lib/ao-operator-gateway/current")" "releases/1.3.0" "current linked to 1.3.0"
}

test_history_write_failure_rolls_back() {
  local sb="$1"
  local base_sha
  base_sha="$(cat "${sb}/base_sha")"
  printf 'package main\n// v2\n' > "${sb}/repo/backend/cmd/ao/helper.go"
  printf '1.3.1\n' > "${sb}/repo/operator-gateway/VERSION"
  printf '# gateway 1.3.1\n' > "${sb}/repo/operator-gateway/gateway.py"
  git -C "${sb}/repo" add -A
  git -C "${sb}/repo" commit -m "v2 history fail" >/dev/null
  git -C "${sb}/repo" push origin main >/dev/null 2>&1

  # Force history.jsonl appends to fail by placing a directory at that path.
  mkdir -p "${sb}/state/history.jsonl"

  local rc=0 out
  out="$(run_deploy "${sb}" --apply 2>&1)" || rc=$?
  assert_eq "${rc}" "1" "history append failure exits 1"
  assert_contains "${out}" "failed to record apply success" "reports history write failure"
  assert_contains "${out}" "Automatic rollback completed" "rolls back both components on history failure"
  assert_eq "$(readlink "${sb}/home/.local/lib/ao-operator-gateway/current")" "releases/1.3.0" "gateway restored to 1.3.0"
  assert_contains "$("${sb}/home/orchestrator-eval/bin/ao" version)" "${base_sha}" "daemon restored to base SHA"
}

test_auth_probes_are_side_effect_free() {
  local sb="$1"
  printf '1.3.1\n' > "${sb}/repo/operator-gateway/VERSION"
  printf '# gateway 1.3.1\n' > "${sb}/repo/operator-gateway/gateway.py"
  git -C "${sb}/repo" add -A
  git -C "${sb}/repo" commit -m "gw probe check" >/dev/null
  git -C "${sb}/repo" push origin main >/dev/null 2>&1

  local rc=0 out
  out="$(FAKE_AUTH_DRIFT_MERGE=1 run_deploy "${sb}" --apply 2>&1)" || rc=$?
  assert_eq "${rc}" "1" "auth regression exits 1"
  assert_contains "${out}" "anonymous denial changed" "detects merge auth regression"
  assert_contains "$(cat "${sb}/logs/probes.log")" "9999999999/merge body={" "merge probe uses sentinel ID and malformed JSON"
  assert_contains "$(cat "${sb}/logs/probes.log")" "deploy-probe-nonexistent/dependency-graph/roots/9999999999/register body={" "register probe uses sentinel ID and malformed JSON"
  assert_contains "$(cat "${sb}/logs/probes.log")" "deploy-probe-nonexistent/send body={" "send probe uses sentinel ID and malformed JSON"
  assert_not_contains "$(cat "${sb}/logs/probes.log")" "body={}" "never sends valid empty JSON object"
}

test_refuses_daemon_switch_without_backup() {
  local sb="$1"
  rm -f "${sb}/home/orchestrator-eval/bin/ao"
  printf 'package main\n// v2 no backup\n' > "${sb}/repo/backend/cmd/ao/helper.go"
  git -C "${sb}/repo" add -A
  git -C "${sb}/repo" commit -m "v2 no backup" >/dev/null
  git -C "${sb}/repo" push origin main >/dev/null 2>&1

  local rc=0 out
  out="$(run_deploy "${sb}" --apply 2>&1)" || rc=$?
  assert_eq "${rc}" "1" "missing prior daemon backup exits 1"
  assert_contains "${out}" "cannot back up existing daemon binary" "reports missing backup source"
  [[ ! -s "${sb}/logs/actions.log" ]] || { echo "missing backup switched services" >&2; return 1; }
  [[ ! -e "${sb}/home/orchestrator-eval/bin/ao" ]] || { echo "daemon binary was created without backup" >&2; return 1; }
}

install_large_payload_fakes() {
  local sb="$1"
  # Replace fake curl so /api/v1/sessions streams a >1 MiB valid JSON fixture directly
  # to stdout without ever putting the payload in argv or env.
  cat > "${sb}/bin/curl" <<'EOF'
#!/usr/bin/env bash
url=""
method="GET"
body=""
write_code=0
for arg in "$@"; do
  if [[ "${prev:-}" == "-X" ]]; then method="${arg}"; fi
  if [[ "${prev:-}" == "-d" ]]; then body="${arg}"; fi
  if [[ "${arg}" == "http://"* ]]; then url="${arg}"; fi
  if [[ "${arg}" == "%{http_code}" ]]; then write_code=1; fi
  prev="${arg}"
done
if [[ "${method}" == "POST" ]]; then
  echo "POST ${url} body=${body}" >> "${FAKE_LOG_DIR}/probes.log"
  if [[ "${url}" == *"/merge"* ]]; then
    printf '%s' "${FAKE_AUTH_MERGE:-401}"
  else
    printf '403'
  fi
  exit 0
fi
if [[ "${url}" == *"/api/v1/sessions"* ]]; then
  case "${FAKE_SESSION_MODE:-large}" in
    unavailable)
      exit 7
      ;;
    malformed)
      printf '{not-valid-json'
      exit 0
      ;;
    large)
      python3 -c '
import json, sys
pad = "SECRET_SESSION_PAYLOAD_SENTINEL_9f3c2a_" * 16000
sessions = [
    {"id": "s1", "status": "working", "padding": pad},
    {"id": "s2", "status": "idle", "padding": pad},
    {"id": "s3", "status": "done", "padding": "x"},
    {"id": "s4", "status": "working", "isTerminated": True, "padding": "x"},
]
payload = json.dumps({"sessions": sessions})
assert len(payload.encode("utf-8")) > 1024 * 1024
sys.stdout.write(payload)
'
      exit 0
      ;;
  esac
fi
if [[ "${write_code}" -eq 1 ]]; then
  printf '200'
fi
EOF
  chmod 755 "${sb}/bin/curl"

  # Replace fake gh so check-runs streams >1 MiB multi-page concatenated JSON directly
  # to stdout without passing fixtures through argv or env.
  cat > "${sb}/bin/gh" <<'EOF'
#!/usr/bin/env bash
python3 - "${FAKE_CI_LARGE_MODE:-later_page_success}" <<'PY'
import json, sys
mode = sys.argv[1]
pad = "SECRET_CI_PAYLOAD_SENTINEL_7e4b1d_" * 1000
filler = [
    {
        "name": f"filler-check-{i}",
        "status": "completed",
        "conclusion": "success",
        "started_at": "2026-12-20T00:00:00Z",
        "output": {"title": "ok", "summary": pad},
    }
    for i in range(40)
]
assert len(json.dumps({"check_runs": filler}).encode("utf-8")) > 1024 * 1024

if mode == "later_page_success":
    page1 = {"check_runs": [
        {"name": "ci-ok", "status": "completed", "conclusion": "failure", "started_at": "2026-12-21T00:00:00Z"},
        *filler,
    ]}
    page2 = {"check_runs": [
        {"name": "ci-ok", "status": "completed", "conclusion": "success", "started_at": "2026-12-21T01:00:00Z"},
    ]}
    sys.stdout.write(json.dumps(page1) + "\n" + json.dumps(page2) + "\n")
elif mode == "later_page_failure":
    page1 = {"check_runs": [
        {"name": "ci-ok", "status": "completed", "conclusion": "success", "started_at": "2026-12-21T00:00:00Z"},
        *filler,
    ]}
    page2 = {"check_runs": [
        {"name": "ci-ok", "status": "completed", "conclusion": "failure", "started_at": "2026-12-21T01:00:00Z"},
    ]}
    sys.stdout.write(json.dumps(page1) + "\n" + json.dumps(page2) + "\n")
elif mode == "later_page_pending":
    page1 = {"check_runs": [
        {"name": "ci-ok", "status": "completed", "conclusion": "success", "started_at": "2026-12-21T00:00:00Z"},
        *filler,
    ]}
    page2 = {"check_runs": [
        {"name": "ci-ok", "status": "in_progress", "conclusion": None, "started_at": "2026-12-21T01:00:00Z"},
    ]}
    sys.stdout.write(json.dumps(page1) + "\n" + json.dumps(page2) + "\n")
elif mode == "missing_across_pages":
    page1 = {"check_runs": filler[:20]}
    page2 = {"check_runs": filler[20:]}
    sys.stdout.write(json.dumps(page1) + "\n" + json.dumps(page2) + "\n")
elif mode == "gh_fail_large_stdout":
    sys.stdout.write(json.dumps({"check_runs": filler}) + "\n")
    sys.stderr.write("gh api simulated failure\n")
    raise SystemExit(1)
else:
    raise SystemExit(f"unknown mode: {mode}")
PY
EOF
  chmod 755 "${sb}/bin/gh"
}

test_large_session_and_paginated_ci_payloads() {
  local sb="$1"
  install_large_payload_fakes "${sb}"

  # Gateway-only commit so daemon action is SKIP.
  printf '1.3.1\n' > "${sb}/repo/operator-gateway/VERSION"
  printf '# gateway 1.3.1\n' > "${sb}/repo/operator-gateway/gateway.py"
  git -C "${sb}/repo" add -A
  git -C "${sb}/repo" commit -m "gateway 1.3.1 only" >/dev/null
  git -C "${sb}/repo" push origin main >/dev/null 2>&1

  local tmp_dir="${sb}/private-tmp"
  mkdir -p "${tmp_dir}"

  # --plan with >1 MiB sessions + >1 MiB multi-page check-runs (latest run on page 2 succeeds).
  local out
  out="$(FAKE_INHERITED_TMPDIR="${tmp_dir}" FAKE_CI_LARGE_MODE="later_page_success" \
    run_deploy "${sb}" --plan 2>&1)"
  assert_contains "${out}" "Planned daemon action:  SKIP" "plan skips daemon on gateway-only commit"
  assert_contains "${out}" "Planned gateway action: TEST, PACKAGE & UPGRADE" "plan upgrades gateway"
  assert_contains "${out}" "Active work: 2 active session(s) out of 4 returned" "counts active sessions accurately"
  assert_contains "${out}" "CI check 'ci-ok'" "reports required check"
  assert_contains "${out}" ": success" "selects latest check run from later page"
  assert_not_contains "${out}" "SECRET_SESSION_PAYLOAD_SENTINEL_9f3c2a" "no session payload leak in plan"
  assert_not_contains "${out}" "SECRET_CI_PAYLOAD_SENTINEL_7e4b1d" "no CI payload leak in plan"
  [[ ! -s "${sb}/logs/actions.log" ]] || { echo "plan mutated services" >&2; return 1; }
  [[ -z "$(find "${tmp_dir}" -maxdepth 1 -name 'ao-deploy-ci-*')" ]] || { echo "leftover ci temp files after plan" >&2; return 1; }

  # --check with >1 MiB payloads.
  out="$(FAKE_INHERITED_TMPDIR="${tmp_dir}" FAKE_CI_LARGE_MODE="later_page_success" \
    run_deploy "${sb}" --check 2>&1)"
  assert_contains "${out}" "Check complete" "check completes with large payloads"
  assert_contains "${out}" "Active work: 2 active session(s) out of 4 returned" "check counts active sessions"
  assert_not_contains "${out}" "SECRET_SESSION_PAYLOAD_SENTINEL_9f3c2a" "no session payload leak in check"
  assert_not_contains "${out}" "SECRET_CI_PAYLOAD_SENTINEL_7e4b1d" "no CI payload leak in check"
  [[ ! -s "${sb}/logs/actions.log" ]] || { echo "check mutated services" >&2; return 1; }
  [[ -z "$(find "${tmp_dir}" -maxdepth 1 -name 'ao-deploy-ci-*')" ]] || { echo "leftover ci temp files after check" >&2; return 1; }

  # --apply with >1 MiB payloads succeeds for gateway-only upgrade without restarting daemon.
  out="$(FAKE_INHERITED_TMPDIR="${tmp_dir}" FAKE_CI_LARGE_MODE="later_page_success" \
    run_deploy "${sb}" --apply 2>&1)"
  assert_contains "${out}" "Apply succeeded" "apply succeeds with large payloads"
  assert_contains "${out}" "Active work: 2 active session(s) out of 4 returned" "apply counts active sessions"
  assert_not_contains "$(cat "${sb}/logs/actions.log")" "systemctl restart" "daemon untouched on gateway-only apply"
  assert_contains "$(cat "${sb}/logs/actions.log")" "deploy.py install" "gateway installed on apply"
  assert_not_contains "${out}" "SECRET_SESSION_PAYLOAD_SENTINEL_9f3c2a" "no session payload leak in apply"
  assert_not_contains "${out}" "SECRET_CI_PAYLOAD_SENTINEL_7e4b1d" "no CI payload leak in apply"
  assert_not_contains "$(cat "${sb}/state/history.jsonl")" "SECRET_SESSION_PAYLOAD_SENTINEL_9f3c2a" "no session leak in history"
  assert_not_contains "$(cat "${sb}/state/history.jsonl")" "SECRET_CI_PAYLOAD_SENTINEL_7e4b1d" "no CI leak in history"
  [[ -z "$(find "${tmp_dir}" -maxdepth 1 -name 'ao-deploy-ci-*')" ]] || { echo "leftover ci temp files after apply" >&2; return 1; }
}

test_large_paginated_ci_refuses_apply() {
  local sb="$1"
  install_large_payload_fakes "${sb}"

  printf '1.3.1\n' > "${sb}/repo/operator-gateway/VERSION"
  printf '# gateway 1.3.1\n' > "${sb}/repo/operator-gateway/gateway.py"
  git -C "${sb}/repo" add -A
  git -C "${sb}/repo" commit -m "gateway 1.3.1 ci refusal" >/dev/null
  git -C "${sb}/repo" push origin main >/dev/null 2>&1

  local tmp_dir="${sb}/private-tmp"
  mkdir -p "${tmp_dir}"

  local mode rc out expected
  for mode in later_page_failure later_page_pending missing_across_pages gh_fail_large_stdout; do
    case "${mode}" in
      later_page_failure) expected="FAILED (failure)" ;;
      later_page_pending) expected="PENDING (in_progress)" ;;
      missing_across_pages) expected="MISSING" ;;
      gh_fail_large_stdout) expected="gh api simulated failure" ;;
    esac
    rc=0
    out="$(FAKE_INHERITED_TMPDIR="${tmp_dir}" FAKE_CI_LARGE_MODE="${mode}" \
      run_deploy "${sb}" --apply 2>&1)" || rc=$?
    assert_eq "${rc}" "1" "large CI ${mode} refuses apply"
    assert_contains "${out}" "${expected}" "large CI ${mode} reports ${expected}"
    assert_not_contains "${out}" "SECRET_SESSION_PAYLOAD_SENTINEL_9f3c2a" "no session leak on ${mode}"
    assert_not_contains "${out}" "SECRET_CI_PAYLOAD_SENTINEL_7e4b1d" "no CI leak on ${mode}"
    [[ ! -s "${sb}/logs/actions.log" ]] || { echo "large CI ${mode} mutated services" >&2; return 1; }
    [[ -z "$(find "${tmp_dir}" -maxdepth 1 -name 'ao-deploy-ci-*')" ]] || { echo "leftover ci temp files after ${mode}" >&2; return 1; }
  done
}

test_large_session_best_effort_unavailable() {
  local sb="$1"
  install_large_payload_fakes "${sb}"

  local out
  out="$(FAKE_SESSION_MODE="unavailable" FAKE_CI_LARGE_MODE="later_page_success" \
    run_deploy "${sb}" --plan 2>&1)"
  assert_contains "${out}" "Active work: unable to query" "handles unavailable sessions gracefully"
  assert_contains "${out}" "Plan complete" "plan still completes when sessions unavailable"

  out="$(FAKE_SESSION_MODE="malformed" FAKE_CI_LARGE_MODE="later_page_success" \
    run_deploy "${sb}" --plan 2>&1)"
  assert_contains "${out}" "Active work: response could not be parsed" "handles malformed sessions gracefully"
  assert_contains "${out}" "Plan complete" "plan still completes when sessions malformed"
}

test_daemon_revision_from_go_version_metadata() {
  local sb="$1"
  local base_sha
  base_sha="$(cat "${sb}/base_sha")"

  # Replace fake live daemon binary so `ao version` prints NO commit SHA.
  # This proves discovery uses `go version -m` instead of the `ao version` fallback.
  cat > "${sb}/home/orchestrator-eval/bin/ao" <<EOF
#!/usr/bin/env bash
# embedded-build-rev: ${base_sha}
echo "dev"
EOF
  chmod 755 "${sb}/home/orchestrator-eval/bin/ao"

  # Gateway-only delta (simulating b70e401 -> 1a8334c: gateway upgraded, backend untouched).
  printf '1.3.1\n' > "${sb}/repo/operator-gateway/VERSION"
  printf '# gateway 1.3.1\n' > "${sb}/repo/operator-gateway/gateway.py"
  git -C "${sb}/repo" add -A
  git -C "${sb}/repo" commit -m "gateway-only 1.3.1" >/dev/null
  git -C "${sb}/repo" push origin main >/dev/null 2>&1

  # Tab-separated real `go version -m` output with adjacent metadata.
  local out
  out="$(FAKE_GO_META_MODE="normal" run_deploy "${sb}" --plan 2>&1)"
  assert_contains "${out}" "Daemon current:  ${base_sha}" "parses tab-separated vcs.revision=<sha>"
  assert_contains "${out}" "Delta files:     2 total" "shows nonempty diff"
  assert_contains "${out}" "Planned daemon action:  SKIP" "skips daemon on gateway-only delta"
  assert_contains "${out}" "Planned gateway action: TEST, PACKAGE & UPGRADE" "upgrades gateway"
  assert_not_contains "${out}" "migration status cannot be verified" "no spurious unknown-migration warning"
  [[ ! -s "${sb}/logs/actions.log" ]] || { echo "plan mutated services" >&2; return 1; }

  # Space-separated `go version -m` output also parses cleanly.
  out="$(FAKE_GO_META_MODE="spaces" run_deploy "${sb}" --plan 2>&1)"
  assert_contains "${out}" "Daemon current:  ${base_sha}" "parses space-separated vcs.revision=<sha>"
  assert_contains "${out}" "Planned daemon action:  SKIP" "skips daemon with space-separated metadata"
  assert_not_contains "${out}" "migration status cannot be verified" "no unknown-migration warning (spaces)"

  # Simulated --apply on gateway-only delta performs NO daemon build/test/replacement/restart.
  : > "${sb}/logs/actions.log"
  : > "${sb}/logs/env.log"
  out="$(FAKE_GO_META_MODE="normal" run_deploy "${sb}" --apply 2>&1)"
  assert_contains "${out}" "Apply succeeded" "gateway-only apply succeeds"
  assert_not_contains "$(cat "${sb}/logs/actions.log")" "systemctl restart" "daemon not restarted"
  assert_not_contains "$(cat "${sb}/logs/env.log")" "go-build" "daemon not rebuilt"
  assert_not_contains "$(cat "${sb}/logs/env.log")" "go-test" "daemon tests not run"
  assert_contains "$(cat "${sb}/logs/actions.log")" "deploy.py install" "gateway installed"

  # Missing/empty/malformed/wrong-key/failed metadata must fail closed to unknown + rebuild + warning.
  local mode
  for mode in missing empty malformed wrong_key fail; do
    out="$(FAKE_GO_META_MODE="${mode}" run_deploy "${sb}" --plan 2>&1)"
    assert_contains "${out}" "Daemon current:  unknown" "metadata mode '${mode}' reports unknown"
    assert_contains "${out}" "Planned daemon action:  REBUILD & RESTART" "metadata mode '${mode}' plans daemon rebuild"
    assert_contains "${out}" "migration status cannot be verified" "metadata mode '${mode}' warns unknown migration"
  done

  # Real backend runtime change on top of valid metadata must plan daemon rebuild.
  printf 'package main\n// runtime change\n' > "${sb}/repo/backend/cmd/ao/helper.go"
  git -C "${sb}/repo" add -A
  git -C "${sb}/repo" commit -m "backend runtime change" >/dev/null
  git -C "${sb}/repo" push origin main >/dev/null 2>&1

  out="$(FAKE_GO_META_MODE="normal" run_deploy "${sb}" --plan 2>&1)"
  assert_contains "${out}" "Daemon current:  ${base_sha}" "reads real base SHA on backend delta"
  assert_contains "${out}" "Planned daemon action:  REBUILD & RESTART" "plans daemon rebuild on backend change"
  assert_not_contains "${out}" "migration status cannot be verified" "known history has no unknown-migration warning"
}

# Commit one file on top of the sandbox base and push it.
push_change() {
  local sb="$1" path="$2" content="$3"
  mkdir -p "$(dirname "${sb}/repo/${path}")"
  printf '%s\n' "${content}" > "${sb}/repo/${path}"
  git -C "${sb}/repo" add -A
  git -C "${sb}/repo" commit -m "change ${path}" >/dev/null
  git -C "${sb}/repo" push origin main >/dev/null 2>&1
}

MIGRATION="backend/internal/storage/sqlite/migrations/002_x.sql"

db_query() {
  python3 - "$1" "$2" <<'PY'
import pathlib, sqlite3, sys
c = sqlite3.connect(pathlib.Path(sys.argv[1]).as_uri() + "?mode=ro", uri=True)
print("|".join(str(v) for row in c.execute(sys.argv[2]) for v in row))
PY
}

# The one backup directory of a sandbox that made exactly one.
only_backup() {
  local -a found=("$1/state/db-backups"/tx-*)
  [[ "${#found[@]}" -eq 1 && -d "${found[0]}" ]] || { echo "expected one DB backup, got: ${found[*]}" >&2; return 1; }
  printf '%s' "${found[0]}"
}

assert_live_untouched() {
  local sb="$1" before="$2" msg="$3"
  assert_eq "$(sha256sum "${sb}/home/orchestrator-eval/bin/ao")" "${before}" "${msg}: daemon binary unchanged"
  assert_not_contains "$(cat "${sb}/logs/actions.log" 2>/dev/null)" "systemctl" "${msg}: no service action"
  assert_eq "$(find "${sb}/state/db-backups" -type f 2>/dev/null)" "" "${msg}: no backup files left"
}

test_no_db_backup_without_schema_change() {
  local sb="$1"
  push_change "${sb}" backend/cmd/ao/helper.go 'package main // v2'
  local out
  out="$(run_deploy "${sb}" --apply 2>&1)"
  assert_contains "${out}" "Database backup:        SKIP" "plan says no backup"
  assert_contains "${out}" "Apply succeeded" "apply succeeds"
  [[ ! -e "${sb}/state/db-backups" ]] || { echo "unexpected DB backup" >&2; return 1; }
}

test_migration_backs_up_before_switching() {
  local sb="$1"
  push_change "${sb}" "${MIGRATION}" '-- m'
  local out dir base_sha
  base_sha="$(cat "${sb}/base_sha")"
  out="$(run_deploy "${sb}" --apply 2>&1)"
  assert_contains "${out}" "Apply succeeded" "apply succeeds"
  assert_contains "${out%%Activating new AO daemon*}" "Verified database backup" "backup precedes the switch"
  dir="$(only_backup "${sb}")"
  assert_eq "$(db_query "${dir}/ao.db" 'PRAGMA integrity_check')" "ok" "backup opens and is intact"
  assert_eq "$(ls "${dir}" | tr '\n' ' ')" "ao.db ao.db.sha256 manifest.json " "self-contained backup"
  (cd "${dir}" && sha256sum -c ao.db.sha256 >/dev/null)
  assert_eq "$(stat -c %a "${dir}" "${dir}/ao.db" | tr '\n' ' ')" "700 600 " "private backup"
  assert_contains "$(cat "${dir}/manifest.json")" "\"daemon_sha\": \"${base_sha}\"" "manifest records the version"
  assert_contains "$(cat "${sb}/state/history.jsonl")" "\"db_backup\":\"${dir}/ao.db\"" "history records the path"
  assert_contains "$(cat "${sb}/state/history.jsonl")" "\"db_backup_schema_version\":\"7\"" "history records schema"
}

test_schema_code_change_backs_up() {
  local sb="$1"
  push_change "${sb}" backend/internal/storage/sqlite/db.go 'package sqlite'
  run_deploy "${sb}" --apply >/dev/null 2>&1
  only_backup "${sb}" >/dev/null
}

test_unknown_revision_backs_up() {
  local sb="$1"
  printf '#!/usr/bin/env bash\necho dev\n' > "${sb}/home/orchestrator-eval/bin/ao"
  push_change "${sb}" backend/cmd/ao/helper.go 'package main // v2'
  run_deploy "${sb}" --apply >/dev/null 2>&1
  only_backup "${sb}" >/dev/null
}

test_db_backup_failures_leave_service_alone() {
  local sb="$1"
  push_change "${sb}" "${MIGRATION}" '-- m'
  local before out rc
  before="$(sha256sum "${sb}/home/orchestrator-eval/bin/ao")"
  cp "${sb}/data/ao.db" "${sb}/good.db"

  expect_refusal() {
    local msg="$1" needle="$2"
    rc=0
    out="$(run_deploy "${sb}" --apply 2>&1)" || rc=$?
    assert_eq "${rc}" "1" "${msg} exits 1"
    assert_contains "${out}" "${needle}" "${msg} reported"
    assert_live_untouched "${sb}" "${before}" "${msg}"
  }

  AO_DEPLOY_DB_BACKUP_RESERVE_BYTES=999999999999999999 expect_refusal "no space" "not enough free space"
  assert_not_contains "$(cat "${sb}/logs/env.log" 2>/dev/null)" "go-build" "no space fails before the build"

  AO_DEPLOY_DATA_DIR="${sb}/nowhere" expect_refusal "missing database" "database not found"

  head -c 8192 /dev/urandom > "${sb}/data/ao.db"
  expect_refusal "unreadable database" "database backup or verification failed"

  # An index whose definition no longer matches its content fails integrity_check.
  cp "${sb}/good.db" "${sb}/data/ao.db"
  python3 - "${sb}/data/ao.db" <<'PY'
import sqlite3, sys
c = sqlite3.connect(sys.argv[1], isolation_level=None)
c.execute("CREATE TABLE t (x, y)")
c.execute("INSERT INTO t VALUES (1, 2)")
c.execute("CREATE INDEX i ON t (x)")
c.execute("PRAGMA writable_schema=ON")
c.execute("UPDATE sqlite_master SET sql='CREATE INDEX i ON t (y)' WHERE name='i'")
c.close()
PY
  expect_refusal "failed integrity check" "integrity_check failed"

  cp "${sb}/good.db" "${sb}/data/ao.db"
  cat > "${sb}/bin/python3" <<EOF
#!/usr/bin/env bash
[[ "\$*" != *"import sqlite3; sqlite3.Connection.backup"* ]] || exit 1
exec $(command -v python3) "\$@"
EOF
  chmod 755 "${sb}/bin/python3"
  expect_refusal "no sqlite support" "no usable sqlite3 module"
}

test_failed_metadata_write_leaves_no_backup_files() {
  local sb="$1"
  push_change "${sb}" "${MIGRATION}" '-- m'
  local before name out rc
  before="$(sha256sum "${sb}/home/orchestrator-eval/bin/ao")"
  # Point one metadata write of the backup program into a missing directory.
  cat > "${sb}/bin/python3" <<EOF
#!/usr/bin/env bash
if [[ "\${1:-} \${2:-}" == "-I -" ]]; then
  sed "s|write_durably(\\"\${FAIL_WRITE}\\"|write_durably(\\"missing/\${FAIL_WRITE}\\"|" | $(command -v python3) "\$@"
else
  exec $(command -v python3) "\$@"
fi
EOF
  chmod 755 "${sb}/bin/python3"
  for name in ao.db.sha256 manifest.json; do
    rc=0
    out="$(FAIL_WRITE="${name}" run_deploy "${sb}" --apply 2>&1)" || rc=$?
    assert_eq "${rc}" "1" "failed ${name} write exits 1"
    assert_contains "${out}" "missing/${name}" "failed ${name} write reported"
    assert_live_untouched "${sb}" "${before}" "failed ${name} write"
  done
}

test_data_dir_comes_from_running_daemon() {
  local sb="$1"
  push_change "${sb}" "${MIGRATION}" '-- m'
  env AO_DATA_DIR="${sb}/data" sleep 60 &
  local pid=$!
  # shellcheck disable=SC2064
  trap "kill ${pid} 2>/dev/null || true" EXIT
  local out rc=0
  out="$(FAKE_MAIN_PID="${pid}" AO_DEPLOY_DATA_DIR="${sb}" run_deploy "${sb}" --apply 2>&1)" || rc=$?
  assert_eq "${rc}" "1" "conflicting data dir refused"
  assert_contains "${out}" "is not the running daemon's data dir" "conflict reported"
  sed -i '/^AO_DEPLOY_DATA_DIR=/d' "${sb}/config"
  out="$(FAKE_MAIN_PID="${pid}" run_deploy "${sb}" --apply 2>&1)" || true
  assert_contains "${out}" "Backing up ${sb}/data/ao.db" "uses the daemon's AO_DATA_DIR"
}

test_backup_is_consistent_under_concurrent_writes() {
  local sb="$1"
  push_change "${sb}" "${MIGRATION}" '-- m'
  # Each transaction adds the same row to a and b, so any snapshot has equal counts.
  python3 - "${sb}/data/ao.db" "${sb}/writer" <<'PY' &
import os, sqlite3, sys, time
c = sqlite3.connect(sys.argv[1], timeout=30, isolation_level=None)
c.execute("CREATE TABLE pad (x BLOB)")
c.execute("INSERT INTO pad VALUES (zeroblob(30000000))")
n = 0
end = time.time() + 120
while time.time() < end and not os.path.exists(sys.argv[2] + ".stop"):
    n += 1
    c.execute("BEGIN IMMEDIATE")
    c.execute("INSERT INTO a VALUES (?)", (n,))
    c.execute("INSERT INTO b VALUES (?)", (n,))
    c.execute("COMMIT")
    if n == 50:
        open(sys.argv[2] + ".ready", "w").close()
    time.sleep(0.001)
PY
  local pid=$! i
  # shellcheck disable=SC2064
  trap "kill ${pid} 2>/dev/null || true" EXIT
  for ((i = 0; i < 300; i++)); do
    [[ -e "${sb}/writer.ready" ]] && break
    sleep 0.1
  done
  run_deploy "${sb}" --apply >/dev/null 2>&1
  kill -0 "${pid}" || { echo "writer died during backup" >&2; return 1; }
  : > "${sb}/writer.stop"
  wait "${pid}"
  local db
  db="$(only_backup "${sb}")/ao.db"
  assert_eq "$(db_query "${db}" 'PRAGMA integrity_check')" "ok" "backup intact"
  assert_eq "$(db_query "${db}" 'SELECT (SELECT COUNT(*) FROM a) = (SELECT COUNT(*) FROM b), (SELECT COUNT(*) FROM a) >= 50')" \
    "1|1" "backup is one transactionally consistent snapshot"
}

test_db_backup_retention() {
  local sb="$1"
  local root="${sb}/state/db-backups" day
  for day in 01 02 03 04; do
    mkdir -p "${root}/tx-202601${day}T000000Z-1"
    printf 'db\n' > "${root}/tx-202601${day}T000000Z-1/ao.db"
    printf '{}\n' > "${root}/tx-202601${day}T000000Z-1/manifest.json"
  done
  printf 'keep\n' > "${root}/tx-20260101T000000Z-1/notes.txt"
  # Newer than every verified backup, but unverified: not counted, not removed.
  mkdir -p "${root}/tx-20260105T000000Z-1" "${root}/tx-20260106T000000Z-1" "${root}/other"
  printf 'unverified\n' > "${root}/tx-20260105T000000Z-1/ao.db"
  # A run killed just before the final rename.
  printf 'partial\n' > "${root}/tx-20260106T000000Z-1/ao.db.partial"
  printf 'sum\n' > "${root}/tx-20260106T000000Z-1/ao.db.sha256"
  printf '{}\n' > "${root}/tx-20260106T000000Z-1/manifest.json"
  printf 'keep\n' > "${root}/other/ao.db"

  push_change "${sb}" "${MIGRATION}" '-- m'
  cp "${sb}/data/ao.db" "${sb}/good.db"
  printf 'garbage garbage garbage\n' > "${sb}/data/ao.db"
  run_deploy "${sb}" --apply >/dev/null 2>&1 && { echo "corrupt source accepted" >&2; return 1; }
  [[ -f "${root}/tx-20260101T000000Z-1/ao.db" && -f "${root}/tx-20260102T000000Z-1/ao.db" ]] ||
    { echo "failed backup rotated out a verified one" >&2; return 1; }
  [[ ! -e "${root}/tx-20260106T000000Z-1" ]] || { echo "stale partial backup not removed" >&2; return 1; }

  cp "${sb}/good.db" "${sb}/data/ao.db"
  run_deploy "${sb}" --apply >/dev/null 2>&1
  local kept
  kept="$(cd "${root}" && find . -name manifest.json | sed 's|^\./||; s|/manifest.json||' | sort)"
  assert_eq "$(wc -l <<<"${kept}" | tr -d ' ')" "3" "three verified backups kept"
  assert_contains "${kept}" "tx-20260103T000000Z-1" "second newest old backup kept"
  assert_contains "${kept}" "tx-20260104T000000Z-1" "newest old backup kept"
  [[ ! -e "${root}/tx-20260102T000000Z-1" ]] || { echo "old backup not removed" >&2; return 1; }
  [[ ! -e "${root}/tx-20260101T000000Z-1/ao.db" && -f "${root}/tx-20260101T000000Z-1/notes.txt" ]] ||
    { echo "pruning must remove only its own files" >&2; return 1; }
  [[ -f "${root}/tx-20260105T000000Z-1/ao.db" && -f "${root}/other/ao.db" ]] ||
    { echo "pruning touched files that are not its backups" >&2; return 1; }
}

# Runs the restore commands exactly as docs/operator-deploy.md gives them.
test_documented_restore_drill() {
  local sb="$1"
  push_change "${sb}" "${MIGRATION}" '-- m'
  cp "${sb}/home/orchestrator-eval/bin/ao" "${sb}/old-ao"
  run_deploy "${sb}" --apply >/dev/null 2>&1
  local dir
  dir="$(only_backup "${sb}")"

  # Writes after the backup, left uncheckpointed by a killed process.
  python3 - "${sb}/data/ao.db" <<'PY'
import os, sqlite3, sys
c = sqlite3.connect(sys.argv[1])
c.execute("INSERT INTO a VALUES (99)")
c.commit()
os._exit(0)
PY
  [[ -s "${sb}/data/ao.db-wal" && -e "${sb}/data/ao.db-shm" ]] || { echo "drill needs leftover -wal/-shm" >&2; return 1; }

  awk '/^### Restoring a database backup/{sec=1} sec && /^```bash$/{on=1; next} on && /^```$/{exit} on' \
    "${SCRIPT_DIR}/../docs/operator-deploy.md" |
    sed -e "s|^DATA_DIR=.*|DATA_DIR=${sb}/data|" -e "s|^TX=.*|TX=${dir##*/}|" \
      -e "s|^STATE_DIR=.*|STATE_DIR=${sb}/state|" -e '/^scripts\/deploy.sh --status$/d' > "${sb}/restore.sh"
  assert_contains "$(cat "${sb}/restore.sh")" 'ao.db ao.db-wal ao.db-shm' "docs remove the sidecar files"
  env PATH="${sb}/bin:${PATH}" HOME="${sb}/home" FAKE_LOG_DIR="${sb}/logs" bash "${sb}/restore.sh" >/dev/null

  [[ ! -e "${sb}/data/ao.db-wal" && ! -e "${sb}/data/ao.db-shm" ]] || { echo "stale sidecars remain" >&2; return 1; }
  assert_eq "$(db_query "${sb}/data/ao.db" 'PRAGMA integrity_check')" "ok" "restored database intact"
  assert_eq "$(db_query "${sb}/data/ao.db" 'SELECT COUNT(*) FROM a')" "0" "restored to the backup point"
  assert_eq "$(ls "${sb}/data"/before-restore-*/ | tr '\n' ' ')" "ao.db ao.db-shm ao.db-wal " "old files preserved"
  cmp "${sb}/old-ao" "${sb}/home/orchestrator-eval/bin/ao"
}

run_test "no DB backup without a schema change" test_no_db_backup_without_schema_change
run_test "migration backs up the database before switching" test_migration_backs_up_before_switching
run_test "schema code change backs up the database" test_schema_code_change_backs_up
run_test "unknown revision backs up the database" test_unknown_revision_backs_up
run_test "DB backup failures leave the service alone" test_db_backup_failures_leave_service_alone
run_test "failed metadata write leaves no backup files" test_failed_metadata_write_leaves_no_backup_files
run_test "data dir comes from the running daemon" test_data_dir_comes_from_running_daemon
run_test "DB backup is consistent under concurrent writes" test_backup_is_consistent_under_concurrent_writes
run_test "DB backup retention keeps 3 verified and touches nothing else" test_db_backup_retention
run_test "documented restore drill" test_documented_restore_drill
run_test "plan and check without service mutations" test_plan_and_check_no_service_mutations
run_test "combined upgrade order, noop, and manual rollback" test_combined_upgrade_order_and_noop_rollback
run_test "component-only upgrades" test_component_only_upgrades
run_test "skip non-runtime changes and detect gateway conflict" test_skip_non_runtime_and_conflict
run_test "CI refusal on missing, pending, and failing checks" test_ci_refusal
run_test "lock contention" test_lock_contention
run_test "failed second switch and auth drift automatic rollback" test_failed_second_switch_and_health_rollback
run_test "build temp storage isolation, override, cleanup, and quota failure" test_build_tmp_isolation_and_quota
run_test "build temp base dir is made private or refused" test_build_tmp_base_permissions
run_test "migration flag blocks unsafe rollback" test_migration_flag_blocks_rollback
run_test "stale tracking ref resolves just-fetched tip" test_stale_tracking_ref_resolves_fetched_tip
run_test "unknown prior revision fails closed on rollback" test_unknown_prior_revision_blocks_rollback
run_test "daemon restart failure restores backup binary" test_restart_failure_restores_daemon_binary
run_test "partial gateway install failure rolls back both components" test_partial_gateway_install_failure_rolls_back_both
run_test "interrupt between switches rolls back and records history" test_interrupt_between_switches_rolls_back_and_records
run_test "first-time gateway install partial failure rolls back cleanly" test_first_time_gateway_install_partial_fail_rolls_back
run_test "upgrade, rollback, reapply reuses existing matching gateway release" test_upgrade_rollback_reapply_gateway
run_test "explicit --ref resolves just-fetched tip despite stale refs" test_explicit_ref_stale_tracking_ref
run_test "manual rollback defers signal through both restores and history" test_manual_rollback_defers_signal
run_test "rejects unsupported gateway overrides before switching" test_rejects_unsupported_gateway_overrides
run_test "first install refuses pre-existing unmanaged unit" test_first_install_refuses_preexisting_unmanaged_unit
run_test "retry after failed first install reuses existing release" test_retry_after_failed_first_install_reuses_release
run_test "history write failure rolls back activated components" test_history_write_failure_rolls_back
run_test "auth probes are side-effect free with sentinel IDs and malformed JSON" test_auth_probes_are_side_effect_free
run_test "refuses daemon switch without verified prior backup" test_refuses_daemon_switch_without_backup
run_test "large >1 MiB session and multi-page CI payloads stream cleanly across plan/check/apply" test_large_session_and_paginated_ci_payloads
run_test "large >1 MiB multi-page CI refuses apply on later-page failure/pending/missing and gh error" test_large_paginated_ci_refuses_apply
run_test "unavailable or malformed session response stays best-effort in plan" test_large_session_best_effort_unavailable
run_test "parses real go version -m vcs.revision= metadata without fallback" test_daemon_revision_from_go_version_metadata

echo ""
echo "Summary: ${PASS} passed, ${FAIL} failed"
[[ "${FAIL}" -eq 0 ]]
