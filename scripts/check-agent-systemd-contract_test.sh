#!/usr/bin/env bash
set -euo pipefail

repo_root=$(cd "$(dirname "$0")/.." && pwd)
checker="$repo_root/scripts/check-agent-systemd-contract.sh"

assert_rejected() {
	local setting=$1 diagnostic=$2 fixture output
	fixture=$(mktemp -d)
	cp "$repo_root/systemd/durpdeploy-agent.service" "$fixture"
	python3 - "$fixture/durpdeploy-agent.service" "$setting" <<'PY'
import pathlib
import sys

path = pathlib.Path(sys.argv[1])
text = path.read_text()
text = text.replace("[Service]\n", "[Service]\n" + sys.argv[2] + "\n", 1)
path.write_text(text)
PY
	if output=$(AGENT_SYSTEMD_UNIT="$fixture/durpdeploy-agent.service" \
		bash "$checker" 2>&1); then
		echo "agent systemd contract negative test: accepted $setting" >&2
		rm -rf "$fixture"
		exit 1
	fi
	if ! grep -Fq "$diagnostic" <<<"$output"; then
		printf 'agent systemd contract negative test: missing diagnostic %s\n%s\n' \
			"$diagnostic" "$output" >&2
		rm -rf "$fixture"
		exit 1
	fi
	rm -rf "$fixture"
}

assert_rejected 'CapabilityBoundingSet=CAP_SYS_ADMIN' 'forbidden capability grant'
assert_rejected 'CapabilityBoundingSet=cap_sys_admin' 'forbidden capability grant'
assert_rejected 'AmbientCapabilities=CAP_SYS_CHROOT' 'forbidden capability grant'
assert_rejected 'AmbientCapabilities=cap_sys_chroot' 'forbidden capability grant'
assert_rejected 'CapabilityBoundingSet=CAP_SETUID' 'forbidden capability grant'
assert_rejected 'CapabilityBoundingSet=cap_setgid' 'forbidden capability grant'
assert_rejected 'AmbientCapabilities=CAP_SETPCAP' 'forbidden capability grant'
assert_rejected 'AmbientCapabilities=cap_net_admin' 'forbidden capability grant'
assert_rejected 'Delegate=true' 'forbidden Delegate=true'
assert_rejected 'KillMode=process' 'forbidden KillMode override'
assert_rejected 'KillMode=none' 'forbidden KillMode override'
assert_rejected 'ProtectControlGroups=false' 'forbidden ProtectControlGroups=false'
assert_rejected 'RestrictNamespaces=false' 'forbidden RestrictNamespaces=false'
assert_rejected 'BindReadOnlyPaths=/data' 'forbidden BindReadOnlyPaths=/data'
assert_rejected 'BindReadOnlyPaths=/var/lib/durpdeploy' \
	'forbidden BindReadOnlyPaths=/var/lib/durpdeploy'
assert_rejected 'BindPaths=/var/run/docker.sock' 'forbidden docker.sock'
assert_rejected 'BindPaths=/run/podman/podman.sock' 'forbidden podman.sock'

comment_fixture=$(mktemp -d)
trap 'rm -rf "$comment_fixture"' EXIT
cp "$repo_root/systemd/durpdeploy-agent.service" "$comment_fixture"
python3 - "$comment_fixture/durpdeploy-agent.service" <<'PY'
import pathlib
import sys

path = pathlib.Path(sys.argv[1])
text = path.read_text().replace(
    "[Service]\n",
    "[Service]\n# CAP_SYS_ADMIN and /run/podman/podman.sock are forbidden\n",
    1,
)
path.write_text(text)
PY
export AGENT_SYSTEMD_UNIT="$comment_fixture/durpdeploy-agent.service"
bash "$checker" >/dev/null

cat > "$comment_fixture/systemd-analyze" <<'SH'
#!/bin/sh
if [ -n "$DIAGNOSTIC" ]; then echo "$DIAGNOSTIC" >&2; fi
exit "$VERIFY_STATUS"
SH
chmod +x "$comment_fixture/systemd-analyze"
export PATH="$comment_fixture:$PATH"
missing='durpdeploy-agent.service: Command /usr/local/bin/durpdeploy-agent is not executable: No such file or directory'
VERIFY_STATUS=0 DIAGNOSTIC='' bash "$checker" >/dev/null
VERIFY_STATUS=1 DIAGNOSTIC="$missing" bash "$checker" >/dev/null
for status in 0 1; do
	diagnostic='unit error'
	if [ "$status" = 1 ]; then diagnostic="$missing"$'\n'"$diagnostic"; fi
	if output=$(VERIFY_STATUS="$status" DIAGNOSTIC="$diagnostic" bash "$checker" 2>&1); then
		echo "agent systemd contract negative test: masked verifier error (status $status)" >&2
		exit 1
	fi
	grep -Fq 'unit error' <<<"$output"
done
if VERIFY_STATUS=1 DIAGNOSTIC='' bash "$checker" >/dev/null 2>&1; then
	echo 'agent systemd contract negative test: masked silent verifier failure' >&2
	exit 1
fi

printf '%s\n' 'agent systemd contract negative test: PASS'
