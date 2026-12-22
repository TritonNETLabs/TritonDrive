#!/bin/sh
# Runs the end-to-end bench (PLAN.md) on fresh volumes and writes the
# report to reports/<time>-<suite>/: summary.md, results.json, and every
# container's log.
#
#   ./run.sh [smoke]                  TritonDrive from this checkout, its
#                                     shares through every client (the default)
#   ./run.sh files                    files over several protocols at once:
#                                     written or changed over one, read right
#                                     over the others
#   ./run.sh speed                    how fast: large and small files through
#                                     every client, cold and warm, under
#                                     cloud profiles; fio; browsing; many
#                                     clients at once (under two hours)
#   ./run.sh pool                     the pool's space: rebalancing after an
#                                     account is added or grows, within daily
#                                     limits, and automatic rebalancing
#   ./run.sh losses                   losses and recovery: shards deleted,
#                                     an account wiped, bytes corrupted,
#                                     outages, throttling, a full account,
#                                     revoked credentials, TritonDrive
#                                     killed, more lost than tolerated
#   ./run.sh recovery                 a lost machine: a new one with the
#                                     recovery key imports the pool; private
#                                     volumes after a restart, opened by a
#                                     person, a service account, a Tang server
#   ./run.sh k8s                      TritonDrive's CSI driver in a kind
#                                     cluster: a pod's private volume
#                                     through a restart, tokens refused
#   ./run.sh conformance              TritonDrive's S3 and Drive drivers
#                                     against cloudsim: the backend contract
#                                     suite and each fault's report
#   E2E_PATTERN=NFS ./run.sh          only scenarios matching a pattern
#   E2E_SKIP=SMB ./run.sh             not those matching one
#   E2E_SKIPS=fail ./run.sh           fail when a scenario skips itself, as
#                                     CI does: disks do without nvme-tcp
#   E2E_SCALE=0.05 ./run.sh speed     smaller files and fewer, for a quick run
#   E2E_KEEP=1 ./run.sh               leave the bench running afterwards
#   E2E_NFS_DELEGATIONS=off ./run.sh  TritonDrive without NFSv4 read
#                                     delegations, to compare with
#   E2E_WRITE_LOG=off ./run.sh speed  TritonDrive without its write log for
#                                     small synced writes, to compare with
#   E2E_SUBNET=10.99.0.0/24 ./run.sh  another network, if 172.30.231.0/24 is taken
set -eu
cd "$(dirname "$0")"
export MSYS_NO_PATHCONV=1 # Git Bash on Windows: leave container paths alone

suite=${1:-smoke}
case $suite in
smoke) pattern=${E2E_PATTERN:-Smoke} ;;
files)
	pattern=${E2E_PATTERN:-'^Test(Across|Files)'}
	E2E_TOPOLOGY=${E2E_TOPOLOGY:-smoke}
	;;
speed) pattern=${E2E_PATTERN:-'^Test(Speed|Browse)'} ;;
pool) pattern=${E2E_PATTERN:-'^TestPool'} ;;
losses) pattern=${E2E_PATTERN:-'^TestLoss'} ;;
recovery) pattern=${E2E_PATTERN:-'^TestRecovery'} ;;
k8s)
	pattern=${E2E_PATTERN:-'^TestK8s'}
	E2E_TOPOLOGY=${E2E_TOPOLOGY:-smoke}
	;;
conformance) ;;
*)
	echo "run.sh: unknown suite $suite (smoke, files, speed, pool, losses, recovery, k8s, conformance)" >&2
	exit 2
	;;
esac
export E2E_TOPOLOGY=${E2E_TOPOLOGY:-$suite}
E2E_RUN=$(date -u +%Y%m%d-%H%M%S)-$suite
export E2E_RUN
# A token for TritonDrive's /metrics, this run's only.
E2E_METRICS_TOKEN=$(od -An -tx1 -N18 /dev/urandom | tr -d ' \n')
export E2E_METRICS_TOKEN
E2E_COMMIT=$(git rev-parse --short HEAD 2>/dev/null || true)
if [ -n "$E2E_COMMIT" ] && [ -n "$(git status --porcelain 2>/dev/null | head -1)" ]; then
	E2E_COMMIT=$E2E_COMMIT-dirty
fi
export E2E_COMMIT
report=reports/$E2E_RUN
mkdir -p "$report/logs"

dc="docker compose"
profiles="--profile client --profile conformance --profile k8s --profile tang"
# The k8s suite's kind cluster, if a run left it: its node is on the bench
# network, which compose cannot remove while it is.
kind_node=tritondrive-e2e-k8s-control-plane
echo "== a fresh bench"
docker rm -f -v $kind_node >/dev/null 2>&1 || true
$dc $profiles down --remove-orphans >/dev/null 2>&1 || true
for v in data disks cloud certs; do docker volume rm -f "tritondrive-e2e_$v" >/dev/null; done

case $suite in
smoke | files | speed | pool | losses | recovery | k8s)
	if [ "$suite" = k8s ]; then $dc --profile k8s build csi; fi
	$dc --profile client build
	$dc up -d --wait cloudsim tritond
	services="tritond cloudsim"
	if [ "$suite" = recovery ]; then
		$dc --profile tang up -d --build --wait tang
		services="$services tang"
	fi
	echo "== the scenarios ($pattern)"
	run() { $dc run --rm client go test -count=1 -timeout 240m -v -run "$pattern" -skip "${E2E_SKIP:-^$}" ./scenarios/; }
	;;
conformance)
	$dc --profile conformance build cloudsim conformance
	$dc up -d --wait cloudsim
	services="cloudsim"
	echo "== TritonDrive's drivers against cloudsim"
	run() { $dc --profile conformance run --rm conformance; }
	;;
esac

{
	status=0
	run || status=$?
	echo $status >"$report/.status"
} 2>&1 | tee "$report/logs/runner.log"
status=$(cat "$report/.status")
rm -f "$report/.status"

for s in $services; do
	$dc logs --no-color "$s" >"$report/logs/$s.log" 2>&1 || true
done
if [ -z "${E2E_KEEP:-}" ]; then
	docker rm -f -v $kind_node >/dev/null 2>&1 || true
	$dc $profiles down >/dev/null 2>&1 || true
fi

if [ "$suite" = conformance ]; then
	{
		echo "# Conformance: TritonDrive's drivers against cloudsim"
		echo
		if [ "$status" = 0 ]; then echo "Passed."; else echo "**Failed.**"; fi
		echo
		echo '```'
		grep -E '^(ok|FAIL|--- FAIL|    --- FAIL|        --- FAIL|--- SKIP)' "$report/logs/runner.log" || true
		echo '```'
	} >"$report/summary.md"
fi

if [ "${E2E_SKIPS:-}" = fail ] && ! sh ../noskips.sh check "$report/logs/runner.log" >"$report/.skips"; then
	if [ "$status" = 0 ]; then status=1; fi
	# A new file: the client container wrote the summary as root.
	cat "$report/summary.md" "$report/.skips" >"$report/.summary" 2>/dev/null || true
	mv -f "$report/.summary" "$report/summary.md"
fi
rm -f "$report/.skips"

echo
if [ -f "$report/summary.md" ]; then
	cat "$report/summary.md"
fi
echo
echo "report: test/e2e/$report"
exit "$status"
