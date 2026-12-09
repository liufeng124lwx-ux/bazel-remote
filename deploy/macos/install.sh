#!/bin/bash
#
# Installs, upgrades or uninstalls the bazel-remote cache server on this Mac
# as a launchd system service. Run it from the unpacked package (see
# package.sh), as an administrator:
#
#   sudo ./install.sh [options]
#
# Running it again upgrades the binary and keeps the settings of the previous
# installation, unless options change them.
#
# Options:
#   --dir PATH            Cache directory. Default: /opt/bazel-remote/cache.noindex
#                         (".noindex" keeps Spotlight out of it).
#   --max-size GB         Cache size limit in GiB. Default on first install: 70%
#                         of the free space on the volume of --dir.
#   --port PORT           HTTP port. Default: 8080.
#   --grpc-port PORT      Also serve the Bazel gRPC API on PORT. Default: off,
#                         ccache and Xcode use HTTP.
#   --htpasswd FILE       Require basic authentication, with users from this
#                         htpasswd file (create it with: htpasswd -cB FILE USER).
#   --allow-unauthenticated-reads
#                         With --htpasswd: only writes need a password.
#   --no-auth             Remove authentication set up by an earlier --htpasswd.
#   --fsync / --no-fsync  Flush every write to disk (default), or not: about 8x
#                         faster writes, but items written just before a power
#                         loss may be lost (they become cache misses).
#   --binary PATH         The bazel-remote binary. Default: next to this script.
#   --no-system-tuning    Do not change power, Spotlight, Time Machine,
#                         network and firewall settings.
#   --yes                 Do not ask for confirmation.
#   --uninstall           Remove the service. Keeps the cache, unless --purge.
#   --purge               With --uninstall: also delete the cache, settings and logs.
#
# Environment, for testing only: BR_TEST_ROOT=DIR installs everything under
# DIR as a LaunchAgent of the current user, without system changes.

set -euo pipefail

LABEL="com.bazel-remote.server"
WATCHDOG_LABEL="com.bazel-remote.watchdog"
SERVICE_USER="_bazelremote"

if [ -n "${BR_TEST_ROOT:-}" ]; then
	TEST=true
	PREFIX="$BR_TEST_ROOT/opt/bazel-remote"
	LOG_DIR="$BR_TEST_ROOT/Logs"
	PLIST_DIR="$BR_TEST_ROOT/LaunchAgents"
	DOMAIN="gui/$(id -u)"
	CTL_LINK=""
else
	TEST=false
	PREFIX="/opt/bazel-remote"
	LOG_DIR="/Library/Logs/bazel-remote"
	PLIST_DIR="/Library/LaunchDaemons"
	DOMAIN="system"
	CTL_LINK="/usr/local/bin/bazel-remotectl"
fi
BIN_DIR="$PREFIX/bin"
ETC_DIR="$PREFIX/etc"
VAR_DIR="$PREFIX/var"
ENV_FILE="$ETC_DIR/install.env"
CONFIG_FILE="$ETC_DIR/config.yaml"
PLIST="$PLIST_DIR/$LABEL.plist"
WATCHDOG_PLIST="$PLIST_DIR/$WATCHDOG_LABEL.plist"

# MARK: helpers

if [ -t 1 ]; then
	BOLD=$'\033[1m' RED=$'\033[31m' YELLOW=$'\033[33m' GREEN=$'\033[32m' RESET=$'\033[0m'
else
	BOLD="" RED="" YELLOW="" GREEN="" RESET=""
fi
step() { echo; echo "${BOLD}==> $*${RESET}"; }
info() { echo "    $*"; }
ok() { echo "    ${GREEN}✓${RESET} $*"; }
warn() { echo "    ${YELLOW}! $*${RESET}"; WARNINGS+=("$*"); }
die() { echo; echo "${RED}✗ $*${RESET}" >&2; exit 1; }
WARNINGS=()

confirm() {
	$YES && return 0
	local answer
	read -r -p "    $1 [y/N] " answer </dev/tty || return 1
	[[ "$answer" =~ ^[Yy] ]]
}

# Bytes free on the volume holding path (or its nearest existing parent).
free_bytes() {
	local p="$1"
	while [ ! -e "$p" ]; do p="$(dirname "$p")"; done
	df -k "$p" | awk 'NR==2 {print $4 * 1024}'
}
mount_point() {
	local p="$1"
	while [ ! -e "$p" ]; do p="$(dirname "$p")"; done
	df "$p" | awk 'NR==2 {print $NF}'
}

# MARK: arguments

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
ORIG_ARGS=("$@")
BINARY="$SCRIPT_DIR/bazel-remote"
YES=false
UNINSTALL=false
PURGE=false
SYSTEM_TUNING=true
ARG_DIR="" ARG_MAX_SIZE="" ARG_PORT="" ARG_GRPC_PORT="" ARG_HTPASSWD="" ARG_UNAUTH_READS="" ARG_FSYNC="" ARG_NO_AUTH=false

while [ $# -gt 0 ]; do
	case "$1" in
	--dir) ARG_DIR="$2"; shift 2 ;;
	--max-size) ARG_MAX_SIZE="$2"; shift 2 ;;
	--port) ARG_PORT="$2"; shift 2 ;;
	--grpc-port) ARG_GRPC_PORT="$2"; shift 2 ;;
	--htpasswd) ARG_HTPASSWD="$2"; shift 2 ;;
	--allow-unauthenticated-reads) ARG_UNAUTH_READS=true; shift ;;
	--no-auth) ARG_NO_AUTH=true; shift ;;
	--fsync) ARG_FSYNC=true; shift ;;
	--no-fsync) ARG_FSYNC=false; shift ;;
	--binary) BINARY="$2"; shift 2 ;;
	--no-system-tuning) SYSTEM_TUNING=false; shift ;;
	--yes | -y) YES=true; shift ;;
	--uninstall) UNINSTALL=true; shift ;;
	--purge) PURGE=true; shift ;;
	-h | --help) sed -n '2,/^$/p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
	*) die "Unknown option: $1 (see --help)" ;;
	esac
done

# MARK: preflight

[ "$(uname -s)" = "Darwin" ] || die "This script is for macOS."
if ! $TEST && [ "$(id -u)" -ne 0 ]; then
	echo "Administrator rights are needed, running with sudo..."
	exec sudo "$SCRIPT_DIR/$(basename "$0")" ${ORIG_ARGS[@]+"${ORIG_ARGS[@]}"}
fi

stop_services() {
	launchctl bootout "$DOMAIN/$WATCHDOG_LABEL" 2>/dev/null || true
	if launchctl print "$DOMAIN/$LABEL" >/dev/null 2>&1; then
		launchctl bootout "$DOMAIN/$LABEL" 2>/dev/null || true
		# bootout returns before the process has exited.
		for _ in $(seq 100); do
			launchctl print "$DOMAIN/$LABEL" >/dev/null 2>&1 || break
			sleep 0.1
		done
	fi
}

# MARK: uninstall

if $UNINSTALL; then
	step "Uninstalling bazel-remote"
	OLD_DIR=""
	if [ -f "$ENV_FILE" ]; then
		# shellcheck disable=SC1090
		OLD_DIR="$(. "$ENV_FILE"; echo "${BR_DIR:-}")"
	fi
	stop_services
	rm -f "$PLIST" "$WATCHDOG_PLIST"
	[ -n "$CTL_LINK" ] && rm -f "$CTL_LINK"
	ok "Stopped and removed the services."

	if $PURGE; then
		if [ -n "$OLD_DIR" ] && [ -d "$OLD_DIR" ]; then
			confirm "Delete the cache at $OLD_DIR?" || die "Cancelled."
			rm -rf "$OLD_DIR"
			ok "Deleted the cache."
		fi
		rm -rf "$PREFIX" "$LOG_DIR"
		if ! $TEST && dscl . -read "/Users/$SERVICE_USER" >/dev/null 2>&1; then
			dscl . -delete "/Users/$SERVICE_USER" || true
			dscl . -delete "/Groups/$SERVICE_USER" 2>/dev/null || true
			ok "Removed the $SERVICE_USER user."
		fi
		ok "Deleted the settings and logs."
	else
		info "Kept the cache${OLD_DIR:+ at $OLD_DIR}, the settings in $ETC_DIR and the logs in $LOG_DIR."
		info "Run again with --uninstall --purge to delete them."
	fi
	exit 0
fi

step "Checking this Mac"

info "macOS $(sw_vers -productVersion), $(uname -m), $(( $(sysctl -n hw.memsize) / 1073741824 )) GB memory, $(sysctl -n hw.ncpu) CPUs"

[ -f "$BINARY" ] || die "bazel-remote binary not found at $BINARY. Build the package with package.sh, or pass --binary."
# Files downloaded with a browser are quarantined, and would not start.
xattr -d com.apple.quarantine "$BINARY" 2>/dev/null || true
chmod +x "$BINARY"
archs="$(lipo -archs "$BINARY" 2>/dev/null || true)"
if [[ " $archs " != *" $(uname -m) "* ]]; then
	die "The binary is for '$archs', this Mac is $(uname -m). Build it with package.sh (universal binary)."
fi
"$BINARY" --help >/dev/null 2>&1 || die "The binary at $BINARY does not run."
ok "Binary: $archs"

# Settings of an earlier installation are the defaults.
UPGRADE=false
BR_DIR="" BR_MAX_SIZE_GB="" BR_PORT="" BR_GRPC_PORT="" BR_HTPASSWD="" BR_UNAUTH_READS="" BR_FSYNC=""
if [ -f "$ENV_FILE" ]; then
	UPGRADE=true
	# shellcheck disable=SC1090
	. "$ENV_FILE"
	ok "Found an earlier installation, upgrading it and keeping its settings."
fi

DIR="${ARG_DIR:-${BR_DIR:-$PREFIX/cache.noindex}}"
PORT="${ARG_PORT:-${BR_PORT:-8080}}"
GRPC_PORT="${ARG_GRPC_PORT:-${BR_GRPC_PORT:-}}"
FSYNC="${ARG_FSYNC:-${BR_FSYNC:-true}}"
HTPASSWD="${BR_HTPASSWD:-}"
UNAUTH_READS="${ARG_UNAUTH_READS:-${BR_UNAUTH_READS:-false}}"
if $ARG_NO_AUTH; then
	HTPASSWD="" UNAUTH_READS=false
fi
case "$DIR" in /*) ;; *) die "--dir must be an absolute path." ;; esac
DIR="${DIR%/}"
[[ "$PORT" =~ ^[0-9]+$ ]] || die "--port must be a number."
[ -z "$GRPC_PORT" ] || [[ "$GRPC_PORT" =~ ^[0-9]+$ ]] || die "--grpc-port must be a number."

# The directory must not be in a folder protected by macOS privacy
# controls, launchd services cannot read those.
case "$DIR" in
/Users/*/Desktop* | /Users/*/Documents* | /Users/*/Downloads* | /Users/*/Library/Mobile\ Documents*)
	die "--dir $DIR is in a protected folder (Desktop, Documents, Downloads or iCloud), the service cannot access it. Use a path like /opt/bazel-remote/cache.noindex or /Volumes/<disk>/bazel-remote." ;;
esac

MOUNT="$(mount_point "$DIR")"
case "$DIR" in
/Volumes/*)
	vol="$(echo "$DIR" | cut -d/ -f1-3)"
	[ -d "$vol" ] || die "The volume $vol is not mounted."
	EXTERNAL_VOLUME="$vol"
	;;
*) EXTERNAL_VOLUME="" ;;
esac

# Size.
EXISTING_CACHE=false
if [ -d "$DIR" ] && [ -n "$(ls -A "$DIR" 2>/dev/null | head -1)" ]; then
	EXISTING_CACHE=true
fi
FREE=$(free_bytes "$DIR")
MAX_SIZE_GB="${ARG_MAX_SIZE:-$BR_MAX_SIZE_GB}"
if [ -z "$MAX_SIZE_GB" ]; then
	if $EXISTING_CACHE; then
		die "$DIR already holds a cache. Pass --max-size, its size limit in GB."
	fi
	MAX_SIZE_GB=$(( FREE * 70 / 100 / 1073741824 ))
	info "No --max-size given, using 70% of the free space: $MAX_SIZE_GB GB."
fi
[[ "$MAX_SIZE_GB" =~ ^[0-9]+$ ]] && [ "$MAX_SIZE_GB" -gt 0 ] || die "--max-size must be a positive number of GB, got '$MAX_SIZE_GB'."

# The cache may grow up to ~5% (at least 64 MB) above max_size before
# writes are rejected; leave room for that and other files.
NEEDED=$(( MAX_SIZE_GB * 1073741824 * 105 / 100 ))
if ! $EXISTING_CACHE && [ "$NEEDED" -gt "$FREE" ]; then
	die "--max-size $MAX_SIZE_GB GB does not fit: only $(( FREE / 1073741824 )) GB free on $MOUNT. Use at most $(( FREE * 70 / 100 / 1073741824 ))."
elif ! $EXISTING_CACHE && [ "$NEEDED" -gt $(( FREE * 85 / 100 )) ]; then
	warn "--max-size $MAX_SIZE_GB GB leaves little free space on $MOUNT ($(( FREE / 1073741824 )) GB free). Other files filling the disk would break the cache."
fi
ok "Cache: $DIR, at most $MAX_SIZE_GB GB ($(( FREE / 1073741824 )) GB free on $MOUNT)"

# Memory: the index takes ~250 bytes per cached file. Xcode objects are
# small (a few KB), ccache results larger: assume 16 KB on average.
MEM=$(sysctl -n hw.memsize)
INDEX=$(( MAX_SIZE_GB * 1073741824 / 16384 * 250 ))
if [ "$INDEX" -gt $(( MEM * 40 / 100 )) ]; then
	warn "A full cache of $MAX_SIZE_GB GB of small files may need ~$(( INDEX / 1073741824 )) GB of memory for its index, this Mac has $(( MEM / 1073741824 )) GB. Consider a smaller --max-size or more memory."
else
	ok "Memory: the index of a full cache needs about $(( INDEX / 1048576 + 1 )) MB."
fi

# Port.
port_owner() {
	lsof -nP -iTCP:"$1" -sTCP:LISTEN 2>/dev/null | awk 'NR==2 {print $1" (pid "$2")"}'
}
# The port may be used by this service, when upgrading.
service_pid=$(launchctl print "$DOMAIN/$LABEL" 2>/dev/null | awk '/^\tpid/ {print $3}' || true)
listen_pid=$(lsof -t -nP -iTCP:"$PORT" -sTCP:LISTEN 2>/dev/null | head -1 || true)
if [ -n "$listen_pid" ] && [ "$listen_pid" != "${service_pid:-none}" ]; then
	owner="$(port_owner "$PORT")"
	case "$owner" in
	*docker* | *Docker* | *vpnkit* | *com.docke*)
		die "Port $PORT is used by Docker: $owner. Stop the old bazel-remote container first (docker stop <name>; docker update --restart=no <name>), or use another --port." ;;
	*) die "Port $PORT is already in use by $owner. Stop it, or use another --port." ;;
	esac
fi
ok "Port: $PORT${GRPC_PORT:+, gRPC $GRPC_PORT}"

if [ -n "$ARG_HTPASSWD" ]; then
	[ -f "$ARG_HTPASSWD" ] || die "htpasswd file $ARG_HTPASSWD not found."
	grep -q ':' "$ARG_HTPASSWD" || die "$ARG_HTPASSWD does not look like an htpasswd file (user:hash lines)."
	HTPASSWD="$ETC_DIR/htpasswd"
fi
if [ -n "$HTPASSWD" ]; then
	if [ "$UNAUTH_READS" = true ]; then
		ok "Authentication: a password is needed for writes, reads are open."
	else
		ok "Authentication: a password is needed for reads and writes."
	fi
else
	info "Authentication: none. Anyone who can reach port $PORT can read and write the cache."
fi

echo
if $UPGRADE; then
	confirm "Upgrade bazel-remote with these settings?" || die "Cancelled."
else
	confirm "Install bazel-remote with these settings?" || die "Cancelled."
fi

# MARK: install

step "Installing"

if ! $TEST; then
	if ! dscl . -read "/Users/$SERVICE_USER" >/dev/null 2>&1; then
		# A hidden system account, with IDs in the range for daemons.
		id=""
		for candidate in $(seq 450 499); do
			if ! dscl . -search /Users UniqueID "$candidate" | grep -q . &&
				! dscl . -search /Groups PrimaryGroupID "$candidate" | grep -q .; then
				id=$candidate
				break
			fi
		done
		[ -n "$id" ] || die "No free user ID for the $SERVICE_USER account."
		dscl . -create "/Groups/$SERVICE_USER"
		dscl . -create "/Groups/$SERVICE_USER" PrimaryGroupID "$id"
		dscl . -create "/Groups/$SERVICE_USER" RealName "bazel-remote"
		dscl . -create "/Groups/$SERVICE_USER" Password "*"
		dscl . -create "/Users/$SERVICE_USER"
		dscl . -create "/Users/$SERVICE_USER" UniqueID "$id"
		dscl . -create "/Users/$SERVICE_USER" PrimaryGroupID "$id"
		dscl . -create "/Users/$SERVICE_USER" RealName "bazel-remote"
		dscl . -create "/Users/$SERVICE_USER" UserShell /usr/bin/false
		dscl . -create "/Users/$SERVICE_USER" NFSHomeDirectory /var/empty
		dscl . -create "/Users/$SERVICE_USER" Password "*"
		dscl . -create "/Users/$SERVICE_USER" IsHidden 1
		ok "Created the $SERVICE_USER service account (id $id)."
	fi
	RUN_USER="$SERVICE_USER"
	RUN_GROUP="$SERVICE_USER"
else
	RUN_USER="$(id -un)"
	RUN_GROUP="$(id -gn)"
fi

stop_services

mkdir -p "$BIN_DIR" "$ETC_DIR" "$VAR_DIR" "$LOG_DIR" "$PLIST_DIR" "$DIR"
if [ -f "$BIN_DIR/bazel-remote" ] && ! cmp -s "$BINARY" "$BIN_DIR/bazel-remote"; then
	cp -p "$BIN_DIR/bazel-remote" "$BIN_DIR/bazel-remote.previous"
	ok "Kept the previous binary for 'bazel-remotectl rollback'."
fi
cp "$BINARY" "$BIN_DIR/bazel-remote.new"
chmod 755 "$BIN_DIR/bazel-remote.new"
mv -f "$BIN_DIR/bazel-remote.new" "$BIN_DIR/bazel-remote"
ok "Installed $BIN_DIR/bazel-remote"

if [ -n "$ARG_HTPASSWD" ]; then
	cp "$ARG_HTPASSWD" "$ETC_DIR/htpasswd.new"
	mv -f "$ETC_DIR/htpasswd.new" "$ETC_DIR/htpasswd"
fi
if [ -f "$ETC_DIR/htpasswd" ]; then
	chown "root:$RUN_GROUP" "$ETC_DIR/htpasswd" 2>/dev/null || true
	chmod 640 "$ETC_DIR/htpasswd"
fi

# Settings, for upgrades and for bazel-remotectl.
{
	echo "# Written by install.sh, used by upgrades, bazel-remotectl and the watchdog."
	printf 'BR_DIR=%q\n' "$DIR"
	printf 'BR_MAX_SIZE_GB=%q\n' "$MAX_SIZE_GB"
	printf 'BR_PORT=%q\n' "$PORT"
	printf 'BR_GRPC_PORT=%q\n' "$GRPC_PORT"
	printf 'BR_HTPASSWD=%q\n' "$HTPASSWD"
	printf 'BR_UNAUTH_READS=%q\n' "$UNAUTH_READS"
	printf 'BR_FSYNC=%q\n' "$FSYNC"
	printf 'BR_PREFIX=%q\n' "$PREFIX"
	printf 'BR_LOG_DIR=%q\n' "$LOG_DIR"
	printf 'BR_DOMAIN=%q\n' "$DOMAIN"
	printf 'BR_LABEL=%q\n' "$LABEL"
	printf 'BR_WATCHDOG_LABEL=%q\n' "$WATCHDOG_LABEL"
	printf 'BR_PLIST=%q\n' "$PLIST"
	printf 'BR_WATCHDOG_PLIST=%q\n' "$WATCHDOG_PLIST"
	printf 'BR_SYSTEM_TUNING=%q\n' "$SYSTEM_TUNING"
} >"$ENV_FILE"

if [ -f "$CONFIG_FILE" ]; then
	cp -p "$CONFIG_FILE" "$CONFIG_FILE.previous"
fi
{
	echo "# Written by install.sh: rerun it to change settings, edits here are overwritten."
	echo "# All options: https://github.com/buchgr/bazel-remote#configuration"
	echo "dir: $DIR"
	echo "max_size: $MAX_SIZE_GB"
	echo "http_address: 0.0.0.0:$PORT"
	if [ -n "$GRPC_PORT" ]; then
		echo "grpc_address: 0.0.0.0:$GRPC_PORT"
	else
		echo "grpc_address: none"
	fi
	echo "# ccache's bazel layout and xcode-cas-proxy store arbitrary data under /ac/."
	echo "disable_http_ac_validation: true"
	echo "# Serve while the existing cache is loaded."
	echo "load_in_background: true"
	echo "enable_endpoint_metrics: true"
	echo "stats_history_file: $VAR_DIR/stats.json"
	echo "# One line per request would fill the log quickly."
	echo "access_log_level: none"
	echo "log_timezone: local"
	[ "$FSYNC" = true ] || echo "disable_fsync: true"
	if [ -n "$HTPASSWD" ]; then
		echo "htpasswd_file: $HTPASSWD"
		[ "$UNAUTH_READS" = true ] && echo "allow_unauthenticated_reads: true"
	fi
} >"$CONFIG_FILE"
chmod 644 "$CONFIG_FILE"
ok "Wrote $CONFIG_FILE"

# MARK: scripts

cat >"$BIN_DIR/start.sh" <<'EOF'
#!/bin/bash
# Started by launchd: waits for the system to be ready, then runs bazel-remote.
set -u
. "$(dirname "$0")/../etc/install.env"

# An external volume may be mounted after launchd starts services.
for _ in $(seq 120); do
	[ -d "$BR_DIR" ] && break
	sleep 1
done
if [ ! -d "$BR_DIR" ]; then
	echo "$(date '+%F %T') cache directory $BR_DIR does not exist (volume not mounted?), retrying later" >&2
	exit 1
fi

# The listen queue is sized from kern.ipc.somaxconn when the server starts;
# the watchdog raises it at boot.
for _ in $(seq 20); do
	[ "$(sysctl -n kern.ipc.somaxconn)" -ge 1024 ] && break
	sleep 0.5
done

exec "$BR_PREFIX/bin/bazel-remote" --config_file "$BR_PREFIX/etc/config.yaml"
EOF

cat >"$BIN_DIR/watchdog.sh" <<'EOF'
#!/bin/bash
# Run by launchd every minute, as root: applies system settings, restarts
# bazel-remote if it stops responding, rotates logs and warns about low
# disk space. Writes to watchdog.log.
set -u
. "$(dirname "$0")/../etc/install.env"
STATE="$BR_PREFIX/var/watchdog.failures"
log() { echo "$(date '+%F %T') $*"; }

# The default listen queue (128) overflows with hundreds of concurrent
# clients. Not persistent across reboots, so set it every time.
if [ "$(id -u)" -eq 0 ] && [ "$(sysctl -n kern.ipc.somaxconn)" -lt 1024 ]; then
	sysctl -w kern.ipc.somaxconn=1024 >/dev/null && log "set kern.ipc.somaxconn=1024"
fi

# Health check. launchd restarts the server if it exits, this catches a
# server that runs but does not respond. Any HTTP response (even 401)
# means it is responding.
if launchctl print "$BR_DOMAIN/$BR_LABEL" 2>/dev/null | grep -q "state = running"; then
	code=$(curl -s -o /dev/null -m 10 -w '%{http_code}' "http://127.0.0.1:$BR_PORT/status" || true)
	if [ "${code:-000}" = "000" ]; then
		failures=$(( $(cat "$STATE" 2>/dev/null || echo 0) + 1 ))
		echo "$failures" >"$STATE"
		log "health check failed ($failures in a row)"
		if [ "$failures" -ge 3 ]; then
			log "bazel-remote is not responding, restarting it"
			launchctl kickstart -k "$BR_DOMAIN/$BR_LABEL"
			echo 0 >"$STATE"
		fi
	else
		[ -s "$STATE" ] && [ "$(cat "$STATE")" != 0 ] && log "health check ok again"
		echo 0 >"$STATE"
	fi
fi

# Low disk space: the cache stays below max_size, but other files may
# fill the disk.
if [ -d "$BR_DIR" ]; then
	read -r avail capacity < <(df -k "$BR_DIR" | awk 'NR==2 {gsub("%","",$5); print $4, $5}')
	if [ "${capacity:-0}" -ge 95 ]; then
		log "WARNING: the disk of $BR_DIR is ${capacity}% full ($(( avail / 1048576 )) GB free)"
	fi
fi

# Log rotation: launchd keeps the log files open in append mode, so copy
# and truncate them in place. Keeps 5 compressed old logs of each.
for f in "$BR_LOG_DIR"/*.log; do
	[ -f "$f" ] || continue
	size=$(stat -f %z "$f")
	[ "$size" -gt $(( 50 * 1048576 )) ] || continue
	for i in 4 3 2 1; do
		[ -f "$f.$i.gz" ] && mv -f "$f.$i.gz" "$f.$(( i + 1 )).gz"
	done
	cp "$f" "$f.1" && : >"$f" && gzip -f "$f.1"
	log "rotated $f"
done
EOF

cat >"$BIN_DIR/bazel-remotectl" <<'EOF'
#!/bin/bash
# Manage the bazel-remote service installed by install.sh.
set -euo pipefail
ROOT="$(cd "$(dirname "$(readlink "$0" || echo "$0")")/.." 2>/dev/null && pwd)"
[ -f "$ROOT/etc/install.env" ] || ROOT=/opt/bazel-remote
. "$ROOT/etc/install.env"
LOG="$BR_LOG_DIR/bazel-remote.log"

need_root() {
	if [ "$BR_DOMAIN" = system ] && [ "$(id -u)" -ne 0 ]; then
		exec sudo "$0" "$@"
	fi
}

url() { echo "http://127.0.0.1:$BR_PORT$1"; }

case "${1:-status}" in
status)
	echo "Service:   $(launchctl print "$BR_DOMAIN/$BR_LABEL" 2>/dev/null | awk -F' = ' '/^\tstate/ {s=$2} /^\tpid/ {p=" (pid "$2")"} END {print (s ? s p : "not installed")}')"
	echo "Watchdog:  $(launchctl print "$BR_DOMAIN/$BR_WATCHDOG_LABEL" >/dev/null 2>&1 && echo installed || echo "not installed")"
	echo "Cache:     $BR_DIR, max $BR_MAX_SIZE_GB GB"
	df -h "$BR_DIR" | awk 'NR==2 {print "Disk:      "$4" free of "$2" ("$5" used)"}'
	if s=$(curl -sf -m 5 "$(url /status)" 2>/dev/null); then
		echo "Status:    $s" | tr -d '\n'; echo
	else
		echo "Status:    not responding on port $BR_PORT"
	fi
	ip=$(ipconfig getifaddr en0 2>/dev/null || ipconfig getifaddr en1 2>/dev/null || hostname)
	echo "Dashboard: http://$ip:$BR_PORT/stats"
	;;
logs)
	shift
	if [ "${1:-}" = -f ]; then tail -n 50 -f "$LOG"; else tail -n "${1:-100}" "$LOG"; fi
	;;
restart)
	need_root "$@"
	launchctl kickstart -k "$BR_DOMAIN/$BR_LABEL" && echo "Restarted."
	;;
stop)
	need_root "$@"
	launchctl bootout "$BR_DOMAIN/$BR_WATCHDOG_LABEL" 2>/dev/null || true
	launchctl bootout "$BR_DOMAIN/$BR_LABEL" && echo "Stopped. It starts again at boot, or with: bazel-remotectl start"
	;;
start)
	need_root "$@"
	launchctl bootstrap "$BR_DOMAIN" "$BR_PLIST" 2>/dev/null || launchctl kickstart "$BR_DOMAIN/$BR_LABEL"
	launchctl bootstrap "$BR_DOMAIN" "$BR_WATCHDOG_PLIST" 2>/dev/null || true
	echo "Started."
	;;
rollback)
	need_root "$@"
	[ -f "$BR_PREFIX/bin/bazel-remote.previous" ] || { echo "No previous version to roll back to." >&2; exit 1; }
	mv -f "$BR_PREFIX/bin/bazel-remote" "$BR_PREFIX/bin/bazel-remote.rolledback"
	mv -f "$BR_PREFIX/bin/bazel-remote.previous" "$BR_PREFIX/bin/bazel-remote"
	mv -f "$BR_PREFIX/bin/bazel-remote.rolledback" "$BR_PREFIX/bin/bazel-remote.previous"
	launchctl kickstart -k "$BR_DOMAIN/$BR_LABEL"
	echo "Rolled back to the previous binary and restarted. Run it again to undo."
	;;
config)
	cat "$BR_PREFIX/etc/config.yaml"
	;;
*)
	cat <<USAGE
Usage: bazel-remotectl <command>
  status        Service state, cache and disk usage (default)
  logs [N|-f]   Last N lines of the log, or follow it
  restart       Restart the server
  stop | start  Stop the server until the next boot, or start it again
  rollback      Go back to the binary before the last upgrade
  config        Show the configuration
To change settings or upgrade, run install.sh again. To remove: install.sh --uninstall
USAGE
	;;
esac
EOF
chmod 755 "$BIN_DIR/start.sh" "$BIN_DIR/watchdog.sh" "$BIN_DIR/bazel-remotectl"
if [ -n "$CTL_LINK" ]; then
	mkdir -p "$(dirname "$CTL_LINK")"
	ln -sf "$BIN_DIR/bazel-remotectl" "$CTL_LINK"
fi
ok "Installed start, watchdog and bazel-remotectl scripts."

# MARK: permissions

if ! $TEST; then
	chown -R root:wheel "$BIN_DIR" "$ETC_DIR"
	chown "root:$RUN_GROUP" "$ETC_DIR"
	[ -f "$ETC_DIR/htpasswd" ] && chown "root:$RUN_GROUP" "$ETC_DIR/htpasswd"
	chown "$RUN_USER:$RUN_GROUP" "$VAR_DIR"
	chmod 755 "$PREFIX" "$BIN_DIR" "$ETC_DIR"
	chmod 750 "$VAR_DIR"
	owner="$(stat -f %Su "$DIR")"
	if [ "$owner" != "$RUN_USER" ]; then
		info "Giving the cache directory to $RUN_USER (may take a while for a large existing cache)..."
		chown -R "$RUN_USER:$RUN_GROUP" "$DIR"
	fi
	chmod 750 "$DIR"
	if ! sudo -u "$RUN_USER" test -w "$DIR"; then
		die "$RUN_USER cannot write to $DIR. On an external disk, check that 'Ignore ownership on this volume' is off, or that the permissions allow it."
	fi
fi
ok "Permissions set: the server runs as $RUN_USER."

# MARK: launchd

cat >"$PLIST" <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>$LABEL</string>
	<key>ProgramArguments</key>
	<array>
		<string>/bin/bash</string>
		<string>$BIN_DIR/start.sh</string>
	</array>
$($TEST || printf '\t<key>UserName</key>\n\t<string>%s</string>\n\t<key>GroupName</key>\n\t<string>%s</string>\n' "$RUN_USER" "$RUN_GROUP")
	<key>RunAtLoad</key>
	<true/>
	<!-- Restart whenever it exits, after at least 5 seconds. -->
	<key>KeepAlive</key>
	<true/>
	<key>ThrottleInterval</key>
	<integer>5</integer>
	<!-- Wait for the graceful shutdown when stopping. -->
	<key>ExitTimeOut</key>
	<integer>30</integer>
	<!-- No throttling of CPU or disk I/O as a background job. -->
	<key>ProcessType</key>
	<string>Interactive</string>
	<key>LowPriorityIO</key>
	<false/>
	<!-- Every connection and open file needs a file descriptor. -->
	<key>SoftResourceLimits</key>
	<dict>
		<key>NumberOfFiles</key>
		<integer>65536</integer>
	</dict>
	<key>HardResourceLimits</key>
	<dict>
		<key>NumberOfFiles</key>
		<integer>65536</integer>
	</dict>
	<key>StandardOutPath</key>
	<string>$LOG_DIR/bazel-remote.log</string>
	<key>StandardErrorPath</key>
	<string>$LOG_DIR/bazel-remote.log</string>
</dict>
</plist>
EOF

cat >"$WATCHDOG_PLIST" <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>$WATCHDOG_LABEL</string>
	<key>ProgramArguments</key>
	<array>
		<string>/bin/bash</string>
		<string>$BIN_DIR/watchdog.sh</string>
	</array>
	<key>RunAtLoad</key>
	<true/>
	<key>StartInterval</key>
	<integer>60</integer>
	<key>StandardOutPath</key>
	<string>$LOG_DIR/watchdog.log</string>
	<key>StandardErrorPath</key>
	<string>$LOG_DIR/watchdog.log</string>
</dict>
</plist>
EOF
chmod 644 "$PLIST" "$WATCHDOG_PLIST"
$TEST || chown root:wheel "$PLIST" "$WATCHDOG_PLIST"
plutil -lint "$PLIST" >/dev/null && plutil -lint "$WATCHDOG_PLIST" >/dev/null || die "Invalid launchd plist."

# MARK: system tuning

if $SYSTEM_TUNING && ! $TEST; then
	step "Tuning macOS for a server"

	sysctl -w kern.ipc.somaxconn=1024 >/dev/null && ok "Listen queue: kern.ipc.somaxconn=1024 (set again at every boot by the watchdog)."

	pmset -a sleep 0 disksleep 0 >/dev/null 2>&1 && ok "Never sleep, never spin down disks."
	pmset -a autorestart 1 >/dev/null 2>&1 && ok "Start again after a power failure." || true
	pmset -a powernap 0 >/dev/null 2>&1 || true
	pmset -a womp 1 >/dev/null 2>&1 || true

	# Spotlight indexing millions of cache files slows the disk down.
	if [[ "$DIR" != *.noindex ]]; then
		if [ -n "$EXTERNAL_VOLUME" ] && [ "$(mount_point "$DIR")" = "$EXTERNAL_VOLUME" ]; then
			touch "$EXTERNAL_VOLUME/.metadata_never_index"
			mdutil -i off "$EXTERNAL_VOLUME" >/dev/null 2>&1 || true
			ok "Spotlight: indexing off for $EXTERNAL_VOLUME."
		else
			warn "Spotlight may index $DIR. Directories named *.noindex are skipped; or add it in System Settings > Spotlight > Search Privacy."
		fi
	else
		ok "Spotlight: skips $DIR (.noindex)."
	fi

	tmutil addexclusion -p "$DIR" >/dev/null 2>&1 && ok "Time Machine: $DIR excluded from backups." || true

	if [ -n "$EXTERNAL_VOLUME" ]; then
		defaults write /Library/Preferences/SystemConfiguration/autodiskmount AutomountDisksWithoutUserLogin -bool true
		ok "External disks are mounted at boot, without anyone logging in."
	fi

	FW=/usr/libexec/ApplicationFirewall/socketfilterfw
	if [ -x "$FW" ] && "$FW" --getglobalstate 2>/dev/null | grep -qi "enabled"; then
		"$FW" --add "$BIN_DIR/bazel-remote" >/dev/null 2>&1 || true
		"$FW" --unblockapp "$BIN_DIR/bazel-remote" >/dev/null 2>&1 || true
		ok "Firewall: incoming connections to bazel-remote allowed."
	fi
fi

# MARK: start

step "Starting"

launchctl bootstrap "$DOMAIN" "$PLIST" || die "launchctl failed to load $PLIST"
launchctl bootstrap "$DOMAIN" "$WATCHDOG_PLIST" || warn "Could not start the watchdog."

STATUS_URL="http://127.0.0.1:$PORT/status"
for i in $(seq 60); do
	code=$(curl -s -o /dev/null -m 2 -w '%{http_code}' "$STATUS_URL" || true)
	[ "$code" != "000" ] && break
	sleep 1
done
if [ "$code" = "000" ]; then
	tail -n 20 "$LOG_DIR/bazel-remote.log" >&2 || true
	die "bazel-remote did not start, see the log above and $LOG_DIR/bazel-remote.log"
fi
ok "Running, responding after ${i}s."

# A write and read back of a CAS blob and an AC entry, like ccache and
# xcode-cas-proxy do.
if [ -z "$HTPASSWD" ]; then
	tmp="$(mktemp -d)"
	head -c 1024 /dev/urandom >"$tmp/blob"
	hash=$(shasum -a 256 "$tmp/blob" | cut -d' ' -f1)
	base="http://127.0.0.1:$PORT"
	if curl -sf -m 10 -X PUT --data-binary @"$tmp/blob" "$base/cas/$hash" &&
		curl -sf -m 10 "$base/cas/$hash" -o "$tmp/back" && cmp -s "$tmp/blob" "$tmp/back" &&
		curl -sf -m 10 -X PUT --data-binary @"$tmp/blob" "$base/ac/$hash" &&
		curl -sf -m 10 "$base/ac/$hash" -o "$tmp/back" && cmp -s "$tmp/blob" "$tmp/back"; then
		ok "Write and read test passed."
	else
		warn "Write and read test failed, see $LOG_DIR/bazel-remote.log"
	fi
	rm -rf "$tmp"
else
	info "Skipped the write and read test, it needs a password."
fi

# MARK: summary

ips=$(for i in $(ipconfig getiflist 2>/dev/null); do ipconfig getifaddr "$i" 2>/dev/null; done | grep -v '^127\.' || true)
[ -n "$ips" ] || ips=$(hostname)
first_ip=$(echo "$ips" | head -1)

step "Done"
cat <<EOF
    Server:     $(echo "$ips" | sed "s|.*|http://&:$PORT|" | paste -sd ' ' -)
    Dashboard:  http://$first_ip:$PORT/stats   (hit rates, traffic, latency, cache size)
    Metrics:    http://$first_ip:$PORT/metrics (Prometheus)
    Logs:       $LOG_DIR/bazel-remote.log, $LOG_DIR/watchdog.log
    Manage:     ${CTL_LINK:-$BIN_DIR/bazel-remotectl} status | logs | restart | rollback

    ccache (ccache.conf or environment):
      remote_storage = http://$first_ip:$PORT|layout=bazel
    Xcode (on each Mac, from the package's client/ directory):
      ./install-xcode-cas-proxy.sh --remote http://$first_ip:$PORT
EOF
if [ ${#WARNINGS[@]} -gt 0 ]; then
	echo
	echo "${YELLOW}Warnings:${RESET}"
	for w in "${WARNINGS[@]}"; do echo "  ! $w"; done
fi
