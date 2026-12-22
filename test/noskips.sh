#!/bin/sh
# Fails a test run in which a test skipped itself. Tests skip where what
# they need is missing, such as a kernel module; in CI it is meant to be
# there, and a skip would pass unnoticed.
#
#   SKIPS=fail sh test/noskips.sh test -race ./src/...
#                                     go test with these arguments, failing
#                                     on a skip; without SKIPS=fail, as is
#   sh test/noskips.sh check LOG      a log of go test -v: 1 if one skipped
set -eu

# Skips that are right wherever they run:
#   TestHelper...         not a test: a test starts it as another process
#   TestCloudsim.../Usage S3 has no way to ask how full an account is
expected='^(TestHelper[A-Za-z0-9_]*|TestCloudsim[^ ]*/Usage)$'

check() {
	skipped=$(tr -d '\r' <"$1" | sed -n 's/^ *--- SKIP: \([^ ]*\) .*/\1/p' | grep -Ev "$expected" || true)
	if [ -z "$skipped" ]; then return 0; fi
	echo
	echo "Failed: these tests skipped, and here every test must run. The log says why:"
	for t in $skipped; do echo "  $t"; done
	return 1
}

case ${1:-} in
check)
	check "$2"
	;;
test)
	shift
	if [ "${SKIPS:-}" != fail ]; then exec go test "$@"; fi
	log=$(mktemp)
	trap 'rm -f "$log" "$log.status"' EXIT
	{
		status=0
		go test -v "$@" || status=$?
		echo $status >"$log.status"
	} 2>&1 | tee "$log"
	status=$(cat "$log.status")
	check "$log" || status=1
	exit "$status"
	;;
*)
	echo "usage: noskips.sh test <go test arguments> | check <log>" >&2
	exit 2
	;;
esac
