#!/bin/sh
# Runs the end-to-end bench (PLAN.md): builds TritonDrive from this
# checkout, starts cloudsim and TritonDrive on fresh volumes, runs the
# scenarios from the client container, and writes the report to
# reports/<time>-<suite>/: summary.md, results.json, and every container's
# log.
#
#   ./run.sh [smoke]                  the smoke scenarios (the default)
#   E2E_PATTERN=NFS ./run.sh          only scenarios matching a pattern
#   E2E_KEEP=1 ./run.sh               leave the bench running afterwards
#   E2E_SUBNET=10.99.0.0/24 ./run.sh  another network, if 172.30.231.0/24 is taken
set -eu
cd "$(dirname "$0")"
export MSYS_NO_PATHCONV=1 # Git Bash on Windows: leave container paths alone

suite=${1:-smoke}
case $suite in
smoke) pattern=${E2E_PATTERN:-Smoke} ;;
*)
	echo "run.sh: unknown suite $suite (smoke)" >&2
	exit 2
	;;
esac
export E2E_TOPOLOGY=${E2E_TOPOLOGY:-$suite}
E2E_RUN=$(date -u +%Y%m%d-%H%M%S)-$suite
export E2E_RUN
report=reports/$E2E_RUN
mkdir -p "$report/logs"

dc="docker compose"
echo "== a fresh bench"
$dc --profile client down --remove-orphans >/dev/null 2>&1 || true
for v in data disks cloud; do docker volume rm -f "tritondrive-e2e_$v" >/dev/null; done
$dc --profile client build
$dc up -d --wait cloudsim tritond

echo "== the scenarios ($pattern)"
{
	status=0
	$dc run --rm client go test -count=1 -timeout 60m -v -run "$pattern" ./scenarios/ || status=$?
	echo $status >"$report/.status"
} 2>&1 | tee "$report/logs/runner.log"
status=$(cat "$report/.status")
rm -f "$report/.status"

for s in tritond cloudsim; do
	$dc logs --no-color "$s" >"$report/logs/$s.log" 2>&1 || true
done
if [ -z "${E2E_KEEP:-}" ]; then
	$dc down >/dev/null 2>&1 || true
fi

echo
if [ -f "$report/summary.md" ]; then
	cat "$report/summary.md"
fi
echo
echo "report: test/e2e/$report"
exit "$status"
