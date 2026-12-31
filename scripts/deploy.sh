#!/usr/bin/env bash
set -euo pipefail

# Manual, version-aware upgrade/rollback tool for the AO daemon and
# operator-gateway Linux user-systemd installation.
#
# Defaults to --plan. Only explicit --apply or --rollback may switch services.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
DEFAULT_REPO_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"

MODE="plan"
MODE_EXPLICIT=0
TARGET_REF=""
CONFIG_FILE="${AO_DEPLOY_CONFIG:-${HOME}/.config/ao-deploy/config}"
ALLOW_MIGRATION_ROLLBACK=0

# Configurable machine settings (defaults; overridden by config file / env).
CFG_REPO_DIR="${DEFAULT_REPO_DIR}"
CFG_REMOTE="origin"
CFG_BRANCH="main"
CFG_AO_BIN="${HOME}/orchestrator-eval/bin/ao"
CFG_AO_SERVICE="ao-orchestrator-eval.service"
CFG_DAEMON_PORT="3301"
CFG_GATEWAY_SERVICE="ao-operator-gateway.service"
CFG_GATEWAY_PORT="3311"
CFG_GATEWAY_ROOT="${HOME}/.local/lib/ao-operator-gateway"
CFG_STATE_DIR="${AO_DATA_DIR:-${HOME}/.ao}/deploy"
CFG_BUILD_TMP_BASE="${HOME}/ao-build-tmp"
CFG_REQUIRED_CHECKS="ci-ok"
CFG_GITHUB_REPO=""
CFG_GO_TEST_PKGS="./internal/cli/... ./internal/httpd/... ./internal/service/... ./internal/storage/sqlite/..."
# Empty means: read AO_DATA_DIR from the running daemon process.
CFG_DATA_DIR=""
# Free space required on top of the database backup (build temp space + margin).
CFG_DB_BACKUP_RESERVE_BYTES=10737418240
DB_BACKUP_KEEP=3
# Runtime state tracked for cleanup/signals.
LOCK_ACQUIRED=0
LOCK_KIND=""
LOCK_DIR_PATH=""
RUN_TMP_DIR=""
GH_CI_OUT_FILE=""
GH_CI_ERR_FILE=""
WORKTREE_DIR=""
CREATED_WORKTREE=0
DB_BACKUP_PARTIAL_DIR=""
SIGNAL_CAUGHT=""
APPLY_IN_PROGRESS=0
PENDING_SIGNAL=""

usage() {
  cat <<'EOF'
Usage: scripts/deploy.sh [MODE] [OPTIONS]

Modes (default: --plan):
  --status                 Show live daemon revision, installed gateway release, and health/auth probes.
  --plan                   Fetch remote, resolve target SHA, show delta, CI status, and planned actions.
  --check                  Run --plan plus isolated build/test/package verification without switching services.
  --apply                  Verify CI, build/test affected components, back up, switch services, and verify.
  --rollback               Roll back the last successful non-noop transition from deployment history.

Options:
  --ref <ref-or-sha>       Target git ref or commit SHA (default: <remote>/<branch>, e.g. origin/main).
  --config <path>          Optional KEY=VALUE machine config file (default: ~/.config/ao-deploy/config).
  --allow-migration-rollback
                           Acknowledge DB schema migration risk when running --rollback.
  -h, --help               Show this help message.

Environment overrides:
  AO_DEPLOY_CONFIG         Path to config file.
  AO_BUILD_TMP_BASE        Disk-backed base directory for per-run TMPDIR/GOTMPDIR (default: $HOME/ao-build-tmp).
  AO_DEPLOY_STATE_DIR      Directory for lock, backups, and history (default: ${AO_DATA_DIR:-$HOME/.ao}/deploy).
  AO_DEPLOY_REPO_DIR       Repository root to fetch from and create detached worktrees in.
  AO_DEPLOY_REMOTE         Git remote name (default: origin).
  AO_DEPLOY_BRANCH         Git branch name (default: main).
  AO_DEPLOY_AO_BIN         Path to the daemon executable.
  AO_DEPLOY_AO_SERVICE     User systemd unit name for the AO daemon.
  AO_DEPLOY_DAEMON_PORT    Loopback port for the AO daemon (default: 3301).
  AO_DEPLOY_GATEWAY_SERVICE User systemd unit name for the operator gateway.
  AO_DEPLOY_GATEWAY_PORT   Loopback port for the operator gateway (default: 3311).
  AO_DEPLOY_GATEWAY_ROOT   Installed operator-gateway root (default: ~/.local/lib/ao-operator-gateway).
  AO_DEPLOY_REQUIRED_CHECKS Comma-separated required GitHub check names (default: ci-ok).
  AO_DEPLOY_GITHUB_REPO    owner/repo override for GitHub CI verification.
  AO_DEPLOY_GO_TEST_PKGS   Space-separated Go test package patterns (run inside backend/).
  AO_DEPLOY_DATA_DIR       Daemon data dir holding ao.db (default: read from the running daemon).
  AO_DEPLOY_DB_BACKUP_RESERVE_BYTES
                           Free space required beyond the DB backup itself (default: 10 GiB).

Examples:
  scripts/deploy.sh
  scripts/deploy.sh --status
  scripts/deploy.sh --check --ref b70e401
  scripts/deploy.sh --apply --ref b70e401
  scripts/deploy.sh --rollback
EOF
}

log() {
  printf '%s\n' "$*"
}

warn() {
  printf 'WARNING: %s\n' "$*" >&2
}

err() {
  printf 'ERROR: %s\n' "$*" >&2
}

die() {
  err "$*"
  exit 1
}

die_usage() {
  err "$*"
  exit 2
}

parse_args() {
  while [[ $# -gt 0 ]]; do
    case "$1" in
      --status|--plan|--check|--apply|--rollback)
        local next_mode="${1#--}"
        if [[ "${MODE_EXPLICIT}" -eq 1 && "${MODE}" != "${next_mode}" ]]; then
          die_usage "conflicting mode flags: --${MODE} and --${next_mode}"
        fi
        MODE="${next_mode}"
        MODE_EXPLICIT=1
        shift
        ;;
      --ref)
        [[ $# -ge 2 && -n "${2}" ]] || die_usage "--ref requires a value"
        TARGET_REF="$2"
        shift 2
        ;;
      --ref=*)
        TARGET_REF="${1#--ref=}"
        [[ -n "${TARGET_REF}" ]] || die_usage "--ref requires a non-empty value"
        shift
        ;;
      --config)
        [[ $# -ge 2 && -n "${2}" ]] || die_usage "--config requires a path"
        CONFIG_FILE="$2"
        shift 2
        ;;
      --config=*)
        CONFIG_FILE="${1#--config=}"
        [[ -n "${CONFIG_FILE}" ]] || die_usage "--config requires a non-empty path"
        shift
        ;;
      --allow-migration-rollback)
        ALLOW_MIGRATION_ROLLBACK=1
        shift
        ;;
      -h|--help)
        usage
        exit 0
        ;;
      *)
        die_usage "unknown argument: $1"
        ;;
    esac
  done
}

# Safely load KEY=VALUE machine config without executing arbitrary shell code.
load_config_file() {
  local path="$1"
  [[ -f "${path}" ]] || return 0
  local line key val
  local lineno=0
  while IFS= read -r line || [[ -n "${line}" ]]; do
    lineno=$((lineno + 1))
    # Strip leading/trailing whitespace
    line="${line#"${line%%[![:space:]]*}"}"
    line="${line%"${line##*[![:space:]]}"}"
    [[ -z "${line}" || "${line}" == \#* ]] && continue
    [[ "${line}" == *=* ]] || die "invalid config line ${lineno} in ${path}: expected KEY=VALUE"
    key="${line%%=*}"
    val="${line#*=}"
    key="${key%"${key##*[![:space:]]}"}"
    val="${val#"${val%%[![:space:]]*}"}"
    # Strip matching single or double quotes.
    if [[ "${val}" == \"*\" && "${val}" == *\" && ${#val} -ge 2 ]]; then
      val="${val:1:${#val}-2}"
    elif [[ "${val}" == \'*\' && "${val}" == *\' && ${#val} -ge 2 ]]; then
      val="${val:1:${#val}-2}"
    fi
    # Expand $HOME and ${HOME} safely.
    val="${val//\$\{HOME\}/${HOME}}"
    val="${val//\$HOME/${HOME}}"
    case "${key}" in
      AO_REPO_DIR|AO_DEPLOY_REPO_DIR) CFG_REPO_DIR="${val}" ;;
      AO_REMOTE|AO_DEPLOY_REMOTE) CFG_REMOTE="${val}" ;;
      AO_BRANCH|AO_DEPLOY_BRANCH) CFG_BRANCH="${val}" ;;
      AO_BIN|AO_DEPLOY_AO_BIN) CFG_AO_BIN="${val}" ;;
      AO_SERVICE|AO_DEPLOY_AO_SERVICE) CFG_AO_SERVICE="${val}" ;;
      AO_DAEMON_PORT|AO_DEPLOY_DAEMON_PORT) CFG_DAEMON_PORT="${val}" ;;
      AO_GATEWAY_SERVICE|AO_DEPLOY_GATEWAY_SERVICE) CFG_GATEWAY_SERVICE="${val}" ;;
      AO_GATEWAY_PORT|AO_DEPLOY_GATEWAY_PORT) CFG_GATEWAY_PORT="${val}" ;;
      AO_GATEWAY_ROOT|AO_DEPLOY_GATEWAY_ROOT) CFG_GATEWAY_ROOT="${val}" ;;
      AO_DEPLOY_STATE_DIR|AO_STATE_DIR) CFG_STATE_DIR="${val}" ;;
      AO_BUILD_TMP_BASE) CFG_BUILD_TMP_BASE="${val}" ;;
      AO_REQUIRED_CHECKS|AO_DEPLOY_REQUIRED_CHECKS) CFG_REQUIRED_CHECKS="${val}" ;;
      AO_GITHUB_REPO|AO_DEPLOY_GITHUB_REPO) CFG_GITHUB_REPO="${val}" ;;
      AO_GO_TEST_PKGS|AO_DEPLOY_GO_TEST_PKGS) CFG_GO_TEST_PKGS="${val}" ;;
      AO_DEPLOY_DATA_DIR) CFG_DATA_DIR="${val}" ;;
      AO_DEPLOY_DB_BACKUP_RESERVE_BYTES) CFG_DB_BACKUP_RESERVE_BYTES="${val}" ;;
      *) warn "ignoring unknown config key '${key}' in ${path}:${lineno}" ;;
    esac
  done < "${path}"
}

apply_env_overrides() {
  [[ -n "${AO_DEPLOY_REPO_DIR:-}" ]] && CFG_REPO_DIR="${AO_DEPLOY_REPO_DIR}"
  [[ -n "${AO_DEPLOY_REMOTE:-}" ]] && CFG_REMOTE="${AO_DEPLOY_REMOTE}"
  [[ -n "${AO_DEPLOY_BRANCH:-}" ]] && CFG_BRANCH="${AO_DEPLOY_BRANCH}"
  [[ -n "${AO_DEPLOY_AO_BIN:-}" ]] && CFG_AO_BIN="${AO_DEPLOY_AO_BIN}"
  [[ -n "${AO_DEPLOY_AO_SERVICE:-}" ]] && CFG_AO_SERVICE="${AO_DEPLOY_AO_SERVICE}"
  [[ -n "${AO_DEPLOY_DAEMON_PORT:-}" ]] && CFG_DAEMON_PORT="${AO_DEPLOY_DAEMON_PORT}"
  [[ -n "${AO_DEPLOY_GATEWAY_SERVICE:-}" ]] && CFG_GATEWAY_SERVICE="${AO_DEPLOY_GATEWAY_SERVICE}"
  [[ -n "${AO_DEPLOY_GATEWAY_PORT:-}" ]] && CFG_GATEWAY_PORT="${AO_DEPLOY_GATEWAY_PORT}"
  [[ -n "${AO_DEPLOY_GATEWAY_ROOT:-}" ]] && CFG_GATEWAY_ROOT="${AO_DEPLOY_GATEWAY_ROOT}"
  [[ -n "${AO_DEPLOY_STATE_DIR:-}" ]] && CFG_STATE_DIR="${AO_DEPLOY_STATE_DIR}"
  [[ -n "${AO_BUILD_TMP_BASE:-}" ]] && CFG_BUILD_TMP_BASE="${AO_BUILD_TMP_BASE}"
  [[ -n "${AO_DEPLOY_REQUIRED_CHECKS:-}" ]] && CFG_REQUIRED_CHECKS="${AO_DEPLOY_REQUIRED_CHECKS}"
  [[ -n "${AO_DEPLOY_GITHUB_REPO:-}" ]] && CFG_GITHUB_REPO="${AO_DEPLOY_GITHUB_REPO}"
  [[ -n "${AO_DEPLOY_GO_TEST_PKGS:-}" ]] && CFG_GO_TEST_PKGS="${AO_DEPLOY_GO_TEST_PKGS}"
  [[ -n "${AO_DEPLOY_DATA_DIR:-}" ]] && CFG_DATA_DIR="${AO_DEPLOY_DATA_DIR}"
  [[ -n "${AO_DEPLOY_DB_BACKUP_RESERVE_BYTES:-}" ]] && CFG_DB_BACKUP_RESERVE_BYTES="${AO_DEPLOY_DB_BACKUP_RESERVE_BYTES}"
  return 0
}

cleanup() {
  local rc=$?
  # Never mask a signal exit code.
  if [[ -n "${SIGNAL_CAUGHT}" ]]; then
    if [[ "${SIGNAL_CAUGHT}" == "INT" ]]; then
      rc=130
    elif [[ "${SIGNAL_CAUGHT}" == "TERM" ]]; then
      rc=143
    fi
  fi

  if [[ "${CREATED_WORKTREE}" -eq 1 && -n "${WORKTREE_DIR}" ]]; then
    git -C "${CFG_REPO_DIR}" worktree remove --force "${WORKTREE_DIR}" >/dev/null 2>&1 || true
    rm -rf "${WORKTREE_DIR}" 2>/dev/null || true
    CREATED_WORKTREE=0
  fi

  if [[ -n "${GH_CI_OUT_FILE}" && -f "${GH_CI_OUT_FILE}" ]]; then
    rm -f "${GH_CI_OUT_FILE}" 2>/dev/null || true
    GH_CI_OUT_FILE=""
  fi
  if [[ -n "${GH_CI_ERR_FILE}" && -f "${GH_CI_ERR_FILE}" ]]; then
    rm -f "${GH_CI_ERR_FILE}" 2>/dev/null || true
    GH_CI_ERR_FILE=""
  fi

  # An unfinished DB backup is never usable and is as large as the database.
  if [[ -n "${DB_BACKUP_PARTIAL_DIR}" ]]; then
    remove_partial_db_backup "${DB_BACKUP_PARTIAL_DIR}"
    DB_BACKUP_PARTIAL_DIR=""
  fi

  # Remove only this invocation's private temp directory, never the base or siblings.
  if [[ -n "${RUN_TMP_DIR}" && -d "${RUN_TMP_DIR}" ]]; then
    case "${RUN_TMP_DIR}" in
      "${CFG_BUILD_TMP_BASE}/ao-deploy-"*)
        rm -rf "${RUN_TMP_DIR}" 2>/dev/null || true
        ;;
      *)
        warn "refusing to delete unexpected temp path: ${RUN_TMP_DIR}"
        ;;
    esac
    RUN_TMP_DIR=""
  fi

  if [[ "${LOCK_ACQUIRED}" -eq 1 ]]; then
    if [[ "${LOCK_KIND}" == "mkdir" && -n "${LOCK_DIR_PATH}" ]]; then
      rm -rf "${LOCK_DIR_PATH}" 2>/dev/null || true
    fi
    LOCK_ACQUIRED=0
  fi

  exit "${rc}"
}

on_signal() {
  local sig="$1"
  SIGNAL_CAUGHT="${sig}"
  if [[ "${APPLY_IN_PROGRESS}" -eq 1 ]]; then
    PENDING_SIGNAL="${sig}"
    warn "received SIG${sig} during apply; deferring exit until rollback and history recording complete"
    return 0
  fi
  warn "received SIG${sig}; cleaning up temporary state"
  exit 1
}

trap cleanup EXIT
trap 'on_signal INT' INT
trap 'on_signal TERM' TERM

acquire_lock() {
  local lock_file="${CFG_STATE_DIR}/deploy.lock"
  (umask 077 && mkdir -p "${CFG_STATE_DIR}") || die "failed to create state dir: ${CFG_STATE_DIR}"
  chmod 700 "${CFG_STATE_DIR}" 2>/dev/null || true

  if command -v flock >/dev/null 2>&1; then
    exec 9>"${lock_file}"
    if ! flock -n 9; then
      die "another deploy/check/rollback holds the lock (${lock_file})"
    fi
    LOCK_KIND="flock"
    LOCK_ACQUIRED=1
  else
    LOCK_DIR_PATH="${lock_file}.d"
    if ! mkdir "${LOCK_DIR_PATH}" 2>/dev/null; then
      die "another deploy/check/rollback holds the lock (${LOCK_DIR_PATH})"
    fi
    printf '%s\n' "$$" > "${LOCK_DIR_PATH}/pid"
    LOCK_KIND="mkdir"
    LOCK_ACQUIRED=1
  fi
}

# Anyone who can write to an ancestor can rename the base and substitute their
# own. Same rule as the daemon's codex directory check: each ancestor belongs to
# this user or root, and is group/world-writable only if root-owned and sticky.
require_safe_ancestors() {
  local dir="$1" info owner mode
  while [[ "${dir}" != "/" ]]; do
    dir="$(dirname -- "${dir}")"
    info="$(stat -c '%u %a' -- "${dir}")" || die "cannot inspect build temp ancestor: ${dir}"
    read -r owner mode <<<"${info}"
    if [[ "${owner}" != "${EUID}" && "${owner}" != "0" ]]; then
      die "build temp base has an ancestor owned by another user: ${dir} (set AO_BUILD_TMP_BASE to a private path)"
    fi
    if (( 8#${mode} & 8#022 )) && ! { [[ "${owner}" == "0" ]] && (( 8#${mode} & 8#1000 )); }; then
      die "build temp base has a writable ancestor: ${dir} (chmod go-w it, or set AO_BUILD_TMP_BASE to a private path)"
    fi
  done
}

setup_build_tmp() {
  [[ -n "${CFG_BUILD_TMP_BASE}" ]] || die "AO_BUILD_TMP_BASE must not be empty"
  case "${CFG_BUILD_TMP_BASE}" in
    /tmp|/tmp/*)
      warn "AO_BUILD_TMP_BASE is under /tmp (${CFG_BUILD_TMP_BASE}); prefer a disk-backed path such as \$HOME/ao-build-tmp"
      ;;
  esac

  local err_out=""
  # umask 077: directories created here must not be group/world-writable, or
  # tests that check TMPDIR's ancestors fail under a host umask such as 002.
  if ! err_out="$( (umask 077 && mkdir -p "${CFG_BUILD_TMP_BASE}") 2>&1)"; then
    report_space_error "cannot create build temp base directory" "${CFG_BUILD_TMP_BASE}" "${err_out}"
    exit 1
  fi

  # Work on the physical path from here on, so that retargeting a symlink
  # cannot redirect later writes or cleanup.
  if ! CFG_BUILD_TMP_BASE="$(cd -P -- "${CFG_BUILD_TMP_BASE}" && pwd -P)"; then
    die "cannot resolve build temp base directory"
  fi
  [[ ! "${CFG_BUILD_TMP_BASE}" -ef / ]] || die "build temp base directory must not be the filesystem root (set AO_BUILD_TMP_BASE to a private directory)"
  require_safe_ancestors "${CFG_BUILD_TMP_BASE}"

  # A pre-existing base may be group-writable. Tighten it, but never a directory
  # that is someone else's or shared (sticky, e.g. /tmp when deploying as root).
  if [[ ! -O "${CFG_BUILD_TMP_BASE}" || -k "${CFG_BUILD_TMP_BASE}" ]]; then
    die "build temp base directory must be a private directory owned by $(id -un): ${CFG_BUILD_TMP_BASE} (set AO_BUILD_TMP_BASE to such a path)"
  fi
  # Root owns the system directories, so ownership does not show that a base is
  # ours to change: as root, require 0700 rather than altering an existing mode.
  if [[ "$(id -u)" == "0" ]]; then
    [[ "$(stat -c %a -- "${CFG_BUILD_TMP_BASE}")" == "700" ]] ||
      die "as root, an existing build temp base must already be mode 0700: ${CFG_BUILD_TMP_BASE} (chmod 700 it if it is dedicated to builds, or set AO_BUILD_TMP_BASE to a new path)"
  elif ! err_out="$(chmod 700 "${CFG_BUILD_TMP_BASE}" 2>&1)"; then
    die "cannot set mode 700 on build temp base directory: ${CFG_BUILD_TMP_BASE} (${err_out})"
  fi

  if ! RUN_TMP_DIR="$(mktemp -d "${CFG_BUILD_TMP_BASE}/ao-deploy-XXXXXX" 2>&1)"; then
    local mk_err="${RUN_TMP_DIR}"
    RUN_TMP_DIR=""
    report_space_error "cannot create per-run build temp directory" "${CFG_BUILD_TMP_BASE}" "${mk_err}"
    exit 1
  fi
  chmod 700 "${RUN_TMP_DIR}" 2>/dev/null || true

  local probe="${RUN_TMP_DIR}/.write-probe"
  if ! err_out="$( (printf 'ok\n' > "${probe}") 2>&1 )"; then
    report_space_error "build temp directory is not writable" "${RUN_TMP_DIR}" "${err_out}"
    exit 1
  fi
  rm -f "${probe}"

  local avail_line
  avail_line="$(df -hP "${RUN_TMP_DIR}" 2>/dev/null | awk 'NR==2 {print $4 " free on " $1 " (" $6 ")"}' || true)"
  log "Build temp dir: ${RUN_TMP_DIR} (${avail_line:-space unavailable})"
}

report_space_error() {
  local context="$1"
  local path="$2"
  local detail="${3:-}"
  err "${context}: ${path}"
  [[ -n "${detail}" ]] && err "  detail: ${detail}"
  if printf '%s' "${detail}" | grep -qiE 'disk quota exceeded|no space left on device|edquot|enospc'; then
    err "  quota/space exhausted at ${path}."
    err "  override AO_BUILD_TMP_BASE in ${CONFIG_FILE} or via env (e.g. AO_BUILD_TMP_BASE=/path/with/space)."
    err "  refusing to fall back to /tmp."
  fi
}

# Run a command with TMPDIR/GOTMPDIR scoped strictly to this subprocess and
# report quota/space errors with path + override instructions.
run_with_build_tmp() {
  local label="$1"
  local sub_umask="$2"
  shift 2
  local log_file="${RUN_TMP_DIR}/${label}.log"
  local rc=0
  (
    umask "${sub_umask}"
    export TMPDIR="${RUN_TMP_DIR}"
    export GOTMPDIR="${RUN_TMP_DIR}"
    "$@"
  ) >"${log_file}" 2>&1 || rc=$?
  if [[ "${rc}" -ne 0 ]]; then
    err "${label} failed (exit ${rc}):"
    sed 's/^/  /' "${log_file}" >&2 || true
    if grep -qiE 'disk quota exceeded|no space left on device|edquot|enospc' "${log_file}"; then
      err "Quota or disk space error during ${label} using TMPDIR/GOTMPDIR=${RUN_TMP_DIR}."
      err "Override AO_BUILD_TMP_BASE in ${CONFIG_FILE} or environment (e.g. AO_BUILD_TMP_BASE=/path/with/space)."
      err "Refusing to fall back to /tmp."
    fi
    return "${rc}"
  fi
  return 0
}

http_status() {
  local method="$1"
  local url="$2"
  local body="${3:-}"
  local code="000"
  if [[ "${method}" == "POST" ]]; then
    code="$(curl -sS -o /dev/null -w '%{http_code}' -m 5 -X POST \
      -H 'Content-Type: application/json' -d "${body}" "${url}" 2>/dev/null || echo "000")"
  else
    code="$(curl -sS -o /dev/null -w '%{http_code}' -m 5 "${url}" 2>/dev/null || echo "000")"
  fi
  printf '%s' "${code}"
}

discover_daemon_exe() {
  local exe=""
  local pid=""
  if command -v systemctl >/dev/null 2>&1; then
    pid="$(systemctl --user show --property=MainPID --value "${CFG_AO_SERVICE}" 2>/dev/null || true)"
    if [[ "${pid}" =~ ^[1-9][0-9]*$ ]] && [[ -e "/proc/${pid}/exe" ]]; then
      exe="$(readlink -f "/proc/${pid}/exe" 2>/dev/null || true)"
      # Handle Linux "(deleted)" suffix if binary was replaced without restart.
      exe="${exe% (deleted)}"
    fi
  fi
  if [[ -z "${exe}" && -e "${CFG_AO_BIN}" ]]; then
    exe="${CFG_AO_BIN}"
  fi
  printf '%s' "${exe}"
}

discover_daemon_revision() {
  local bin_path="$1"
  [[ -n "${bin_path}" && -f "${bin_path}" ]] || { printf 'unknown'; return 0; }
  local rev=""
  if command -v go >/dev/null 2>&1; then
    rev="$(go version -m "${bin_path}" 2>/dev/null | awk '
      $1 == "build" && NF == 2 && index($2, "vcs.revision=") == 1 {
        sub(/\r$/, "", $2)
        val = substr($2, length("vcs.revision=") + 1)
        if (val ~ /^[0-9a-fA-F]{7,40}$/) {
          print tolower(val)
          exit
        }
      }
    ' || true)"
  fi
  if [[ -z "${rev}" && -x "${bin_path}" ]]; then
    # Parse "<version> commit <sha> ..." from `ao version`
    rev="$("${bin_path}" version 2>/dev/null | awk '{for (i=1;i<=NF;i++) if ($i=="commit" && i+1<=NF) {print $(i+1); exit}}' || true)"
  fi
  if [[ -n "${rev}" ]]; then
    printf '%s' "${rev}"
  else
    printf 'unknown'
  fi
}

discover_gateway_version() {
  local current="${CFG_GATEWAY_ROOT}/current"
  local version=""
  if [[ -L "${current}" ]]; then
    local target
    target="$(readlink "${current}" 2>/dev/null || true)"
    if [[ "${target}" == releases/* ]]; then
      version="${target#releases/}"
    fi
  fi
  if [[ -z "${version}" && -f "${current}/VERSION" ]]; then
    version="$(tr -d '[:space:]' < "${current}/VERSION")"
  fi
  if [[ -n "${version}" ]]; then
    printf '%s' "${version}"
  else
    printf 'none'
  fi
}

daemon_service_active() {
  command -v systemctl >/dev/null 2>&1 || return 1
  local st
  st="$(systemctl --user is-active "${CFG_AO_SERVICE}" 2>/dev/null || true)"
  [[ "${st}" == "active" ]]
}

gateway_service_active() {
  command -v systemctl >/dev/null 2>&1 || return 1
  local st
  st="$(systemctl --user is-active "${CFG_GATEWAY_SERVICE}" 2>/dev/null || true)"
  [[ "${st}" == "active" ]]
}

probe_auth_matrix() {
  local base="http://127.0.0.1:${CFG_GATEWAY_PORT}"
  local merge_code reg_code send_code
  # Each write gate checks enabled (403) and bearer auth (401) before reading the body.
  # Send intentionally malformed JSON ('{') to nonexistent sentinel IDs so even a
  # regressed auth guard cannot pass body validation or invoke an upstream mutation.
  merge_code="$(http_status POST "${base}/api/v1/prs/9999999999/merge" '{')"
  reg_code="$(http_status POST "${base}/api/v1/projects/deploy-probe-nonexistent/dependency-graph/roots/9999999999/register" '{')"
  send_code="$(http_status POST "${base}/api/v1/sessions/deploy-probe-nonexistent/send" '{')"
  printf '%s %s %s\n' "${merge_code}" "${reg_code}" "${send_code}"
}

verify_health_and_auth() {
  local check_daemon="$1"
  local check_gateway="$2"
  local expected_merge="${3:-}"
  local expected_reg="${4:-}"
  local expected_send="${5:-}"
  local failures=0
  local daemon_base="http://127.0.0.1:${CFG_DAEMON_PORT}"
  local gw_base="http://127.0.0.1:${CFG_GATEWAY_PORT}"

  if [[ "${check_daemon}" -eq 1 ]]; then
    local dh dr
    dh="$(wait_for_http_200 "${daemon_base}/healthz" 15)"
    dr="$(wait_for_http_200 "${daemon_base}/readyz" 15)"
    log "  daemon /healthz: ${dh}, /readyz: ${dr}"
    [[ "${dh}" == "200" && "${dr}" == "200" ]] || { err "daemon health/readiness check failed"; failures=1; }
  fi

  if [[ "${check_gateway}" -eq 1 ]]; then
    local gh gr gi
    gh="$(wait_for_http_200 "${gw_base}/healthz" 15)"
    gr="$(wait_for_http_200 "${gw_base}/readyz" 15)"
    gi="$(wait_for_http_200 "${gw_base}/api/v1/identity" 15)"
    log "  gateway /healthz: ${gh}, /readyz: ${gr}, /api/v1/identity: ${gi}"
    [[ "${gh}" == "200" && "${gr}" == "200" && "${gi}" == "200" ]] || { err "gateway health/readiness/identity check failed"; failures=1; }

    local cur_merge cur_reg cur_send
    read -r cur_merge cur_reg cur_send < <(probe_auth_matrix)
    log "  gateway anonymous write denial: merge=${cur_merge}, register=${cur_reg}, send=${cur_send}"

    verify_one_auth_probe "merge" "${expected_merge}" "${cur_merge}" || failures=1
    verify_one_auth_probe "register" "${expected_reg}" "${cur_reg}" || failures=1
    verify_one_auth_probe "send" "${expected_send}" "${cur_send}" || failures=1
  fi

  return "${failures}"
}

verify_one_auth_probe() {
  local name="$1"
  local before="$2"
  local after="$3"
  if [[ -z "${before}" || "${before}" == "000" ]]; then
    # No pre-switch baseline; require strict denial (401/403, or 501 if route absent).
    case "${after}" in
      401|403|501) return 0 ;;
      *) err "gateway route '${name}' did not deny anonymous POST (got ${after})"; return 1 ;;
    esac
  fi
  if [[ "${before}" == "401" || "${before}" == "403" ]]; then
    if [[ "${after}" != "${before}" ]]; then
      err "gateway route '${name}' anonymous denial changed: before=${before}, after=${after}"
      return 1
    fi
    return 0
  fi
  if [[ "${before}" == "501" ]]; then
    # Newly introduced route must deny anonymously with 401 or 403 (or stay 501 if not added).
    case "${after}" in
      401|403|501) return 0 ;;
      *) err "gateway route '${name}' did not deny anonymous POST after upgrade (got ${after})"; return 1 ;;
    esac
  fi
  err "unexpected pre-upgrade auth state for route '${name}': ${before}"
  return 1
}

wait_for_http_200() {
  local url="$1"
  local timeout="${2:-15}"
  local deadline=$((SECONDS + timeout))
  local code="000"
  while [[ ${SECONDS} -lt ${deadline} ]]; do
    code="$(http_status GET "${url}")"
    if [[ "${code}" == "200" ]]; then
      printf '200'
      return 0
    fi
    sleep 0.2
  done
  printf '%s' "${code}"
}

report_active_work() {
  local url="http://127.0.0.1:${CFG_DAEMON_PORT}/api/v1/sessions"
  # Stream curl stdout directly to python3 so large responses never enter argv/env/logs.
  (curl -sS -m 5 "${url}" 2>/dev/null || true) | python3 -c '
import json, sys
url = sys.argv[1]
try:
    raw = sys.stdin.read()
except Exception:
    print("Active work: response could not be parsed")
    raise SystemExit(0)
if not raw:
    print(f"Active work: unable to query {url}")
    raise SystemExit(0)
try:
    data = json.loads(raw)
except Exception:
    print("Active work: response could not be parsed")
    raise SystemExit(0)
items = data if isinstance(data, list) else data.get("sessions") or data.get("items") or []
if not isinstance(items, list):
    print("Active work: unknown format")
    raise SystemExit(0)
active = 0
for item in items:
    if not isinstance(item, dict):
        continue
    status = str(item.get("status", "")).lower()
    if item.get("isTerminated") or status in ("terminated", "done", "archived", "killed", "exited"):
        continue
    active += 1
print(f"Active work: {active} active session(s) out of {len(items)} returned")
' "${url}"
}

derive_github_repo() {
  if [[ -n "${CFG_GITHUB_REPO}" ]]; then
    printf '%s' "${CFG_GITHUB_REPO}"
    return 0
  fi
  local url
  url="$(git -C "${CFG_REPO_DIR}" remote get-url "${CFG_REMOTE}" 2>/dev/null || true)"
  python3 - "${url}" <<'PY'
import re, sys
url = sys.argv[1].strip()
m = re.search(r"github\.com[:/]([^/]+/[^/]+?)(?:\.git)?/?$", url)
if m:
    print(m.group(1))
PY
}

verify_github_ci() {
  local sha="$1"
  local strict="$2" # 1 = fail on missing/pending/failing; 0 = report only
  local repo
  repo="$(derive_github_repo)"
  if [[ -z "${repo}" ]]; then
    if [[ "${strict}" -eq 1 ]]; then
      die "cannot determine GitHub owner/repo for CI check verification (set AO_GITHUB_REPO)"
    fi
    log "CI status: skipped (could not determine owner/repo)"
    return 0
  fi
  if ! command -v gh >/dev/null 2>&1; then
    if [[ "${strict}" -eq 1 ]]; then
      die "gh CLI is required to verify GitHub CI for ${sha}"
    fi
    log "CI status: unavailable (gh CLI not found)"
    return 0
  fi

  # Write paginated gh stdout and stderr to private temp files so large payloads
  # never enter argv/env/logs and stderr stays bounded on error.
  local tmp_base="${RUN_TMP_DIR:-${TMPDIR:-/tmp}}"
  local ci_out_file="" ci_err_file=""
  ci_out_file="$(umask 077 && mktemp "${tmp_base}/ao-deploy-ci-out-XXXXXX")" || {
    if [[ "${strict}" -eq 1 ]]; then
      die "failed to create temp file for GitHub check-runs verification"
    fi
    warn "could not create temp file for GitHub check-runs verification"
    return 0
  }
  GH_CI_OUT_FILE="${ci_out_file}"
  ci_err_file="$(umask 077 && mktemp "${tmp_base}/ao-deploy-ci-err-XXXXXX")" || {
    rm -f "${ci_out_file}"
    GH_CI_OUT_FILE=""
    if [[ "${strict}" -eq 1 ]]; then
      die "failed to create temp file for GitHub check-runs stderr"
    fi
    warn "could not create temp file for GitHub check-runs stderr"
    return 0
  }
  GH_CI_ERR_FILE="${ci_err_file}"

  local rc=0
  gh api "repos/${repo}/commits/${sha}/check-runs" --paginate >"${ci_out_file}" 2>"${ci_err_file}" || rc=$?
  if [[ "${rc}" -ne 0 ]]; then
    local err_msg=""
    err_msg="$(head -c 2048 "${ci_err_file}" 2>/dev/null || true)"
    rm -f "${ci_out_file}" "${ci_err_file}"
    GH_CI_OUT_FILE=""
    GH_CI_ERR_FILE=""
    if [[ "${strict}" -eq 1 ]]; then
      die "failed to query GitHub check-runs for ${repo}@${sha}: ${err_msg:-exit ${rc}}"
    fi
    warn "could not query GitHub check-runs for ${repo}@${sha}: ${err_msg:-exit ${rc}}"
    return 0
  fi

  local parse_rc=0
  python3 - "${CFG_REQUIRED_CHECKS}" "${sha}" "${strict}" 3<"${ci_out_file}" <<'PY' || parse_rc=$?
import json, os, sys

required_csv, sha, strict_s = sys.argv[1:4]
strict = strict_s == "1"
required = [c.strip() for c in required_csv.split(",") if c.strip()]

with os.fdopen(3, encoding="utf-8") as fh:
    raw = fh.read()

# gh api --paginate may concatenate multiple JSON objects.
decoder = json.JSONDecoder()
pos = 0
runs = []
while pos < len(raw):
    while pos < len(raw) and raw[pos].isspace():
        pos += 1
    if pos >= len(raw):
        break
    obj, pos = decoder.raw_decode(raw, pos)
    if isinstance(obj, dict) and isinstance(obj.get("check_runs"), list):
        runs.extend(obj["check_runs"])

by_name = {}
for r in runs:
    name = r.get("name", "")
    # Keep latest run per name by id or started_at.
    prev = by_name.get(name)
    if prev is None or str(r.get("started_at", "")) >= str(prev.get("started_at", "")):
        by_name[name] = r

ok = True
for name in required:
    r = by_name.get(name)
    if r is None:
        print(f"CI check '{name}' for {sha[:12]}: MISSING")
        ok = False
        continue
    status = r.get("status", "")
    conclusion = r.get("conclusion", "")
    if status != "completed":
        print(f"CI check '{name}' for {sha[:12]}: PENDING ({status})")
        ok = False
    elif conclusion != "success":
        print(f"CI check '{name}' for {sha[:12]}: FAILED ({conclusion})")
        ok = False
    else:
        print(f"CI check '{name}' for {sha[:12]}: success")

if not ok and strict:
    raise SystemExit(1)
PY
  rm -f "${ci_out_file}" "${ci_err_file}"
  GH_CI_OUT_FILE=""
  GH_CI_ERR_FILE=""
  return "${parse_rc}"
}

resolve_target_sha() {
  local ref="$1"
  local resolve_ref="${ref}"
  if [[ -z "${ref}" ]]; then
    git -C "${CFG_REPO_DIR}" fetch "${CFG_REMOTE}" "+refs/heads/${CFG_BRANCH}:refs/remotes/${CFG_REMOTE}/${CFG_BRANCH}" >/dev/null
    resolve_ref="FETCH_HEAD"
  elif [[ "${ref}" =~ ^[0-9a-fA-F]{7,40}$ ]]; then
    # Commit SHA: fetch only if not already present locally.
    if ! git -C "${CFG_REPO_DIR}" rev-parse --verify "${ref}^{commit}" >/dev/null 2>&1; then
      git -C "${CFG_REPO_DIR}" fetch "${CFG_REMOTE}" "${ref}" >/dev/null 2>&1 || \
        git -C "${CFG_REPO_DIR}" fetch "${CFG_REMOTE}" >/dev/null 2>&1 || true
    fi
    resolve_ref="${ref}"
  elif [[ "${ref}" == "${CFG_REMOTE}/"* ]]; then
    local branch="${ref#${CFG_REMOTE}/}"
    git -C "${CFG_REPO_DIR}" fetch "${CFG_REMOTE}" "+refs/heads/${branch}:refs/remotes/${CFG_REMOTE}/${branch}" >/dev/null
    resolve_ref="FETCH_HEAD"
  else
    # Explicit branch or tag name: always try refreshing from remote so stale local refs aren't selected.
    if git -C "${CFG_REPO_DIR}" fetch "${CFG_REMOTE}" "+refs/heads/${ref}:refs/remotes/${CFG_REMOTE}/${ref}" >/dev/null 2>&1; then
      resolve_ref="FETCH_HEAD"
    elif git -C "${CFG_REPO_DIR}" fetch "${CFG_REMOTE}" "${ref}" >/dev/null 2>&1; then
      resolve_ref="FETCH_HEAD"
    else
      resolve_ref="${ref}"
    fi
  fi
  local sha
  sha="$(git -C "${CFG_REPO_DIR}" rev-parse --verify "${resolve_ref}^{commit}" 2>/dev/null || true)"
  [[ "${sha}" =~ ^[0-9a-f]{40}$ ]] || die "could not resolve target ref '${ref:-${CFG_REMOTE}/${CFG_BRANCH}}' to an immutable commit SHA"
  printf '%s' "${sha}"
}

validate_gateway_deploy_py_defaults() {
  local expected_root="${HOME}/.local/lib/ao-operator-gateway"
  local actual_root="${CFG_GATEWAY_ROOT%/}"
  local norm_expected="${expected_root%/}"
  if [[ "${actual_root}" != "${norm_expected}" ]]; then
    die "unsupported AO_GATEWAY_ROOT override '${CFG_GATEWAY_ROOT}': operator-gateway/deploy.py only manages '${expected_root}'"
  fi
  if [[ "${CFG_GATEWAY_SERVICE}" != "ao-operator-gateway.service" ]]; then
    die "unsupported AO_GATEWAY_SERVICE override '${CFG_GATEWAY_SERVICE}': operator-gateway/deploy.py only manages 'ao-operator-gateway.service'"
  fi
  if [[ "${CFG_GATEWAY_PORT}" != "3311" ]]; then
    die "unsupported AO_GATEWAY_PORT override '${CFG_GATEWAY_PORT}': operator-gateway/deploy.py only verifies port '3311'"
  fi
}

validate_gateway_first_install_state() {
  local gw_inst_ver="$1"
  [[ "${gw_inst_ver}" == "none" ]] || return 0
  local unit_path="${HOME}/.config/systemd/user/${CFG_GATEWAY_SERVICE}"
  local current_link="${CFG_GATEWAY_ROOT}/current"
  if [[ -e "${current_link}" && ! -L "${current_link}" ]]; then
    die "unmanaged gateway state: non-symlink current path exists at ${current_link}; inspect it before installing"
  fi
  if [[ -L "${unit_path}" || -f "${unit_path}" ]]; then
    die "unmanaged gateway state: persistent unit ${unit_path} exists without a managed current release; inspect it before replacing"
  fi
}

classify_changes() {
  local base_sha="$1"
  local target_sha="$2"
  local gw_installed_ver="$3"
  local gw_target_ver="$4"
  local gw_root="$5"
  local repo_dir="$6"

  python3 - "${base_sha}" "${target_sha}" "${gw_installed_ver}" "${gw_target_ver}" "${gw_root}" "${repo_dir}" <<'PY'
import ast, hashlib, json, pathlib, subprocess, sys

base_sha, target_sha, gw_inst_ver, gw_tgt_ver, gw_root_s, repo_dir = sys.argv[1:7]
gw_root = pathlib.Path(gw_root_s)

def git(*args, check=True, text=True):
    return subprocess.run(
        ["git", "-C", repo_dir, *args],
        check=check,
        capture_output=True,
        text=text,
    )

def read_release_files_from_commit(sha):
    res = git("show", f"{sha}:operator-gateway/package.py", check=False)
    if res.returncode != 0:
        return None
    try:
        tree = ast.parse(res.stdout)
        for node in tree.body:
            if isinstance(node, ast.Assign):
                for target in node.targets:
                    if isinstance(target, ast.Name) and target.id == "RELEASE_FILES":
                        return set(ast.literal_eval(node.value))
    except Exception:
        return None
    return None

release_files = read_release_files_from_commit(target_sha) or {
    "VERSION", "gateway.py", "policy.py", "merge_gate.py",
    "register_gate.py", "send_gate.py", "dag_gate.py", "intake_gate.py", "auto_merge_gate.py", "allowlist.json",
    "ao-operator-gateway.service", "README.md",
}

def compare_gateway_dir(release_dir: pathlib.Path, sha: str):
    if not release_dir.is_dir():
        return "missing", []
    diffs = []
    for name in sorted(release_files):
        local_path = release_dir / name
        tgt = git("show", f"{sha}:operator-gateway/{name}", check=False, text=False)
        if tgt.returncode != 0:
            if local_path.exists():
                diffs.append(name)
            continue
        if not local_path.is_file():
            diffs.append(name)
            continue
        if local_path.read_bytes() != tgt.stdout:
            diffs.append(name)
    # Check extra runtime files installed that aren't in target release_files
    for entry in release_dir.iterdir():
        if entry.name not in release_files:
            diffs.append(entry.name)
    if diffs:
        return "diff", sorted(set(diffs))
    return "match", []

# Compare installed current gateway release directly against target commit.
gw_conflict = False
gw_conflict_reason = ""
gw_change = False
gw_target_exists_match = False
gw_reasons = []

current_dir = gw_root / "current"
if gw_inst_ver == "none" or not current_dir.is_dir():
    existing_tgt_dir = gw_root / "releases" / gw_tgt_ver
    if existing_tgt_dir.exists():
        tstate, tdiffs = compare_gateway_dir(existing_tgt_dir, target_sha)
        if tstate == "diff":
            gw_conflict = True
            gw_conflict_reason = (
                f"gateway version/content conflict: releases/{gw_tgt_ver} already exists "
                f"with different content: {', '.join(tdiffs)}"
            )
        else:
            gw_target_exists_match = True
    if not gw_conflict:
        gw_change = True
        gw_reasons.append("no installed gateway release found")
        if gw_target_exists_match:
            gw_reasons.append(f"existing matching release releases/{gw_tgt_ver} will be reactivated")
else:
    state, diffs = compare_gateway_dir(current_dir, target_sha)
    if gw_inst_ver == gw_tgt_ver:
        if state == "match":
            gw_change = False
            gw_reasons.append(f"installed gateway {gw_inst_ver} matches target content")
        else:
            gw_conflict = True
            gw_conflict_reason = (
                f"gateway version/content conflict: installed and target are both {gw_tgt_ver}, "
                f"but files differ: {', '.join(diffs)}"
            )
    else:
        # Also verify target version directory does not already exist with different content.
        existing_tgt_dir = gw_root / "releases" / gw_tgt_ver
        if existing_tgt_dir.exists():
            tstate, tdiffs = compare_gateway_dir(existing_tgt_dir, target_sha)
            if tstate == "diff":
                gw_conflict = True
                gw_conflict_reason = (
                    f"gateway version/content conflict: releases/{gw_tgt_ver} already exists "
                    f"with different content: {', '.join(tdiffs)}"
                )
            else:
                gw_target_exists_match = True
        if not gw_conflict:
            gw_change = True
            gw_reasons.append(f"gateway version change {gw_inst_ver} -> {gw_tgt_ver}")
            if gw_target_exists_match:
                gw_reasons.append(f"existing matching release releases/{gw_tgt_ver} will be reactivated")
            if diffs:
                gw_reasons.append(f"differing files: {', '.join(diffs[:6])}" + (" ..." if len(diffs) > 6 else ""))

# Inspect changed files between base_sha and target_sha (when base_sha is a valid commit).
daemon_change = False
daemon_reasons = []
migrations = []
migrations_unknown = False
schema_code_changed = False
skipped_files = []
script_self_changed = False
changed_files = []

shared_inputs = {"go.work", "go.work.sum", "backend/go.mod", "backend/go.sum"}

base_valid = False
if base_sha and base_sha != "unknown":
    chk = git("cat-file", "-e", f"{base_sha}^{{commit}}", check=False)
    base_valid = chk.returncode == 0

if not base_valid:
    daemon_change = True
    migrations_unknown = True
    daemon_reasons.append("live daemon revision unknown or not in local git history")
elif base_sha == target_sha:
    daemon_change = False
    daemon_reasons.append(f"live daemon already at {target_sha[:12]}")
else:
    diff_res = git("diff", "--name-only", f"{base_sha}..{target_sha}", check=False)
    if diff_res.returncode != 0:
        daemon_change = True
        migrations_unknown = True
        daemon_reasons.append("could not compute git diff from live daemon revision")
    else:
        changed_files = [ln.strip() for ln in diff_res.stdout.splitlines() if ln.strip()]
        for path in changed_files:
            if path == "scripts/deploy.sh":
                script_self_changed = True
            if path in shared_inputs:
                daemon_change = True
                daemon_reasons.append(f"shared build input changed: {path}")
                continue
            if path.startswith("backend/"):
                if path.endswith("_test.go") or path.endswith(".md"):
                    skipped_files.append(path)
                    continue
                if path.startswith("backend/internal/storage/sqlite/migrations/") and path.endswith(".sql"):
                    migrations.append(path)
                # db.go rewrites schema and migration history at startup.
                if path == "backend/internal/storage/sqlite/db.go":
                    schema_code_changed = True
                daemon_change = True
                if len(daemon_reasons) < 5:
                    daemon_reasons.append(f"backend runtime changed: {path}")
                continue
            if path.startswith("operator-gateway/"):
                rel = path[len("operator-gateway/"):]
                if rel in release_files:
                    # Handled by content comparison above.
                    pass
                else:
                    skipped_files.append(path)
                continue
            skipped_files.append(path)

        if not daemon_change:
            daemon_reasons.append("no backend or shared runtime changes in delta")

result = {
    "daemon_change": daemon_change,
    "daemon_reasons": daemon_reasons,
    "gateway_change": gw_change,
    "gateway_reasons": gw_reasons,
    "gateway_conflict": gw_conflict,
    "gateway_conflict_reason": gw_conflict_reason,
    "gateway_target_exists_match": gw_target_exists_match,
    "migrations": migrations,
    "migrations_unknown": migrations_unknown,
    "db_backup_required": daemon_change and bool(migrations or migrations_unknown or schema_code_changed),
    "changed_files_count": len(changed_files),
    "changed_files_sample": changed_files[:20],
    "skipped_files_count": len(skipped_files),
    "script_self_changed": script_self_changed,
    "base_valid": base_valid,
}
print(json.dumps(result))
PY
}

show_status() {
  local daemon_exe daemon_rev gw_ver
  daemon_exe="$(discover_daemon_exe)"
  daemon_rev="$(discover_daemon_revision "${daemon_exe}")"
  gw_ver="$(discover_gateway_version)"

  log "=== AO Deployment Status ==="
  log "Config:          ${CONFIG_FILE}$([[ -f "${CONFIG_FILE}" ]] && echo "" || echo " (not present, using defaults)")"
  log "Daemon service:  ${CFG_AO_SERVICE} (active: $(daemon_service_active && echo yes || echo no))"
  log "Daemon binary:   ${daemon_exe:-unknown}"
  log "Daemon revision: ${daemon_rev}"
  log "Gateway service: ${CFG_GATEWAY_SERVICE} (active: $(gateway_service_active && echo yes || echo no))"
  log "Gateway root:    ${CFG_GATEWAY_ROOT}"
  log "Gateway version: ${gw_ver}"
  log "State dir:       ${CFG_STATE_DIR}"
  log "Build tmp base:  ${CFG_BUILD_TMP_BASE}"
  log ""
  log "Probes:"
  verify_health_and_auth 1 1 || true
  report_active_work
}

record_history() {
  local json_line="$1"
  (umask 077 && mkdir -p "${CFG_STATE_DIR}") || return 1
  chmod 700 "${CFG_STATE_DIR}" 2>/dev/null || true
  local hist="${CFG_STATE_DIR}/history.jsonl"
  (
    umask 077
    printf '%s\n' "${json_line}" >> "${hist}" || exit 1
    chmod 600 "${hist}" 2>/dev/null || true
  )
}

make_history_json() {
  python3 - "$@" <<'PY'
import json, sys, time
keys = [
    "id", "action", "status",
    "previous_daemon_sha", "target_daemon_sha",
    "previous_gateway_version", "target_gateway_version",
    "daemon_changed", "gateway_changed",
    "backup_dir", "migrations_present", "error",
    "db_backup", "db_backup_schema_version",
]
vals = sys.argv[1:]
obj = {"timestamp": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())}
for k, v in zip(keys, vals):
    if k in ("daemon_changed", "gateway_changed", "migrations_present"):
        obj[k] = (v == "1" or v.lower() == "true")
    else:
        obj[k] = v
print(json.dumps(obj, separators=(",", ":")))
PY
}

prepare_worktree() {
  local sha="$1"
  WORKTREE_DIR="${RUN_TMP_DIR}/worktree"
  git -C "${CFG_REPO_DIR}" worktree add --detach "${WORKTREE_DIR}" "${sha}" >/dev/null
  CREATED_WORKTREE=1
}

build_and_test_daemon() {
  local wt="$1"
  local sha="$2"
  local out_bin="$3"
  local build_date
  build_date="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
  local ldflags="-X github.com/aoagents/agent-orchestrator/backend/internal/cli.Commit=${sha} -X github.com/aoagents/agent-orchestrator/backend/internal/cli.Date=${build_date}"

  log "Running Go tests (umask 022, TMPDIR/GOTMPDIR=${RUN_TMP_DIR})..."
  # shellcheck disable=SC2086
  run_with_build_tmp "go-test" "022" \
    env -C "${wt}/backend" go test ${CFG_GO_TEST_PKGS}

  log "Building AO daemon binary (umask 022, TMPDIR/GOTMPDIR=${RUN_TMP_DIR})..."
  run_with_build_tmp "go-build" "022" \
    env -C "${wt}/backend" go build -buildvcs=true -ldflags "${ldflags}" -o "${out_bin}" ./cmd/ao

  chmod 755 "${out_bin}"
  log "Built daemon binary: ${out_bin}"
}

test_and_package_gateway() {
  local wt="$1"
  local out_dir="$2"
  local gw_ver="$3"

  log "Running operator-gateway unit tests (TMPDIR/GOTMPDIR=${RUN_TMP_DIR})..."
  run_with_build_tmp "gateway-test" "022" \
    env -C "${wt}" PYTHONDONTWRITEBYTECODE=1 python3 -m unittest discover -s operator-gateway/tests -v

  log "Packaging operator-gateway ${gw_ver}..."
  mkdir -p "${out_dir}"
  run_with_build_tmp "gateway-package" "022" \
    python3 "${wt}/operator-gateway/package.py" "${out_dir}"

  local archive="${out_dir}/ao-operator-gateway-${gw_ver}.tar.gz"
  local sha_file="${archive}.sha256"
  [[ -f "${archive}" && -f "${sha_file}" ]] || die "expected packaged archive not found: ${archive}"

  run_with_build_tmp "gateway-sha256" "022" \
    env -C "${out_dir}" sha256sum -c "$(basename "${sha_file}")"

  log "Packaged and verified: ${archive}"
}

# Print the data dir of the database the daemon actually uses. Guessing would
# back up the wrong file, so fail when it cannot be established.
resolve_data_dir() {
  local pid="" live="" environ
  pid="$(systemctl --user show --property=MainPID --value "${CFG_AO_SERVICE}" 2>/dev/null || true)"
  if [[ "${pid}" =~ ^[1-9][0-9]*$ && -r "/proc/${pid}/environ" ]]; then
    environ="$(tr '\0' '\n' < "/proc/${pid}/environ" 2>/dev/null || true)"
    live="$(sed -n 's/^AO_DATA_DIR=//p' <<<"${environ}" | head -n1)"
    if [[ -z "${live}" && -n "${environ}" ]]; then
      live="$(sed -n 's/^HOME=//p' <<<"${environ}" | head -n1)"
      live="${live:+${live}/.ao/data}"
    fi
  fi
  if [[ -n "${live}" && -n "${CFG_DATA_DIR}" && ! "${live}" -ef "${CFG_DATA_DIR}" ]]; then
    err "AO_DEPLOY_DATA_DIR (${CFG_DATA_DIR}) is not the running daemon's data dir (${live})"
    return 1
  fi
  local dir="${live:-${CFG_DATA_DIR}}"
  if [[ "${dir}" != /* ]]; then
    err "cannot determine the daemon data dir from ${CFG_AO_SERVICE}; set AO_DEPLOY_DATA_DIR to an absolute path"
    return 1
  fi
  printf '%s' "${dir}"
}

# Fail unless ao.db can be backed up: a usable SQLite library, the database
# itself, and room for the copy plus the reserve. Changes nothing.
db_backup_preflight() {
  local data_dir
  data_dir="$(resolve_data_dir)" || die "refusing to switch without a database backup"
  python3 -I -c 'import sqlite3; sqlite3.Connection.backup' 2>/dev/null ||
    die "python3 has no usable sqlite3 module; refusing to switch without a database backup"
  [[ -f "${data_dir}/ao.db" ]] ||
    die "database not found at ${data_dir}/ao.db; refusing to switch without a database backup"
  [[ "${CFG_DB_BACKUP_RESERVE_BYTES}" =~ ^[0-9]+$ ]] ||
    die "AO_DEPLOY_DB_BACKUP_RESERVE_BYTES must be a number of bytes"
  python3 -I - "${data_dir}/ao.db" "${CFG_STATE_DIR}" "${CFG_DB_BACKUP_RESERVE_BYTES}" <<'PY' ||
import os, shutil, sys
db, state_dir, reserve = sys.argv[1], sys.argv[2], int(sys.argv[3])
size = sum(os.path.getsize(p) for p in (db, db + "-wal") if os.path.exists(p))
free = shutil.disk_usage(state_dir).free
print(f"DB backup space: need {size + reserve} bytes (database {size} + reserve {reserve}), free {free}")
if free < size + reserve:
    raise SystemExit(1)
PY
    die "not enough free space under ${CFG_STATE_DIR} for a database backup; refusing to switch"
}

remove_partial_db_backup() {
  local dir="$1"
  rm -f -- "${dir}/ao.db.partial" "${dir}/ao.db.partial-journal" \
    "${dir}/ao.db.partial-wal" "${dir}/ao.db.partial-shm" 2>/dev/null || true
  # Written before ao.db gets its final name; without it they describe nothing.
  [[ -e "${dir}/ao.db" ]] ||
    rm -f -- "${dir}/ao.db.sha256" "${dir}/manifest.json" 2>/dev/null || true
  rmdir -- "${dir}" 2>/dev/null || true
}

# Take a consistent online backup of ao.db into <state>/db-backups/<tx-id>/ and
# verify it. Renaming ao.db.partial to ao.db is the last step, so any earlier
# failure leaves a partial that is cleaned up, and only a directory with both
# ao.db and manifest.json holds a verified backup. Sets DB_BACKUP_PATH and DB_BACKUP_SCHEMA.
create_db_backup() {
  local tx_id="$1" from_sha="$2" target_sha="$3"
  local root="${CFG_STATE_DIR}/db-backups"
  local stale
  # We hold the deploy lock, so any partial file is left over from a dead run.
  for stale in "${root}"/tx-*; do
    [[ -d "${stale}" && ! -L "${stale}" && -e "${stale}/ao.db.partial" ]] && remove_partial_db_backup "${stale}"
  done

  db_backup_preflight
  local data_dir
  data_dir="$(resolve_data_dir)" || die "refusing to switch without a database backup"

  local dir="${root}/${tx_id}"
  (umask 077 && mkdir -p "${dir}") || die "failed to create ${dir}; refusing to switch"
  chmod 700 "${root}" "${dir}" || die "failed to protect ${dir}; refusing to switch"
  DB_BACKUP_PARTIAL_DIR="${dir}"

  log "Backing up ${data_dir}/ao.db and running integrity_check (this can take several minutes)..."
  DB_BACKUP_SCHEMA="$(umask 077 && python3 -I - "${data_dir}/ao.db" "${dir}" "${tx_id}" "${from_sha}" "${target_sha}" <<'PY'
import hashlib, json, os, pathlib, sqlite3, sys, time
source, out_dir, tx_id, from_sha, target_sha = sys.argv[1:6]
out = pathlib.Path(out_dir)
partial = out / "ao.db.partial"

def read_only(path):
    return sqlite3.connect(pathlib.Path(path).resolve().as_uri() + "?mode=ro", uri=True, timeout=60)

def applied_versions(conn):
    return sorted(r[0] for r in conn.execute("SELECT version_id FROM goose_db_version WHERE is_applied = 1"))

src = read_only(source)
dst = sqlite3.connect(partial)
# One step: a single read snapshot that concurrent WAL writers cannot restart.
src.backup(dst, pages=-1)
# A self-contained file: restoring must not depend on sidecar files.
dst.execute("PRAGMA journal_mode=DELETE").fetchall()
dst.close()

check = read_only(partial)
problems = [r[0] for r in check.execute("PRAGMA integrity_check")]
if problems != ["ok"]:
    sys.exit("integrity_check failed: " + "; ".join(problems[:5]))
versions = applied_versions(check)
check.close()
live = applied_versions(src)
src.close()
if not versions or versions != live:
    sys.exit("backup schema versions do not match the live database")

digest = hashlib.sha256()
with open(partial, "rb") as fh:
    for chunk in iter(lambda: fh.read(1 << 20), b""):
        digest.update(chunk)
    os.fsync(fh.fileno())

def write_durably(name, text):
    with open(out / name, "w") as fh:
        fh.write(text)
        fh.flush()
        os.fsync(fh.fileno())

write_durably("ao.db.sha256", f"{digest.hexdigest()}  ao.db\n")
manifest = {
    "id": tx_id,
    "created": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
    "source": source,
    "daemon_sha": from_sha,
    "target_daemon_sha": target_sha,
    "schema_version": max(versions),
    "bytes": partial.stat().st_size,
    "integrity_check": "ok",
}
write_durably("manifest.json", json.dumps(manifest, indent=2) + "\n")
os.rename(partial, out / "ao.db")
fd = os.open(out, os.O_RDONLY)
os.fsync(fd)
os.close(fd)
print(max(versions))
PY
)" || die "database backup or verification failed; refusing to switch"
  DB_BACKUP_PARTIAL_DIR=""
  DB_BACKUP_PATH="${dir}/ao.db"
  log "Verified database backup: ${DB_BACKUP_PATH} (daemon ${from_sha}, schema ${DB_BACKUP_SCHEMA})"
  prune_db_backups "${tx_id}"
}

# Keep the newest DB_BACKUP_KEEP verified backups, always including the one just
# made. Directories without a manifest are not backups and are not counted.
# Only the files this script writes are removed.
prune_db_backups() {
  local current="$1"
  local root="${CFG_STATE_DIR}/db-backups"
  local dir kept=1
  local -a dirs=("${root}"/tx-*)
  local i
  # Names start with a UTC timestamp, so reverse glob order is newest first.
  for ((i = ${#dirs[@]} - 1; i >= 0; i--)); do
    dir="${dirs[i]}"
    [[ -d "${dir}" && ! -L "${dir}" && "${dir##*/}" != "${current}" ]] || continue
    [[ -f "${dir}/manifest.json" && -f "${dir}/ao.db" ]] || continue
    if [[ "${kept}" -lt "${DB_BACKUP_KEEP}" ]]; then
      kept=$((kept + 1))
      continue
    fi
    log "Removing old database backup: ${dir}"
    rm -f -- "${dir}/manifest.json" "${dir}/ao.db" "${dir}/ao.db.sha256" ||
      warn "could not remove old database backup: ${dir}"
    rmdir -- "${dir}" 2>/dev/null || warn "kept ${dir}: it holds files this script did not create"
  done
}

install_daemon_binary() {
  local src="$1"
  local dst="$2"
  local dst_dir
  dst_dir="$(dirname "${dst}")"
  mkdir -p "${dst_dir}"
  local tmp="${dst}.new.$$"
  cp "${src}" "${tmp}"
  chmod 755 "${tmp}"
  mv -f "${tmp}" "${dst}"
}

restart_daemon_service() {
  systemctl --user restart "${CFG_AO_SERVICE}"
}

restore_daemon() {
  local backup_bin="$1"
  log "Restoring previous daemon binary from ${backup_bin}..."
  if [[ ! -f "${backup_bin}" ]]; then
    err "daemon backup binary missing: ${backup_bin}"
    return 1
  fi
  install_daemon_binary "${backup_bin}" "${CFG_AO_BIN}" || return 1
  restart_daemon_service || return 1
  local dh dr
  dh="$(wait_for_http_200 "http://127.0.0.1:${CFG_DAEMON_PORT}/healthz" 15)"
  dr="$(wait_for_http_200 "http://127.0.0.1:${CFG_DAEMON_PORT}/readyz" 15)"
  [[ "${dh}" == "200" && "${dr}" == "200" ]] || {
    err "restored daemon did not pass health/readiness (healthz=${dh}, readyz=${dr})"
    return 1
  }
  return 0
}

restore_gateway() {
  local prev_ver="$1"
  local deploy_py="$2"
  if [[ "${prev_ver}" == "none" || -z "${prev_ver}" ]]; then
    log "Deactivating first-time operator-gateway install (no previous release)..."
    local unit_path="${HOME}/.config/systemd/user/${CFG_GATEWAY_SERVICE}"
    local current_link="${CFG_GATEWAY_ROOT}/current"
    local fail=0
    if command -v systemctl >/dev/null 2>&1; then
      systemctl --user disable --now "${CFG_GATEWAY_SERVICE}" >/dev/null 2>&1 || true
      if gateway_service_active; then
        err "first-time gateway service ${CFG_GATEWAY_SERVICE} is still active after disable --now"
        fail=1
      fi
    fi
    if [[ -L "${current_link}" ]]; then
      rm -f "${current_link}" || fail=1
    elif [[ -e "${current_link}" ]]; then
      err "refusing to remove non-symlink gateway current path: ${current_link}"
      fail=1
    fi
    if [[ -f "${unit_path}" && ! -L "${unit_path}" ]]; then
      rm -f "${unit_path}" || fail=1
    fi
    if command -v systemctl >/dev/null 2>&1; then
      systemctl --user daemon-reload >/dev/null 2>&1 || fail=1
    fi
    return "${fail}"
  fi
  log "Rolling back operator-gateway to ${prev_ver} via deploy.py..."
  python3 "${deploy_py}" rollback "${prev_ver}" || return 1
  return 0
}

run_rollback() {
  acquire_lock
  local hist="${CFG_STATE_DIR}/history.jsonl"
  [[ -f "${hist}" ]] || die "no deployment history found at ${hist}"

  local entry
  entry="$(python3 - "${hist}" <<'PY'
import json, sys
path = sys.argv[1]
last = None
with open(path, encoding="utf-8") as fh:
    for line in fh:
        line = line.strip()
        if not line:
            continue
        try:
            obj = json.loads(line)
        except Exception:
            continue
        if (
            obj.get("action") == "apply"
            and obj.get("status") == "success"
            and (obj.get("daemon_changed") or obj.get("gateway_changed"))
        ):
            last = obj
if last is None:
    raise SystemExit(1)
print(json.dumps(last))
PY
)" || die "no successful non-noop apply transition found in ${hist}"

  local tx_id prev_d tgt_d prev_g tgt_g d_chg g_chg backup_dir mig_present
  read -r tx_id prev_d tgt_d prev_g tgt_g d_chg g_chg backup_dir mig_present < <(
    python3 - 3<<<"${entry}" <<'PY'
import json, os, sys
with os.fdopen(3, encoding="utf-8") as fh:
    o = json.load(fh)
def b(v): return "1" if v else "0"
print(
    o.get("id", ""),
    o.get("previous_daemon_sha", "unknown"),
    o.get("target_daemon_sha", "unknown"),
    o.get("previous_gateway_version", "none"),
    o.get("target_gateway_version", "none"),
    b(o.get("daemon_changed")),
    b(o.get("gateway_changed")),
    o.get("backup_dir", ""),
    b(o.get("migrations_present")),
)
PY
  )

  log "=== Rolling back transition ${tx_id} ==="
  log "Daemon:  ${tgt_d} -> ${prev_d} (affected: $([[ "${d_chg}" == "1" ]] && echo yes || echo no))"
  log "Gateway: ${tgt_g} -> ${prev_g} (affected: $([[ "${g_chg}" == "1" ]] && echo yes || echo no))"
  log "Backup:  ${backup_dir:-none}"

  local db_backup
  db_backup="$(python3 -c 'import json,sys; print(json.load(sys.stdin).get("db_backup", ""))' <<<"${entry}")"
  [[ -z "${db_backup}" ]] || log "DB backup: ${db_backup} (never restored automatically)"

  if [[ "${mig_present}" == "1" && "${ALLOW_MIGRATION_ROLLBACK}" -ne 1 ]]; then
    die "transition ${tx_id} included or could not rule out SQLite migrations; automatic rollback is blocked for DB safety. Inspect DB backup/schema first, or pass --allow-migration-rollback if safe."
  fi

  if [[ "${g_chg}" == "1" ]]; then
    validate_gateway_deploy_py_defaults
  fi

  local pre_merge="" pre_reg="" pre_send=""
  if [[ "${g_chg}" == "1" ]]; then
    read -r pre_merge pre_reg pre_send < <(probe_auth_matrix)
  fi

  local rb_ok=1
  local rb_err=""

  APPLY_IN_PROGRESS=1

  # Reverse order: gateway first, then daemon.
  if [[ "${g_chg}" == "1" ]]; then
    if ! restore_gateway "${prev_g}" "${CFG_REPO_DIR}/operator-gateway/deploy.py"; then
      rb_ok=0
      rb_err="gateway rollback to ${prev_g} failed"
    fi
  fi

  if [[ "${d_chg}" == "1" ]]; then
    if ! restore_daemon "${backup_dir}/ao.prev"; then
      rb_ok=0
      rb_err="${rb_err:+${rb_err}; }daemon rollback to ${prev_d} failed"
    fi
  fi

  if [[ "${rb_ok}" -eq 1 ]]; then
    local verify_gw="${g_chg}"
    [[ "${g_chg}" == "1" && ( "${prev_g}" == "none" || -z "${prev_g}" ) ]] && verify_gw="0"
    if [[ "${d_chg}" == "1" || "${verify_gw}" == "1" ]]; then
      if ! verify_health_and_auth "${d_chg}" "${verify_gw}" "" "" ""; then
        rb_ok=0
        rb_err="post-rollback health/auth verification failed"
      fi
    fi
    if [[ "${g_chg}" == "1" && "${verify_gw}" == "0" ]] && gateway_service_active; then
      rb_ok=0
      rb_err="${rb_err:+${rb_err}; }first-time gateway still active after rollback"
    fi
  fi

  local rb_id rb_note=""
  [[ -n "${PENDING_SIGNAL}" ]] && rb_note="completed after deferred SIG${PENDING_SIGNAL}"
  rb_id="rb-$(date -u +%Y%m%dT%H%M%SZ)-$$"
  if [[ "${rb_ok}" -eq 1 ]]; then
    record_history "$(make_history_json "${rb_id}" "rollback" "success" \
      "${tgt_d}" "${prev_d}" "${tgt_g}" "${prev_g}" \
      "${d_chg}" "${g_chg}" "${backup_dir}" "${mig_present}" "${rb_note}")"
    APPLY_IN_PROGRESS=0
    log "Rollback succeeded."
    if [[ -n "${PENDING_SIGNAL}" ]]; then
      warn "exiting after completing deferred SIG${PENDING_SIGNAL} rollback"
      exit 1
    fi
  else
    record_history "$(make_history_json "${rb_id}" "rollback" "rollback_failed" \
      "${tgt_d}" "${prev_d}" "${tgt_g}" "${prev_g}" \
      "${d_chg}" "${g_chg}" "${backup_dir}" "${mig_present}" "${rb_err}${rb_note:+; ${rb_note}}")"
    APPLY_IN_PROGRESS=0
    die "rollback FAILED: ${rb_err}"
  fi
}

run_plan_check_or_apply() {
  local mode="$1" # plan | check | apply
  local need_lock=0
  [[ "${mode}" == "check" || "${mode}" == "apply" ]] && need_lock=1
  [[ "${need_lock}" -eq 1 ]] && acquire_lock

  local target_sha
  target_sha="$(resolve_target_sha "${TARGET_REF}")"

  local daemon_exe daemon_rev gw_inst_ver gw_tgt_ver
  daemon_exe="$(discover_daemon_exe)"
  daemon_rev="$(discover_daemon_revision "${daemon_exe}")"
  gw_inst_ver="$(discover_gateway_version)"
  gw_tgt_ver="$(git -C "${CFG_REPO_DIR}" show "${target_sha}:operator-gateway/VERSION" 2>/dev/null | tr -d '[:space:]' || true)"
  [[ -n "${gw_tgt_ver}" ]] || gw_tgt_ver="unknown"

  local cls_json
  cls_json="$(classify_changes "${daemon_rev}" "${target_sha}" "${gw_inst_ver}" "${gw_tgt_ver}" "${CFG_GATEWAY_ROOT}" "${CFG_REPO_DIR}")"

  local daemon_change gw_change gw_conflict gw_conflict_reason gw_target_exists_match mig_count mig_unknown script_self_chg db_backup_required
  read -r daemon_change gw_change gw_conflict gw_target_exists_match mig_count mig_unknown script_self_chg db_backup_required < <(
    python3 - 3<<<"${cls_json}" <<'PY'
import json, os, sys
with os.fdopen(3, encoding="utf-8") as fh:
    c = json.load(fh)
def b(v): return "1" if v else "0"
print(
    b(c["daemon_change"]),
    b(c["gateway_change"]),
    b(c["gateway_conflict"]),
    b(c.get("gateway_target_exists_match", False)),
    len(c["migrations"]),
    b(c.get("migrations_unknown", False)),
    b(c["script_self_changed"]),
    b(c["db_backup_required"]),
)
PY
  )

  log "=== AO Deploy (${mode}) ==="
  log "Target ref:      ${TARGET_REF:-${CFG_REMOTE}/${CFG_BRANCH}}"
  log "Target SHA:      ${target_sha}"
  log "Daemon current:  ${daemon_rev}"
  log "Daemon target:   ${target_sha}"
  log "Gateway current: ${gw_inst_ver}"
  log "Gateway target:  ${gw_tgt_ver}"
  log ""

  python3 - 3<<<"${cls_json}" <<'PY'
import json, os, sys
with os.fdopen(3, encoding="utf-8") as fh:
    c = json.load(fh)
print(f"Delta files:     {c['changed_files_count']} total, {c['skipped_files_count']} skipped non-runtime")
for f in c["changed_files_sample"]:
    print(f"  - {f}")
if c["changed_files_count"] > len(c["changed_files_sample"]):
    print(f"  ... ({c['changed_files_count'] - len(c['changed_files_sample'])} more)")
print("")
print(f"Planned daemon action:  {'REBUILD & RESTART' if c['daemon_change'] else 'SKIP'}")
for r in c["daemon_reasons"]:
    print(f"  - {r}")
print(f"Database backup:        {'REQUIRED before switching' if c['db_backup_required'] else 'SKIP (no schema change)'}")
print(f"Planned gateway action: {'TEST, PACKAGE & UPGRADE' if c['gateway_change'] else 'SKIP'}")
for r in c["gateway_reasons"]:
    print(f"  - {r}")
if c["gateway_conflict"]:
    print(f"CONFLICT: {c['gateway_conflict_reason']}")
if c["migrations"]:
    print("WARNING: SQLite migration(s) detected in delta (rollback unsafe without DB recovery):")
    for m in c["migrations"]:
        print(f"  - {m}")
elif c.get("migrations_unknown"):
    print("WARNING: Prior daemon revision is unknown or unreadable; migration status cannot be verified (rollback will be blocked for DB safety).")
if c["script_self_changed"]:
    print("NOTE: scripts/deploy.sh changed in target commit; update your local checkout to use the new script.")
PY

  log ""
  report_active_work

  if [[ "${gw_conflict}" -eq 1 ]]; then
    gw_conflict_reason="$(python3 -c 'import json,sys; print(json.load(sys.stdin)["gateway_conflict_reason"])' <<< "${cls_json}")"
    die "${gw_conflict_reason}"
  fi

  if [[ "${mode}" == "apply" && "${gw_change}" -eq 1 ]]; then
    validate_gateway_deploy_py_defaults
    validate_gateway_first_install_state "${gw_inst_ver}"
  fi

  local ci_strict=0
  [[ "${mode}" == "apply" ]] && ci_strict=1
  verify_github_ci "${target_sha}" "${ci_strict}"

  if [[ "${mode}" == "plan" ]]; then
    log "Plan complete. No build, test, or service changes performed."
    return 0
  fi

  # Handle no-op before creating build temp dir or switching services.
  if [[ "${daemon_change}" -eq 0 && "${gw_change}" -eq 0 ]]; then
    log "No runtime changes required (no-op)."
    if [[ "${mode}" == "apply" ]]; then
      local noop_id
      noop_id="noop-$(date -u +%Y%m%dT%H%M%SZ)-$$"
      record_history "$(make_history_json "${noop_id}" "apply" "noop" \
        "${daemon_rev}" "${target_sha}" "${gw_inst_ver}" "${gw_tgt_ver}" \
        "0" "0" "" "0" "")"
    fi
    return 0
  fi

  # Fail before a long build when the backup taken later could not succeed.
  if [[ "${mode}" == "apply" && "${db_backup_required}" -eq 1 ]]; then
    db_backup_preflight
  fi

  # Setup private disk-backed temp dir for both --check and --apply.
  setup_build_tmp
  prepare_worktree "${target_sha}"

  local staged_ao="${RUN_TMP_DIR}/ao"
  local staged_gw_dir="${RUN_TMP_DIR}/gw-dist"

  if [[ "${daemon_change}" -eq 1 ]]; then
    build_and_test_daemon "${WORKTREE_DIR}" "${target_sha}" "${staged_ao}"
  fi
  if [[ "${gw_change}" -eq 1 ]]; then
    test_and_package_gateway "${WORKTREE_DIR}" "${staged_gw_dir}" "${gw_tgt_ver}"
  fi

  if [[ "${mode}" == "check" ]]; then
    log "Check complete. All build/test/package checks passed; no services were switched."
    return 0
  fi

  # --- APPLY ---
  local tx_id backup_dir pre_merge="" pre_reg="" pre_send=""
  tx_id="tx-$(date -u +%Y%m%dT%H%M%SZ)-$$"
  backup_dir="${CFG_STATE_DIR}/backups/${tx_id}"
  (umask 077 && mkdir -p "${backup_dir}")
  chmod 700 "${backup_dir}" 2>/dev/null || true

  if [[ "${daemon_change}" -eq 1 ]]; then
    local backup_src=""
    if [[ -n "${daemon_exe}" && -f "${daemon_exe}" ]]; then
      backup_src="${daemon_exe}"
    elif [[ -f "${CFG_AO_BIN}" ]]; then
      backup_src="${CFG_AO_BIN}"
    else
      die "cannot back up existing daemon binary: neither '${daemon_exe:-<none>}' nor '${CFG_AO_BIN}' exists; refusing to switch without a rollback backup"
    fi
    (
      umask 077
      cp "${backup_src}" "${backup_dir}/ao.prev"
      chmod 600 "${backup_dir}/ao.prev"
      (cd "${backup_dir}" && sha256sum ao.prev > ao.prev.sha256)
      (cd "${backup_dir}" && sha256sum -c ao.prev.sha256 >/dev/null)
    ) || die "failed to create and verify daemon backup at ${backup_dir}/ao.prev; refusing to switch"
    log "Backed up and verified previous daemon binary at ${backup_dir}/ao.prev"
  fi

  # Before any service is stopped or replaced.
  DB_BACKUP_PATH=""
  DB_BACKUP_SCHEMA=""
  if [[ "${db_backup_required}" -eq 1 ]]; then
    create_db_backup "${tx_id}" "${daemon_rev}" "${target_sha}"
  fi

  if [[ "${gw_change}" -eq 1 ]]; then
    read -r pre_merge pre_reg pre_send < <(probe_auth_matrix)
    log "Captured pre-upgrade gateway anonymous denial: merge=${pre_merge}, register=${pre_reg}, send=${pre_send}"
  fi

  local daemon_switched=0
  local gw_switched=0
  local switch_err=""
  local mig_flag=0
  [[ "${mig_count}" -gt 0 || "${mig_unknown}" -eq 1 ]] && mig_flag=1

  APPLY_IN_PROGRESS=1

  # Switch daemon FIRST on combined upgrades.
  if [[ "${daemon_change}" -eq 1 ]]; then
    log "Activating new AO daemon (${target_sha})..."
    if ! install_daemon_binary "${staged_ao}" "${CFG_AO_BIN}"; then
      switch_err="failed to install daemon binary to ${CFG_AO_BIN}"
    else
      # Binary is now replaced on disk; mark switched so restart failure restores the backup.
      daemon_switched=1
      if ! restart_daemon_service; then
        switch_err="failed to restart ${CFG_AO_SERVICE}"
      fi
    fi
  fi

  if [[ -z "${switch_err}" && -n "${PENDING_SIGNAL}" ]]; then
    switch_err="interrupted by SIG${PENDING_SIGNAL} before gateway activation"
  fi

  # Switch gateway SECOND via existing operator-gateway/deploy.py.
  if [[ -z "${switch_err}" && "${gw_change}" -eq 1 ]]; then
    # deploy.py install/rollback may fail after partially activating if its internal restore also fails;
    # mark switched before invoking so outer rollback always attempts restoration and verification.
    gw_switched=1
    if [[ "${gw_target_exists_match}" -eq 1 ]]; then
      # releases/<target> already exists with identical content (e.g. reapplying after --rollback);
      # deploy.py install rejects existing destinations, so reactivate via deploy.py rollback.
      log "Reusing validated existing release operator-gateway ${gw_tgt_ver} via deploy.py rollback..."
      if ! python3 "${WORKTREE_DIR}/operator-gateway/deploy.py" rollback "${gw_tgt_ver}"; then
        switch_err="operator-gateway/deploy.py rollback (reactivate) failed for ${gw_tgt_ver}"
      fi
    else
      local archive="${staged_gw_dir}/ao-operator-gateway-${gw_tgt_ver}.tar.gz"
      log "Activating operator-gateway ${gw_tgt_ver} via deploy.py..."
      if ! python3 "${WORKTREE_DIR}/operator-gateway/deploy.py" install "${archive}"; then
        switch_err="operator-gateway/deploy.py install failed for ${gw_tgt_ver}"
      fi
    fi
  fi

  if [[ -z "${switch_err}" && -n "${PENDING_SIGNAL}" ]]; then
    switch_err="interrupted by SIG${PENDING_SIGNAL} before verification"
  fi

  # Post-activation verification.
  if [[ -z "${switch_err}" ]]; then
    log "Verifying post-activation health, readiness, identity, and anonymous write denials..."
    if ! verify_health_and_auth "${daemon_change}" "${gw_change}" "${pre_merge}" "${pre_reg}" "${pre_send}"; then
      switch_err="post-activation verification failed"
    fi
  fi

  if [[ -z "${switch_err}" && -n "${PENDING_SIGNAL}" ]]; then
    switch_err="interrupted by SIG${PENDING_SIGNAL} before commit"
  fi

  if [[ -z "${switch_err}" ]]; then
    if ! record_history "$(make_history_json "${tx_id}" "apply" "success" \
      "${daemon_rev}" "${target_sha}" "${gw_inst_ver}" "${gw_tgt_ver}" \
      "${daemon_change}" "${gw_change}" "${backup_dir}" "${mig_flag}" "" \
      "${DB_BACKUP_PATH}" "${DB_BACKUP_SCHEMA}")"; then
      switch_err="failed to record apply success in ${CFG_STATE_DIR}/history.jsonl"
    else
      APPLY_IN_PROGRESS=0
      log ""
      log "Apply succeeded (${tx_id})."
      log "Recovery command: ${SCRIPT_DIR}/deploy.sh --rollback"
      return 0
    fi
  fi

  # --- AUTOMATIC ROLLBACK (reverse order: gateway first, then daemon) ---
  err "Activation failed: ${switch_err}"
  err "Initiating automatic rollback of affected components in reverse order..."
  local rb_ok=1
  local rb_err=""

  if [[ "${gw_switched}" -eq 1 ]]; then
    if ! restore_gateway "${gw_inst_ver}" "${WORKTREE_DIR}/operator-gateway/deploy.py"; then
      rb_ok=0
      rb_err="gateway rollback to ${gw_inst_ver} failed"
    fi
  fi

  if [[ "${daemon_switched}" -eq 1 ]]; then
    if ! restore_daemon "${backup_dir}/ao.prev"; then
      rb_ok=0
      rb_err="${rb_err:+${rb_err}; }daemon rollback to ${daemon_rev} failed"
    fi
  fi

  if [[ "${rb_ok}" -eq 1 && ( "${gw_switched}" -eq 1 || "${daemon_switched}" -eq 1 ) ]]; then
    local verify_gw="${gw_switched}"
    [[ "${gw_switched}" -eq 1 && ( "${gw_inst_ver}" == "none" || -z "${gw_inst_ver}" ) ]] && verify_gw="0"
    if [[ "${daemon_switched}" -eq 1 || "${verify_gw}" == "1" ]]; then
      if ! verify_health_and_auth "${daemon_switched}" "${verify_gw}" "${pre_merge}" "${pre_reg}" "${pre_send}"; then
        rb_ok=0
        rb_err="post-rollback verification failed"
      fi
    fi
    if [[ "${gw_switched}" -eq 1 && "${verify_gw}" == "0" ]] && gateway_service_active; then
      rb_ok=0
      rb_err="${rb_err:+${rb_err}; }first-time gateway still active after rollback"
    fi
  fi

  if [[ "${rb_ok}" -eq 1 ]]; then
    record_history "$(make_history_json "${tx_id}" "apply" "rolled_back" \
      "${daemon_rev}" "${target_sha}" "${gw_inst_ver}" "${gw_tgt_ver}" \
      "${daemon_change}" "${gw_change}" "${backup_dir}" "${mig_flag}" "${switch_err}" \
      "${DB_BACKUP_PATH}" "${DB_BACKUP_SCHEMA}")" \
      || warn "failed to record rolled_back status in ${CFG_STATE_DIR}/history.jsonl"
    err "Automatic rollback completed and health rechecked."
  else
    record_history "$(make_history_json "${tx_id}" "apply" "rollback_failed" \
      "${daemon_rev}" "${target_sha}" "${gw_inst_ver}" "${gw_tgt_ver}" \
      "${daemon_change}" "${gw_change}" "${backup_dir}" "${mig_flag}" "${switch_err}; rollback: ${rb_err}" \
      "${DB_BACKUP_PATH}" "${DB_BACKUP_SCHEMA}")" \
      || warn "failed to record rollback_failed status in ${CFG_STATE_DIR}/history.jsonl"
    err "CRITICAL: automatic rollback FAILED: ${rb_err}"
    err "Manual recovery backup: ${backup_dir}"
    [[ -z "${DB_BACKUP_PATH}" ]] || err "Database backup (restore is manual): ${DB_BACKUP_PATH}"
  fi
  APPLY_IN_PROGRESS=0
  exit 1
}

main() {
  parse_args "$@"
  load_config_file "${CONFIG_FILE}"
  apply_env_overrides

  case "${MODE}" in
    status) show_status ;;
    plan|check|apply) run_plan_check_or_apply "${MODE}" ;;
    rollback) run_rollback ;;
    *) die_usage "unsupported mode: ${MODE}" ;;
  esac
}

main "$@"
