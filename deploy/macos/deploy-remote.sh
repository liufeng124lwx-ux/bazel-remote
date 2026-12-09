#!/bin/bash
#
# Deploys bazel-remote to one or more Macs over SSH: builds the package (or
# uses a given one), copies it to each host, and runs install.sh there.
#
#   deploy/macos/deploy-remote.sh [options] USER@HOST [USER@HOST...] [-- INSTALL_OPTIONS]
#
# Options:
#   --package FILE     Use this package instead of building one.
#   -o SSH_OPTION      Passed to ssh and scp, eg -o Port=2222. Repeatable.
#
# Everything after -- is passed to install.sh, eg:
#
#   deploy/macos/deploy-remote.sh admin@cache1.local -- --max-size 500 --port 8080
#
# The hosts need Remote Login (System Settings > General > Sharing), and the
# user must be an administrator: install.sh asks for the sudo password.
# Upgrading later is the same command, without install options: the
# settings of the installation are kept.

set -euo pipefail

HERE="$(cd "$(dirname "$0")" && pwd)"
PACKAGE=""
SSH_OPTS=(-o ControlMaster=auto -o "ControlPath=/tmp/bazel-remote-deploy-%C" -o ControlPersist=120 -o ConnectTimeout=10)
HOSTS=()
INSTALL_ARGS=()

while [ $# -gt 0 ]; do
	case "$1" in
	--package) PACKAGE="$2"; shift 2 ;;
	-o) SSH_OPTS+=(-o "$2"); shift 2 ;;
	--) shift; INSTALL_ARGS=("$@"); break ;;
	-h | --help) sed -n '2,/^$/p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
	-*) echo "Unknown option: $1" >&2; exit 2 ;;
	*) HOSTS+=("$1"); shift ;;
	esac
done
[ ${#HOSTS[@]} -gt 0 ] || { sed -n '2,/^$/p' "$0" | sed 's/^# \{0,1\}//'; exit 2; }

if [ -z "$PACKAGE" ]; then
	echo "==> Building the package"
	PACKAGE="$("$HERE/package.sh" | tail -1)"
fi
[ -f "$PACKAGE" ] || { echo "Package not found: $PACKAGE" >&2; exit 1; }
NAME="$(basename "$PACKAGE" .tar.gz)"
echo "    $PACKAGE"

FAILED=()
for host in "${HOSTS[@]}"; do
	echo
	echo "==> $host"
	if ! os=$(ssh "${SSH_OPTS[@]}" "$host" 'uname -s; uname -m; sw_vers -productVersion' 2>&1); then
		echo "    Cannot connect: $os" >&2
		echo "    Check that Remote Login is on (System Settings > General > Sharing) and the address is right." >&2
		FAILED+=("$host")
		continue
	fi
	if [ "$(echo "$os" | head -1)" != "Darwin" ]; then
		echo "    $host is not a Mac, skipping." >&2
		FAILED+=("$host")
		continue
	fi
	echo "    macOS $(echo "$os" | sed -n 3p), $(echo "$os" | sed -n 2p)"

	remote_dir="bazel-remote-deploy"
	ssh "${SSH_OPTS[@]}" "$host" "mkdir -p $remote_dir"
	scp -q "${SSH_OPTS[@]}" "$PACKAGE" "$host:$remote_dir/"
	ssh "${SSH_OPTS[@]}" "$host" "cd $remote_dir && rm -rf '$NAME' && tar -xzf '$NAME.tar.gz' && rm -f '$NAME.tar.gz'"
	echo "    Copied to ~/$remote_dir/$NAME"

	# -t: install.sh asks for the sudo password and for confirmation.
	quoted=""
	for a in ${INSTALL_ARGS[@]+"${INSTALL_ARGS[@]}"}; do quoted+=" $(printf '%q' "$a")"; done
	if ! ssh -t "${SSH_OPTS[@]}" "$host" "cd $remote_dir/$NAME && sudo ./install.sh$quoted"; then
		FAILED+=("$host")
	fi
done

echo
if [ ${#FAILED[@]} -gt 0 ]; then
	echo "Failed on: ${FAILED[*]}" >&2
	exit 1
fi
echo "Deployed to: ${HOSTS[*]}"
