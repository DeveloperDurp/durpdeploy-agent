#!/usr/bin/env bash
set -euo pipefail

root=${AGENT_CONTAINER_CONTRACT_ROOT:-.}
image=${AGENT_CONTAINER_IMAGE:-localhost/durpdeploy-agent:contract}
runtime=${AGENT_CONTAINER_CONTRACT_RUNTIME:-podman}
case "$runtime" in docker|podman) ;; *) echo 'unsupported contract runtime' >&2; exit 1 ;; esac
state_volume="durpdeploy-agent-contract-state-$$"
trap '"$runtime" volume rm -f "$state_volume" >/dev/null 2>&1 || true' EXIT

require_file() {
	if [ ! -f "$root/$1" ]; then
		echo "agent container contract: missing $1" >&2
		exit 1
	fi
}

require_text() {
	local file=$1 text=$2 description=$3
	if ! grep -Fq -- "$text" "$root/$file"; then
		echo "agent container contract: $description" >&2
		exit 1
	fi
}

forbid_text() {
	local file=$1 text=$2 description=$3
	if grep -Fqi -- "$text" "$root/$file"; then
		echo "agent container contract: $description" >&2
		exit 1
	fi
}

forbid_pattern() {
	local file=$1 pattern=$2 description=$3
	if grep -Eqi -- "$pattern" "$root/$file"; then
		echo "agent container contract: $description" >&2
		exit 1
	fi
}

require_file Dockerfile
require_file Makefile
require_file bootstrap/listener.go
require_file bootstrap/commit.go
require_file executor/executor.go
require_file executor/sandbox_linux.go
require_text Dockerfile 'USER 10001' \
	'agent image must use the preselected service identity'
require_text Dockerfile 'DURPDEPLOY_AGENT_EXECUTION_BOUNDARY=service' \
	'agent image must activate the service execution boundary'
require_text Dockerfile 'VOLUME ["/var/lib/durpdeploy-agent", "/tmp"]' \
	'agent image must declare writable state and temporary volumes'
require_text Makefile 'build:' 'Make must build the agent binary'
require_text Makefile 'container:' 'Make must build the agent image'
require_text Makefile '--read-only' \
	'agent-run must use a read-only image root'
require_text bootstrap/listener.go \
	'mux.HandleFunc(agentproto.ServerInitPath, listener.serverInit)' \
	'agent bootstrap must expose only the server-init pairing route'
forbid_text bootstrap/listener.go 'BootstrapPath' \
	'agent bootstrap must not restore the code-bearing GET route'
forbid_text bootstrap/listener.go '"/agent/v1/bootstrap"' \
	'agent bootstrap must not restore the code-bearing GET route'
if [ -e "$root/agent-entrypoint.sh" ]; then
	echo 'agent container contract: capability entrypoint remains' >&2
	exit 1
fi
for file in Dockerfile Makefile compose.yml \
	compose.example.yml; do
	forbid_pattern "$file" \
		'setpriv|--cap-add|ambient-caps|inh-caps|CAP_(SETUID|SETGID|SETPCAP)' \
		"$file contains a capability bootstrap"
	forbid_text "$file" 'SYS_ADMIN' "$file requires SYS_ADMIN"
	forbid_text "$file" 'SYS_CHROOT' "$file requires SYS_CHROOT"
	forbid_text "$file" 'apparmor=unconfined' \
		"$file disables the default AppArmor boundary"
done
if grep -Eqi 'chroot|syscall\.Mount|\.Chroot|SysProcAttr\.Credential' \
	"$root/executor/executor.go" "$root/executor/sandbox_linux.go"; then
	echo 'agent container contract: executor source changes privileges' >&2
	exit 1
fi
for file in compose.yml compose.example.yml; do
	require_text "$file" 'read_only: true' \
		"$file must use a read-only image root"
	require_text "$file" 'cap_drop: [ALL]' \
		"$file must drop all capabilities by default"
	require_text "$file" 'user: "10001:10001"' \
		"$file must use the preselected service identity"
	require_text "$file" 'no-new-privileges:true' \
		"$file must enable no-new-privileges"
	forbid_text "$file" 'privileged: true' "$file enables privileged mode"
	forbid_pattern "$file" "pid:[[:space:]]*['\"]?host['\"]?" \
		"$file shares the host PID namespace"
	forbid_pattern "$file" "network_mode:[[:space:]]*['\"]?host['\"]?" \
		"$file shares the host network"
	forbid_pattern "$file" "read_only:[[:space:]]*['\"]?false['\"]?" \
		"$file permits a writable image root"
	forbid_text "$file" '/data:/data' "$file mounts server data"
	forbid_text "$file" '/var/run/docker.sock' \
		"$file mounts a container socket"
done
forbid_text compose.yml '/sys/fs/cgroup' \
	'agent compose mounts the host cgroup filesystem'
forbid_text compose.example.yml '/sys/fs/cgroup' \
	'agent example mounts the host cgroup filesystem'
require_text bootstrap/listener.go 'ClientAuth:   tls.RequestClientCert,' \
	'agent bootstrap TLS must request the server client certificate'
require_text bootstrap/commit.go \
	'len(request.TLS.PeerCertificates) != 1' \
	'server-init must reject requests without exactly one client certificate'
require_text bootstrap/commit.go \
	'serverPin != pairRequest.ServerPin' \
	'server-init must bind the request server pin to the mTLS peer certificate'

make_output() {
	local target=$1 output
	if ! output=$(make -s -C "$root" -n "$target" 2>&1); then
		echo "agent container contract: Makefile must define a working $target target" >&2
		exit 1
	fi
	printf '%s\n' "$output"
}

agent_run=$(make_output agent-run)
if ! grep -Fq -- '--publish 23187:23187' <<<"$agent_run"; then
	echo 'agent container contract: agent-run must publish 23187:23187' >&2
	exit 1
fi

dev=$(make_output dev)
if [ "$(grep -Fc -- 'podman build' <<<"$dev")" -ne 1 ] || \
	[ "$(grep -Fc -- 'podman run' <<<"$dev")" -ne 1 ]; then
	echo 'agent container contract: dev must delegate one build and one run to agent-run' >&2
	exit 1
fi
if ! grep -Fq -- '--publish 23188:23187' <<<"$dev"; then
	echo 'agent container contract: dev must publish host port 23188 to 23187' >&2
	exit 1
fi
if ! grep -Fq -- '--volume durpdeploy-agent-state:/var/lib/durpdeploy-agent' \
	<<<"$dev"; then
	echo 'agent container contract: dev must preserve the named agent state volume' >&2
	exit 1
fi

dev_override=$(make -s -C "$root" -n AGENT_PORT=12044 dev)
if ! grep -Fq -- '--publish 12044:23187' <<<"$dev_override"; then
	echo 'agent container contract: AGENT_PORT override must reach dev' >&2
	exit 1
fi
dev_environment_override=$(AGENT_PORT=13044 make -s -C "$root" -n dev)
if ! grep -Fq -- '--publish 13044:23187' <<<"$dev_environment_override"; then
	echo 'agent container contract: environment AGENT_PORT override must reach dev' >&2
	exit 1
fi
state_override=$(make -s -C "$root" -n \
	AGENT_STATE_VOLUME=durpdeploy-agent-dev-test dev)
if ! grep -Fq -- \
	'--volume durpdeploy-agent-dev-test:/var/lib/durpdeploy-agent' \
	<<<"$state_override"; then
	echo 'agent container contract: AGENT_STATE_VOLUME override must reach dev' >&2
	exit 1
fi

source "$root/scripts/build_metadata.sh"
case "${AGENT_CONTAINER_CONTRACT_PREBUILT:-false}" in
  false)
    "$runtime" build --build-arg BUILD_VERSION="$BUILD_VERSION" \
      --build-arg BUILD_COMMIT="$BUILD_COMMIT" \
      --build-arg BUILD_NUMBER="$BUILD_NUMBER" \
      --build-arg BUILD_MODIFIED="$BUILD_MODIFIED" \
      -f "$root/Dockerfile" -t "$image" "$root"
    ;;
  true) "$runtime" image inspect "$image" > /dev/null ;;
  *) echo 'invalid prebuilt contract setting' >&2; exit 1 ;;
esac

for label in "org.opencontainers.image.version=$BUILD_VERSION" \
	"org.opencontainers.image.revision=$BUILD_COMMIT" \
	"info.durpdeploy.build-number=$BUILD_NUMBER"; do
	key=${label%%=*}
	[[ $("$runtime" image inspect --format "{{ index .Config.Labels \"$key\" }}" "$image") == "${label#*=}" ]]
done
identity="durpdeploy-agent $BUILD_VERSION (build $BUILD_NUMBER, commit $BUILD_COMMIT"
[[ "$BUILD_MODIFIED" == false ]] || identity+=', modified'
identity+=')'
for argument in version --version -v; do
	output=$("$runtime" run --rm --read-only --network none \
		--security-opt no-new-privileges:true --cap-drop ALL \
		--env DURPDEPLOY_AGENT_CONTAINER_ENABLED=invalid "$image" "$argument")
	[[ "$output" == "$identity" ]]
done

if [ "$("$runtime" image inspect --format '{{.Config.User}}' "$image")" != 10001 ]; then
	echo 'agent container contract: image user is not the service identity' >&2
	exit 1
fi
if [ "$("$runtime" image inspect --format '{{json .Config.ExposedPorts}}' "$image")" != null ]; then
	echo 'agent container contract: image must not expose a port' >&2
	exit 1
fi
if "$runtime" image inspect --format '{{range .Config.Env}}{{println .}}{{end}}' "$image" | \
	grep -Eq '^DURPDEPLOY_(SECRET_KEY|DB)='; then
	echo 'agent container contract: image includes server storage or secret configuration' >&2
	exit 1
fi

# The quoted script executes inside the image; its variables must expand there.
# shellcheck disable=SC2016
"$runtime" run --rm --read-only --security-opt no-new-privileges:true \
	--cap-drop ALL \
	--memory 512m --cpus 1.0 --pids-limit 128 \
	--tmpfs /tmp:size=64m,mode=1777 \
	--volume "$state_volume:/var/lib/durpdeploy-agent" \
	--entrypoint /bin/sh "$image" -ceu '
	test -w /var/lib/durpdeploy-agent
	test -w /tmp
	test ! -w /
	command -v bash
	if command -v curl; then exit 1; fi
	command -v docker
	command -v podman
	test ! -e /usr/local/bin/durpdeploy
	test ! -e /data
	test ! -S /var/run/docker.sock
	test "$(id -u)" = 10001
	test ! -w /usr
	printf private > /var/lib/durpdeploy-agent/service-private
	chmod 0600 /var/lib/durpdeploy-agent/service-private
	for capability_set in CapInh CapPrm CapEff CapBnd CapAmb; do
		test "$(grep "^$capability_set:" /proc/self/status | tr -s "[:space:]" " " | cut -d " " -f 2)" = 0000000000000000
	done
	test "$(grep "^NoNewPrivs:" /proc/self/status | tr -s "[:space:]" " " | cut -d " " -f 2)" = 1
	cat > /tmp/runner-probe.sh <<"EOF"
test "$(id -u)" = 10001
test -r /var/lib/durpdeploy-agent/service-private
test ! -w /usr
test ! -w /
	for capability_set in CapInh CapPrm CapEff CapBnd CapAmb; do
		test "$(grep "^$capability_set:" /proc/self/status | tr -s "[:space:]" " " | cut -d " " -f 2)" = 0000000000000000
	done
	test "$(grep "^NoNewPrivs:" /proc/self/status | tr -s "[:space:]" " " | cut -d " " -f 2)" = 1
	test "$(cat /sys/fs/cgroup/memory.max)" = 536870912
	test "$(cat /sys/fs/cgroup/pids.max)" = 128
	test "$(cat /sys/fs/cgroup/cpu.max)" = "100000 100000"
EOF
	chmod 0755 /tmp/runner-probe.sh
	/bin/bash -eu /tmp/runner-probe.sh
'

help=$("$runtime" run --rm --read-only \
	--security-opt no-new-privileges:true \
	--cap-drop ALL \
	--tmpfs /tmp:size=64m,mode=1777 \
	"$image" --help)
for required in DURPDEPLOY_AGENT_LISTEN_ADDR DURPDEPLOY_AGENT_STATE_DIR \
	DURPDEPLOY_AGENT_VERSION; do
	grep -Fq "$required" <<<"$help" || {
		echo "agent container contract: help omits $required" >&2
		exit 1
	}
done
if grep -Fq 'DURPDEPLOY_AGENT_SERVER_URL' <<<"$help"; then
	echo 'agent container contract: help exposes manual server configuration' >&2
	exit 1
fi

printf '%s\n' 'agent container contract: PASS'
