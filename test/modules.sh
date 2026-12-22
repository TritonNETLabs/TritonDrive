#!/bin/sh
# Loads kernel modules on a CI runner for the tests that use the host's own
# clients, and fails when one can't be loaded: without it those tests would
# fail, or skip themselves and check nothing.
#
#   sh test/modules.sh fuse cifs nfs nfsv3 nfsv4 nvme-tcp
#
# Some Ubuntu kernels keep a few of these in a package of their own,
# linux-modules-extra, which is installed if one is missing.
set -eu

missing() {
	for m in "$@"; do
		sudo modprobe "$m" 2>/dev/null || echo "$m"
	done
}

left=$(missing "$@")
if [ -n "$left" ]; then
	echo "not in this kernel's modules:" $left
	echo "installing linux-modules-extra-$(uname -r)"
	{ sudo apt-get update -q && sudo apt-get install -y -q "linux-modules-extra-$(uname -r)"; } || true
	left=$(missing $left)
fi
if [ -n "$left" ]; then
	for m in $left; do
		echo "::error::The runner's kernel $(uname -r) has no $m module: the tests that need it can't run."
	done
	exit 1
fi
echo "loaded:" "$@"
