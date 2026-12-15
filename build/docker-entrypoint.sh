#!/bin/sh
# Container entrypoint: start the optional TLS sidecar (Bun) and, when
# configured, one bind-proxy per egress IP, then run the Aurora gateway.
#
# The sidecar is optional. Set AURORA_SIDECAR_ENABLED=false to skip it.
# Multi-IP: set AURORA_SIDECAR_BIND_IPS to a comma-separated list of local IPs
# (e.g. "203.0.113.10,203.0.113.11"). The entrypoint starts an Aurora
# bind-proxy for each on ports 8981+ and points the sidecar at them so requests
# egress from the matching provider bind_ip.
#
# Variables use the reserved SIDECAR namespace so they never collide with
# provider env-discovery prefixes.
set -eu

SIDECAR_ENABLED="${AURORA_SIDECAR_ENABLED:-true}"
SIDECAR_PORT="${AURORA_SIDECAR_PORT:-8090}"
SIDECAR_DIR="${AURORA_SIDECAR_DIR:-/opt/sidecar}"
BIND_IPS="${AURORA_SIDECAR_BIND_IPS:-}"
# Declared up front: the export below must also exist when no static IP list
# is given, otherwise the gateway cannot tell which proxies were started for
# it and re-binds every address itself.
BIND_PROXIES="${AURORA_SIDECAR_BIND_PROXIES:-}"
BASE_PROXY_PORT=8981

if [ -n "$BIND_IPS" ]; then
	port="$BASE_PROXY_PORT"
	old_ifs="$IFS"
	IFS=','
	for ip in $BIND_IPS; do
		ip="$(echo "$ip" | tr -d ' ')"
		[ -z "$ip" ] && continue
		BIND_IP="$ip" PROXY_LISTEN="127.0.0.1:${port}" /aurora bindproxy &
		if [ -n "$BIND_PROXIES" ]; then
			BIND_PROXIES="${BIND_PROXIES},${ip}:${port}"
		else
			BIND_PROXIES="${ip}:${port}"
		fi
		echo "bind-proxy started: ${ip} -> 127.0.0.1:${port}"
		port=$((port + 1))
	done
	IFS="$old_ifs"
	export AURORA_SIDECAR_BIND_PROXIES="$BIND_PROXIES"
fi

# The gateway publishes the live proxy set (it follows the providers' bind_ips,
# so addresses come and go at runtime) next to the other config files. The
# sidecar prefers that file over the static list above.
export AURORA_SIDECAR_BIND_PROXIES_FILE="${AURORA_SIDECAR_BIND_PROXIES_FILE:-/app/configs/sidecar-bind-proxies.json}"

if [ "$SIDECAR_ENABLED" = "true" ] && [ -f "$SIDECAR_DIR/adapter.js" ]; then
	/usr/local/bin/bun "$SIDECAR_DIR/adapter.js" &
	SIDECAR_PID=$!

	i=0
	while [ "$i" -lt 20 ]; do
		if /usr/local/bin/bun -e "process.exit((await fetch('http://127.0.0.1:${SIDECAR_PORT}/health')).ok ? 0 : 1)" >/dev/null 2>&1; then
			break
		fi
		i=$((i + 1))
		sleep 0.5
	done

	trap 'kill "$SIDECAR_PID" 2>/dev/null || true' TERM INT
fi

# Optional tunnel core for the VPN Support extension. The extension switches
# its selector through the Clash API and routes egress through the local SOCKS
# listeners defined here. When AURORA_SINGBOX_SOURCE is set and no rendered
# config exists yet, the endpoints the extension selected are rendered into
# one: SOCKS on 1080 (the address the extension binds providers to) plus
# 11001+ for the remaining nodes.
SINGBOX_CONFIG="${AURORA_SINGBOX_CONFIG:-}"
if [ -n "${AURORA_SINGBOX_SOURCE:-}" ] && [ ! -s "$SINGBOX_CONFIG" ]; then
	STATE="${AURORA_SINGBOX_STATE:-configs/extensions/vpn-support/vpn-support-state.json}"
	if [ -s "$STATE" ]; then
		python3 /opt/singbox/gen.py --state "$STATE" --source "$AURORA_SINGBOX_SOURCE" \
			--out "$SINGBOX_CONFIG" || echo "sing-box: config generation failed" >&2
	else
		echo "sing-box: no extension state at $STATE yet, starting without it" >&2
	fi
fi
if [ -n "$SINGBOX_CONFIG" ] && [ -f "$SINGBOX_CONFIG" ]; then
	# A leftover sing-box from a previous failed start keeps 1080 bound and
	# makes the new one die silently, leaving every egress exit unreachable.
	# Reap it first so a restart always yields a listening core.
	for pid_dir in /proc/[0-9]*; do
		pid="${pid_dir#/proc/}"
		[ "$pid" = "$$" ] && continue
		if tr '\0' ' ' < "$pid_dir/cmdline" 2>/dev/null | grep -q '^/usr/local/bin/sing-box run'; then
			kill "$pid" 2>/dev/null || true
			sleep 0.2
			kill -9 "$pid" 2>/dev/null || true
		fi
	done

	/usr/local/bin/sing-box run -c "$SINGBOX_CONFIG" &
	SINGBOX_PID=$!

	# Fail loudly when the core cannot bind instead of leaving providers on a
	# dead socks5://127.0.0.1:1080.
	i=0
	while [ "$i" -lt 20 ]; do
		if ! kill -0 "$SINGBOX_PID" 2>/dev/null; then
			echo "sing-box: exited during startup (port 1080 busy or bad config)" >&2
			break
		fi
		if curl -s -m 1 -o /dev/null http://127.0.0.1:9090/version; then
			break
		fi
		i=$((i + 1))
		sleep 0.5
	done
	if kill -0 "$SINGBOX_PID" 2>/dev/null; then
		trap 'kill "$SINGBOX_PID" "${SIDECAR_PID:-}" 2>/dev/null || true' TERM INT
		echo "sing-box: core is up"
		# Providers are pinned to socks5://127.0.0.1:1080, so a dead first
		# endpoint degrades every egress request. Report it; never restart
		# the core from here - a probe failure (403 from the probe target, a
		# slow node) must not put the gateway into a restart loop.
		if [ -n "${AURORA_SINGBOX_SOURCE:-}" ]; then
			probe="$(python3 - "$SINGBOX_CONFIG" <<'PROBE'
import json, sys
cfg = json.load(open(sys.argv[1]))
probe = next((o for o in cfg["outbounds"] if o.get("tag") == "vpn-1"), {})
print("%s:%s" % (probe.get("server", ""), probe.get("server_port", "")))
PROBE
)"
			if [ -n "$probe" ] && [ "$probe" != ":" ] &&
				! curl -s -m 8 -o /dev/null --socks5-hostname 127.0.0.1:1080 https://api.ipify.org; then
				echo "sing-box: warning: first endpoint $probe did not answer a probe;" \
					"rerun the generator with --dead $probe to exclude it" >&2
			fi
		fi
	else
		echo "sing-box: core is NOT running, egress exits are unavailable" >&2
	fi
fi

# Run the gateway in the background so the extension seeder can talk to its
# admin API, then hand the pid back to the container runtime.
/aurora "$@" &
GATEWAY_PID=$!
trap 'kill "$GATEWAY_PID" "${SIDECAR_PID:-}" 2>/dev/null || true' TERM INT
/usr/local/bin/seed-extensions.sh || true
wait "$GATEWAY_PID"
