#!/bin/bash
#
# Installs xcode-cas-proxy as a LaunchAgent for the current user, so that it
# starts at login and is restarted if it exits. clang fails the build if the
# caching service is configured but not running, so it must always run.
#
# Usage:
#   install.sh --remote http://cache.example.com:8080 [--namespace NAME] [--binary PATH]
#   install.sh --uninstall

set -euo pipefail

LABEL="dev.xcode-cas-proxy"
INSTALL_DIR="$HOME/Library/Application Support/xcode-cas-proxy"
PLIST="$HOME/Library/LaunchAgents/$LABEL.plist"
LOG="$HOME/Library/Logs/xcode-cas-proxy.log"
SOCKET="$HOME/Library/Caches/xcode-cas-proxy/cas.sock"
DOMAIN="gui/$(id -u)"

remote=""
namespace=""
binary=""
uninstall=false

while [ $# -gt 0 ]; do
	case "$1" in
	--remote) remote="$2"; shift 2 ;;
	--namespace) namespace="$2"; shift 2 ;;
	--binary) binary="$2"; shift 2 ;;
	--uninstall) uninstall=true; shift ;;
	*) echo "unknown argument: $1" >&2; exit 2 ;;
	esac
done

# Stop the running agent, if any.
launchctl bootout "$DOMAIN/$LABEL" 2>/dev/null || true

if $uninstall; then
	rm -f "$PLIST"
	rm -rf "$INSTALL_DIR"
	echo "Uninstalled. Remove COMPILATION_CACHE_REMOTE_SERVICE_PATH from your Xcode settings," \
		"builds fail while it points to a service that is not running."
	exit 0
fi

if [ -z "$remote" ]; then
	echo "--remote is required" >&2
	exit 2
fi

if [ -z "$binary" ]; then
	binary="$(cd "$(dirname "$0")" && pwd)/xcode-cas-proxy"
fi
if [ ! -x "$binary" ]; then
	echo "xcode-cas-proxy binary not found at $binary, pass --binary" >&2
	exit 1
fi

mkdir -p "$INSTALL_DIR" "$(dirname "$PLIST")" "$(dirname "$LOG")"
cp "$binary" "$INSTALL_DIR/xcode-cas-proxy"

# Escape for XML.
xml() { sed -e 's/&/\&amp;/g' -e 's/</\&lt;/g' -e 's/>/\&gt;/g' <<<"$1"; }

cat >"$PLIST" <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>$LABEL</string>
	<key>ProgramArguments</key>
	<array>
		<string>$(xml "$INSTALL_DIR/xcode-cas-proxy")</string>
		<string>-socket</string>
		<string>$(xml "$SOCKET")</string>
		<string>-remote</string>
		<string>$(xml "$remote")</string>
		<string>-namespace</string>
		<string>$(xml "$namespace")</string>
	</array>
	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<true/>
	<!-- Restart quickly: builds fail while it is not running. -->
	<key>ThrottleInterval</key>
	<integer>1</integer>
	<key>ProcessType</key>
	<string>Interactive</string>
	<key>StandardOutPath</key>
	<string>$(xml "$LOG")</string>
	<key>StandardErrorPath</key>
	<string>$(xml "$LOG")</string>
</dict>
</plist>
EOF
# The URL may contain credentials.
chmod 600 "$PLIST"

launchctl bootstrap "$DOMAIN" "$PLIST"

for _ in $(seq 50); do
	[ -S "$SOCKET" ] && break
	sleep 0.1
done
if [ ! -S "$SOCKET" ]; then
	echo "xcode-cas-proxy did not start, see $LOG" >&2
	exit 1
fi

cat <<EOF
xcode-cas-proxy is running, logging to $LOG.

Add these build settings in Xcode (or an xcconfig file):

  COMPILATION_CACHE_ENABLE_CACHING = YES
  COMPILATION_CACHE_REMOTE_SERVICE_PATH = \$(HOME)/Library/Caches/xcode-cas-proxy/cas.sock
EOF
