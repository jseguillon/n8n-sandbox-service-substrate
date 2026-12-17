#!/usr/bin/env bash
# End-to-end smoke on an ephemeral GitHub-hosted CI runner; never use a local kubeconfig.
set -euo pipefail
umask 077

[[ ${GITHUB_ACTIONS:-} == true && ${RUNNER_ENVIRONMENT:-} == github-hosted ]] || {
	echo 'This test requires an ephemeral GitHub-hosted Actions runner.' >&2
	exit 1
}
root=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
cd "$root"
work=$(mktemp -d)
artifacts="${RUNNER_TEMP:?}/substrate-kind-diagnostics"
mkdir -p "$artifacts"
export KUBECONFIG="$work/kubeconfig"
export KIND_CLUSTER="n8n-remote-${GITHUB_RUN_ID}-${GITHUB_RUN_ATTEMPT}"
export SERVICE_NS=sandbox-system ATESPACE=ci-workspaces ACTOR_TEMPLATE=ci-stock-rootfs ATE_WORKLOAD=ci-n8n-workspaces
export ATE_API_ENDPOINT=api.ate-system.svc:443 ATE_TOKEN_AUDIENCE=api.ate-system.svc
export ROUTER_CONNECT_ORIGIN=https://atenet-router.ate-system.svc:8444
export RUNNER_REGISTRATION_SECRET=runner-ci-registration RUNNER_TLS_SECRET=runner-ci-tls
export RUNNER_ID=substrate-remote-runner-0 KIND_IMAGE_REGISTRY=localhost:5001
ate_version=v1.0.1
ate_images=ghcr.io/agent-substrate/substrate
worker_ns=sandbox-workers
api_dns="sandbox-api.$SERVICE_NS.svc"
runner_dns="substrate-remote-runner-0.substrate-remote-runner.$SERVICE_NS.svc"
context="kind-$KIND_CLUSTER"
forward_pid=

k() { kubectl --context "$context" "$@"; }
ate() { "$work/kubectl-ate" --kubeconfig "$KUBECONFIG" --context "$context" "$@"; }
cleanup() {
	local code=$?
	trap - EXIT
	if ! collect_diagnostics "$code"; then
		echo 'Diagnostic sanitization failed; omitting the archive.' >&2
		rm -rf -- "$artifacts"
	fi
	if [[ -n $forward_pid ]]; then kill "$forward_pid" 2>/dev/null || true; fi
	if [[ -s $KUBECONFIG ]]; then
		if ((code != 0)); then
			k get pods -A -o wide || true
			k -n "$SERVICE_NS" logs deployment/substrate-remote-adapter --tail=80 || true
			k -n "$SERVICE_NS" logs statefulset/substrate-remote-runner --tail=80 || true
			k -n ate-system get svc,pods -o wide || true
		fi
		kind delete cluster --name "$KIND_CLUSTER" --kubeconfig "$KUBECONFIG" || true
	fi
	rm -rf -- "$work"
	exit "$code"
}
trap cleanup EXIT
# Record only disposable CI diagnostics, not the kubeconfig, Secret manifests or TLS files.
collect_diagnostics() {
	local code=$1
	printf 'exit_code=%s\n' "$code" >"$artifacts/result.txt"
	if [[ -s $KUBECONFIG ]]; then
		timeout 90s kind export logs "$artifacts/kind" --name "$KIND_CLUSTER" >"$artifacts/kind-export.log" 2>&1 || true
		k get pods -A -o wide >"$artifacts/pods.txt" 2>&1 || true
		k get events -A --sort-by=.metadata.creationTimestamp >"$artifacts/events.txt" 2>&1 || true
		for workload in deployment/sandbox-api deployment/substrate-remote-adapter statefulset/substrate-remote-runner; do
			k -n "$SERVICE_NS" logs "$workload" --all-containers=true --timestamps >"$artifacts/${workload#*/}.log" 2>&1 || true
		done
		k -n ate-system logs deployment/atenet-router --all-containers=true --timestamps >"$artifacts/atenet-router.log" 2>&1 || true
	fi
	cp -- "$work/port-forward.log" "$artifacts/port-forward.log" 2>/dev/null || true
	# Do not pass keys as process arguments or leave a copy in the artifact.
	CI_EPHEMERAL_SECRETS="${api_key:-} ${runner_key:-} ${registration:-} ${adapter_key:-}" python3 - "$artifacts" <<'PY'
import os
from pathlib import Path
import re
import sys

secrets = [x.encode() for x in os.environ.get("CI_EPHEMERAL_SECRETS", "").split() if x]
for path in Path(sys.argv[1]).rglob("*"):
    if path.is_symlink():
        path.unlink()
        continue
    if not path.is_file():
        continue
    if path.suffix not in {".log", ".txt", ".json", ".ndjson"}:
        path.unlink()
        continue
    data = path.read_bytes()
    for secret in secrets:
        data = data.replace(secret, b"[REDACTED]")
    data = re.sub(rb"-----BEGIN [^-\r\n]*PRIVATE KEY-----.*?-----END [^-\r\n]*PRIVATE KEY-----", b"[REDACTED PRIVATE KEY]", data, flags=re.S)
    data = re.sub(rb"eyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+", b"[REDACTED JWT]", data)
    path.write_bytes(data)
PY
}

wait_for() {
	local label=$1 limit=$2 deadline=$((SECONDS + $2))
	shift 2
	until "$@"; do
		if ((SECONDS >= deadline)); then
			echo "Timed out after ${limit}s: $label" >&2
			exit 1
		fi
		sleep 2
	done
}

echo '::group::Bootstrap Kind and ATE'
git clone -q --depth 1 --branch "$ate_version" https://github.com/agent-substrate/substrate.git "$work/substrate"
(
	cd "$work/substrate"
	KIND_CLUSTER_NAME="$KIND_CLUSTER" KIND_REGISTRY_PORT=5001 IP_FAMILY=ipv4 bash hack/create-kind-cluster.sh
	go build -o "$work/kubectl-ate" ./cmd/kubectl-ate
	go run ./cmd/ate-setup --no-dev-env --kubeconfig "$KUBECONFIG" --context "$context" \
		deploy ate-system --kind --kind-cluster-name "$KIND_CLUSTER" --namespace ate-system \
		--image-repo "$ate_images" --image-tag "$ate_version" --sandbox-classes=gvisor \
		--credential-provider='{"enabled":false}' \
		--ingress-allowed-spiffe-ids="spiffe://cluster.local/ns/$SERVICE_NS/sa/substrate-remote-runner" \
		--rollout-timeout 8m
)
k -n ate-system wait --for=condition=complete job/rustfs-bucket-init --timeout=3m
k create namespace "$SERVICE_NS"
k label namespace "$SERVICE_NS" ate.dev/api-access=true
k create namespace "$worker_ns"
k label namespace "$worker_ns" pod-security.kubernetes.io/enforce=privileged
worker_digest=$(crane digest "$ate_images/ateworker-gvisor:$ate_version")
k -n "$worker_ns" create -f - <<YAML
apiVersion: ate.dev/v1
kind: WorkerPool
metadata:
  name: $ATE_WORKLOAD
  labels: {workload: $ATE_WORKLOAD}
spec:
  replicas: 1
  workerImage: $ate_images/ateworker-gvisor:$ate_version@$worker_digest
  sandboxClasses:
    - {name: gvisor}
  template:
    nodeSelector: {kubernetes.io/arch: amd64}
    resources:
      requests: {cpu: "1", memory: 4Gi}
      limits: {cpu: "3", memory: 4Gi}
YAML
ate create atespace "$ATESPACE"
envsubst <docs/examples/substrate-remote/access-policy.yaml | ate create access-policy --atespace "$ATESPACE" --filename -
echo '::endgroup::'

echo '::group::Build the stock daemon and deploy the sandbox API'
image="$KIND_IMAGE_REGISTRY/n8n-ci/workspace:smoke"
docker build -f Dockerfile.sandbox -t "$image" .
docker push "$image"
export SANDBOX_IMAGE="$image@$(crane digest "$image")"
envsubst <docs/examples/substrate-remote/actor-template.yaml | ate --preview create actor-template --filename -
api_image="$KIND_IMAGE_REGISTRY/n8n-ci/sandbox-api:smoke"
docker build -f Dockerfile.api -t "$api_image" .
docker push "$api_image"
api_image="$api_image@$(crane digest "$api_image")"

bash scripts/bootstrap-mtls.sh --out-dir "$work/tls" --api-san "$api_dns" --control-sans "$runner_dns"
adapter_dns="substrate-remote-adapter.$SERVICE_NS.svc"
openssl req -new -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -subj "/CN=$adapter_dns" \
	-keyout "$work/adapter.key" -out "$work/adapter.csr" 2>/dev/null
printf 'subjectAltName=DNS:%s\nextendedKeyUsage=serverAuth\n' "$adapter_dns" >"$work/adapter.ext"
openssl x509 -req -in "$work/adapter.csr" -CA "$work/tls/ca.crt" -CAkey "$work/tls/ca.key" -CAcreateserial \
	-days 1 -extfile "$work/adapter.ext" -out "$work/adapter.crt" 2>/dev/null

api_key=$(openssl rand -hex 32)
runner_key=$(openssl rand -hex 32)
registration=$(openssl rand -hex 32)
adapter_key=$(openssl rand -hex 32)
k -n "$SERVICE_NS" create secret generic substrate-remote-auth --from-literal=token="$adapter_key"
k -n "$SERVICE_NS" create secret generic substrate-remote-tls \
	--from-file=ca.crt="$work/tls/ca.crt" --from-file=tls.crt="$work/adapter.crt" --from-file=tls.key="$work/adapter.key"
k -n "$SERVICE_NS" create secret generic "$RUNNER_TLS_SECRET" --from-file="$work/tls/runner"
k -n "$SERVICE_NS" create secret generic api-ci-tls --from-file="$work/tls/api"
cat >"$work/runner.env" <<ENV
SANDBOX_RUNNER_API_KEYS=$runner_key
SANDBOX_RUNNER_API_GRPC_ADDR=$api_dns:9090
SANDBOX_RUNNER_REGISTRATION_TOKEN=$registration
SANDBOX_RUNNER_REGISTRATION_GRPC_CA_FILE=/runner-tls/ca.crt
SANDBOX_RUNNER_REGISTRATION_GRPC_CERT_FILE=/runner-tls/grpc-client.crt
SANDBOX_RUNNER_REGISTRATION_GRPC_KEY_FILE=/runner-tls/grpc-client.key
SANDBOX_RUNNER_CONTROL_GRPC_TLS_CERT_FILE=/runner-tls/control-grpc-server.crt
SANDBOX_RUNNER_CONTROL_GRPC_TLS_KEY_FILE=/runner-tls/control-grpc-server.key
SANDBOX_RUNNER_CONTROL_GRPC_TLS_CLIENT_CA_FILE=/runner-tls/ca.crt
ENV
cat >"$work/api.env" <<ENV
SANDBOX_API_KEYS=$api_key
SANDBOX_API_RUNNER_API_KEY=$runner_key
SANDBOX_API_RUNNER_REGISTRATION_TOKEN=$registration
SANDBOX_API_IDLE_STOP_AFTER=18s
SANDBOX_API_IDLE_SWEEP_INTERVAL=2s
SANDBOX_API_ACTIVITY_WRITE_INTERVAL=1s
SANDBOX_API_GRPC_TLS_CERT_FILE=/api-tls/grpc-server.crt
SANDBOX_API_GRPC_TLS_KEY_FILE=/api-tls/grpc-server.key
SANDBOX_API_GRPC_TLS_CLIENT_CA_FILE=/api-tls/ca.crt
SANDBOX_API_RUNNER_CONTROL_GRPC_TLS_CA_FILE=/api-tls/ca.crt
SANDBOX_API_RUNNER_CONTROL_GRPC_TLS_CERT_FILE=/api-tls/control-grpc-api-client.crt
SANDBOX_API_RUNNER_CONTROL_GRPC_TLS_KEY_FILE=/api-tls/control-grpc-api-client.key
ENV
k -n "$SERVICE_NS" create secret generic "$RUNNER_REGISTRATION_SECRET" --from-env-file="$work/runner.env"
k -n "$SERVICE_NS" create secret generic api-ci-env --from-env-file="$work/api.env"
k -n "$SERVICE_NS" create -f - <<YAML
apiVersion: v1
kind: Service
metadata: {name: sandbox-api}
spec:
  selector: {app: sandbox-api}
  ports:
    - {name: http, port: 8080}
    - {name: registration, port: 9090}
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: sandbox-api}
spec:
  replicas: 1
  selector:
    matchLabels: {app: sandbox-api}
  template:
    metadata:
      labels: {app: sandbox-api}
    spec:
      containers:
        - name: api
          image: "$api_image"
          imagePullPolicy: IfNotPresent
          envFrom:
            - secretRef: {name: api-ci-env}
          volumeMounts:
            - {name: tls, mountPath: /api-tls, readOnly: true}
          readinessProbe:
            httpGet: {path: /healthz, port: 8080}
      volumes:
        - name: tls
          secret: {secretName: api-ci-tls}
YAML
k -n "$SERVICE_NS" rollout status deployment/sandbox-api --timeout=90s
echo '::endgroup::'

worker_ready() {
	ate get workers --namespace "$worker_ns" --selector "workload=$ATE_WORKLOAD" -o json |
		jq -e 'any(.workers[]?; .status.state == "WORKER_STATE_ACTIVE")' >/dev/null
}
wait_for 'gVisor worker' 240 worker_ready
make substrate-remote-kind
k -n "$SERVICE_NS" port-forward --address 127.0.0.1 service/sandbox-api 18080:8080 >"$work/port-forward.log" 2>&1 &
forward_pid=$!
api_url=http://127.0.0.1:18080
printf 'X-Api-Key: %s\n' "$api_key" >"$work/api-header"
api() { curl --noproxy '*' -fsS --max-time 180 -H @"$work/api-header" "$@"; }
runner_ready() {
	api "$api_url/admin/runners" 2>/dev/null |
		jq -e --arg runner "$RUNNER_ID" 'any(.runners[]?; .id == $runner and .healthy and (.cordoned | not))' >/dev/null
}
wait_for 'remote runner registration' 100 runner_ready

echo '::group::Verify per-Actor routing over ATE mTLS CONNECT'
request() {
	local step=$1 status curl_rc=0
	shift
	printf '==> %s\n' "$step" >&2
	status=$(curl --noproxy '*' -sS --max-time 180 -H @"$work/api-header" \
		-o "$artifacts/$step.log" -w '%{http_code}' "$@") || curl_rc=$?
	printf '%s: HTTP %s, curl exit %s\n' "$step" "$status" "$curl_rc" | tee -a "$artifacts/steps.txt" >&2
	if ((curl_rc != 0)) || [[ ! $status =~ ^2[0-9][0-9]$ ]]; then
		echo "::error::HTTP request failed at $step; see the Kind diagnostics artifact." >&2
		return 1
	fi
}
assert_equal() {
	local step=$1 expected=$2 actual=$3
	if [[ $actual != "$expected" ]]; then
		printf '::error::%s: expected %q, got %q\n' "$step" "$expected" "$actual" >&2
		return 1
	fi
	printf 'PASS: %s\n' "$step"
}
create() {
	local side=$1
	request "create-$side" -H 'Content-Type: application/json' --data '{"egress":"none"}' "$api_url/sandboxes"
	jq -er 'select(.egress=="none") | .id | select(type=="string" and length>0)' "$artifacts/create-$side.log" ||
		{ echo "::error::Unexpected create response for $side" >&2; return 1; }
}
left=$(create left)
right=$(create right)
[[ $left != "$right" ]] || { echo '::error::Expected distinct workspace IDs'; exit 1; }
path=/home/user/remote-smoke.txt
left_marker="left-$left"
right_marker="right-$right"
write() {
	request "write-$1" -X PUT -H 'Content-Type: application/octet-stream' --data-binary "$3" "$api_url/sandboxes/$2/files?path=$path"
}
read_file() { api "$api_url/sandboxes/$1/files/content?path=$path"; }
check_file() {
	local label=$1 id=$2 expected=$3
	request "$label" "$api_url/sandboxes/$id/files/content?path=$path"
	assert_equal "$label" "$expected" "$(cat "$artifacts/$label.log")"
}
write left "$left" "$left_marker"
write right "$right" "$right_marker"
check_file read-left "$left" "$left_marker"
check_file read-right "$right" "$right_marker"
request exec-left -H 'Content-Type: application/json' --data '{"command":"cat /home/user/remote-smoke.txt","timeout_ms":10000}' \
	"$api_url/sandboxes/$left/executions"
mv "$artifacts/exec-left.log" "$artifacts/exec-left.ndjson"
jq -c '{type,seq,exit_code,data}' "$artifacts/exec-left.ndjson"
# The execution stream frames stdout as lines, even for files without a final newline.
jq -es --arg marker "$left_marker" '([.[] | select(.type == "stdout") | .data] | join("") | rtrimstr("\n")) == $marker and any(.[]; .type == "exit" and .exit_code == 0)' \
	"$artifacts/exec-left.ndjson" >/dev/null ||
	{ echo '::error::Streamed exec did not return the expected marker and exit code; see exec-left.ndjson.'; exit 1; }
echo 'PASS: streamed exec for the left workspace'
# The runner header uses the deterministic per-runner Actor name. Observe the
# Actor in ATE as well as the Sandbox Service status to prove a real suspend.
prefix=$(printf '%s' "$ATESPACE/$ACTOR_TEMPLATE/$RUNNER_ID" | sha256sum | cut -c1-16)
left_actor="nr-$prefix-$left"
actor() { ate get actor "$left_actor" --atespace "$ATESPACE" -o json; }
actor >"$artifacts/actor-before.json"
left_uid=$(jq -er '.metadata.uid | select(length > 0)' "$artifacts/actor-before.json")
left_suspended() {
	# Reading the right workspace keeps it active while waiting for the left one.
	[[ $(read_file "$right") == "$right_marker" ]] || return 1
	api "$api_url/sandboxes/$left" >"$artifacts/left-status.json" &&
		jq -e '.status == "stopped"' "$artifacts/left-status.json" >/dev/null &&
		actor >"$artifacts/actor-suspended.json" &&
		jq -e --arg uid "$left_uid" '.metadata.uid == $uid and .status.state == "ACTOR_STATE_SUSPENDED"' "$artifacts/actor-suspended.json" >/dev/null
}
wait_for 'left workspace SUSPENDED via the sandbox idle sweeper' 120 left_suspended
echo 'PASS: original Actor reached SUSPENDED'
check_file read-left-after-resume "$left" "$left_marker"
actor >"$artifacts/actor-after-resume.json"
jq -e --arg uid "$left_uid" '.metadata.uid == $uid and .status.state == "ACTOR_STATE_RUNNING"' "$artifacts/actor-after-resume.json" >/dev/null ||
	{ echo '::error::Resumed workspace does not have the original running Actor'; exit 1; }
check_file read-right-after-resume "$right" "$right_marker"

api -X DELETE "$api_url/sandboxes/$left" >/dev/null
api -X DELETE "$api_url/sandboxes/$right" >/dev/null
echo 'PASS: isolated workspace routing, streamed exec, suspend/resume with the same Actor and file, and API deletion.'
echo '::endgroup::'
