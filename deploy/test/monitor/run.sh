#!/usr/bin/env bash
set -euo pipefail
umask 077
cd "$(dirname "$0")/../../.."
suite=deploy/test/monitor
web=services/panel/web
case "${1:-}" in
  acceptance|load) ;;
  *) exit 2 ;;
esac
unset LAB_VM_RESERVE LAB_VL_RESERVE SYLPH_TEST_DB COMPOSE_PROFILES COMPOSE_ENV_FILES
export COMPOSE_DISABLE_ENV_FILE=1
endpoint=$(docker context inspect --format '{{.Endpoints.docker.Host}}')
if [[ $endpoint != unix:///* || ${DOCKER_HOST:-$endpoint} != unix:///* ]]; then
  echo 'Monitoring tests require a local Docker Engine.' >&2
  exit 2
fi
LAB_PROJECT=sylph-monitor-$(openssl rand -hex 12)
LAB_PASSWORD=$(openssl rand -hex 24)
export LAB_PROJECT LAB_PASSWORD
compose=(docker compose -p "$LAB_PROJECT" -f "$suite/compose.yml")
existing=$("${compose[@]}" ps -aq)
test -z "$existing"
base=${TMPDIR:-/tmp}
timeout=25m
if [[ $1 == load ]]; then
  base="$HOME/.cache"
  timeout=40m
  mkdir -p "$base"
fi
LAB_DIR=$(mktemp -d "$base/$LAB_PROJECT.XXXXXX")
export LAB_DIR
cleanup() {
  rm -rf -- "$LAB_DIR"
  "${compose[@]}" down -v
}
trap cleanup EXIT
trap 'exit 130' INT TERM
printf '%s' "$LAB_PROJECT" > "$LAB_DIR/project"
go build -o "$LAB_DIR/core" ./services/core/cmd/core
go build -o "$LAB_DIR/monitor" ./services/monitor/cmd/monitor
if [[ $1 == acceptance ]]; then
  go build -overlay="$suite/testdata/browser.json" -o "$LAB_DIR/browser/monitor" ./services/monitor/cmd/monitor
  (cd "$web" && node_modules/.bin/vite build)
  go build -o "$LAB_DIR/panel" ./services/panel/cmd/panel
fi
"${compose[@]}" up -d --wait
gate() {
  local pkg=$1
  shift
  local pattern
  pattern=$(IFS='|'; echo "$*")
  go test -timeout "$timeout" -count=1 -json -run "^($pattern)$" "$pkg" |
    python3 -u -c '
import json,os,sys
passed=[]
skipped=[]
for line in sys.stdin:
    e=json.loads(line)
    if "Output" in e:
        print(e["Output"].replace(os.environ["LAB_PASSWORD"],"[redacted]"),end="")
    if e["Action"]=="skip":
        skipped.append(e.get("Test",e["Package"]))
    if e["Action"]=="pass" and "Test" in e and "/" not in e["Test"]:
        passed.append(e["Test"])
if skipped or sorted(passed)!=sorted(sys.argv[1:]):
    sys.exit(f"expected {sys.argv[1:]}, passed {passed}, skipped {skipped}")
' "$@"
}
if [[ $1 == load ]]; then
  gate "./$suite" TestMonitorLoad
  exit
fi
pg=$("${compose[@]}" port postgres 5432)
[[ $pg =~ ^127\.0\.0\.1:[0-9]+$ ]]
export SYLPH_TEST_DB="postgres://sylph:$LAB_PASSWORD@$pg/sylph_test"
gate ./services/core/internal/service TestWatchTimeline TestWatchReplay
gate ./services/core/internal/api TestHeartbeatIndependent
unset SYLPH_TEST_DB
gate ./services/panel TestMonitorProxy TestTOTPVerifyWindowAndReplay TestConfirmReplay
gate ./services/collector TestHostCounters TestSpoolRestart TestSpoolRestartSharedQuota \
  TestSpoolRestartLostACK TestSpoolRestartInterruptedLoss TestLogIdentity TestLogIdentityMixedStreams
gate ./services/monitor TestClaimRace TestClaimRaceLimits TestApprovalBinding TestApprovalBindingExpired \
  TestMonitorTrust TestRevokeLive TestRestoreRequiresAll TestRestoreInterrupted TestRestartKeepsTrustRenewal \
  TestPartialSnapshotCoreDown TestRegistryOutageCold TestRegistryOutage TestIngestReplay TestTargetPolicy \
  TestTargetPolicyHTTP TestQueryBounds TestQueryBoundsConcurrency TestWatchReplay TestProbeScheduleRestart
gate "./$suite" TestBrowserReport TestMonitorEndToEnd TestMonitorFailureMatrix TestRestoreTwoHosts TestMonitorUpgrade
