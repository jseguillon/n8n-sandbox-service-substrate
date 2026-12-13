#!/usr/bin/env bash
# Deploy a fresh, local amd64 Kind test stack with stock n8n and Agent Substrate.
set -euo pipefail
umask 077

# Bash can execute earlier commands before finding a later syntax error.
bash -n "${BASH_SOURCE[0]}"

if [[ ${1:-} == --help ]]; then
	printf '%s\n' 'Usage: bash scripts/deploy-substrate-kind.sh deploy <new-cluster-name>' \
		'       bash scripts/deploy-substrate-kind.sh delete <cluster-name>' \
		'Images are pushed to the Kind registry at localhost:5001.' \
		'Delete removes the cluster and its dedicated kubeconfig, including all in-cluster data.'
	exit 0
fi

fail() {
	printf 'Error: %s\n' "$*" >&2
	exit 1
}
log() { printf '\n==> %s\n' "$*"; }

[[ $# == 2 ]] || fail 'Expected an action (deploy or delete) and a cluster name.'
action=$1
cluster=$2
[[ $action == deploy || $action == delete ]] || fail 'Expected deploy or delete.'
[[ $cluster =~ ^[a-z][a-z0-9-]{0,40}[a-z0-9]$ ]] || fail 'Use a Kind name of 2–42 lowercase letters, digits or hyphens.'
context="kind-$cluster"
kubeconfig="$HOME/.kube/$context.yaml"

if [[ $action == delete ]]; then
	for tool in kind kubectl; do
		command -v "$tool" >/dev/null || fail "$tool is required on PATH."
	done
	[[ ! -L $kubeconfig ]] || fail "Refusing to delete with a symlinked kubeconfig: $kubeconfig"
	clusters=$(kind get clusters)
	if [[ ! -e $kubeconfig ]]; then
		case $'\n'"$clusters"$'\n' in
		*$'\n'"$cluster"$'\n'*) fail "Missing dedicated kubeconfig: $kubeconfig. Use kind directly if this cluster was created separately." ;;
		esac
		log "Cluster $cluster and its kubeconfig are already absent"
		exit 0
	fi
	[[ -f $kubeconfig ]] || fail "Not a regular kubeconfig file: $kubeconfig"
	entries=$(kubectl --kubeconfig "$kubeconfig" config view -o 'jsonpath={.contexts[*].name}|{.clusters[*].name}|{.users[*].name}')
	if [[ $entries != "$context|$context|$context" ]]; then
		# Kind may have emptied the dedicated file during a previous delete.
		[[ $entries == '||' ]] || fail "Not a dedicated kubeconfig for $context: $kubeconfig"
		case $'\n'"$clusters"$'\n' in
		*$'\n'"$cluster"$'\n'*) fail "Empty kubeconfig for an existing cluster: $kubeconfig" ;;
		esac
	fi
	log "Delete Kind cluster $cluster and its data"
	kind delete cluster --name "$cluster" --kubeconfig "$kubeconfig"
	rm -f -- "$kubeconfig"
	exit 0
fi

for tool in git go docker kind kubectl helm crane jq envsubst curl base64 sed; do
	command -v "$tool" >/dev/null || fail "$tool is required on PATH."
done
[[ $(docker info --format '{{.Architecture}}') == x86_64 ]] || fail 'This script requires an amd64 Docker host.'
docker buildx version >/dev/null
clusters=$(kind get clusters)
case $'\n'"$clusters"$'\n' in
*$'\n'"$cluster"$'\n'*) fail "Kind cluster $cluster already exists. Choose a new name." ;;
esac

[[ ! -e $kubeconfig && ! -L $kubeconfig ]] || fail "Kubeconfig already exists: $kubeconfig"

# The upstream helper may replace a running registry if its host port differs.
if docker container inspect kind-registry >/dev/null 2>&1; then
	registry_state=$(docker container inspect kind-registry --format '{{.State.Running}} {{json .NetworkSettings.Ports}}')
	[[ $registry_state == 'true '* ]] || fail 'Start the existing kind-registry container first.'
	registry_ports=${registry_state#* }
	jq -e 'any(."5000/tcp"[]?; .HostIp == "127.0.0.1" and .HostPort == "5001")' <<<"$registry_ports" >/dev/null ||
		fail 'Existing kind-registry does not listen at 127.0.0.1:5001.'
	curl --noproxy '*' -fsS --max-time 5 http://127.0.0.1:5001/v2/ >/dev/null || fail 'The local Kind registry is not responding.'
fi

root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
resources="$root/docs/quickstart-k8s-agent-substrate-resources"
ate_version=v1.0.1
ate_images=ghcr.io/agent-substrate/substrate
registry=localhost:5001
tag="git-$(git -C "$root" rev-parse --short HEAD)"
api_repository="$registry/$cluster/sandbox-api"
runner_repository="$registry/$cluster/runner-substrate"
actor_repository="$registry/$cluster/actor"

export SERVICE_NS=sandbox-system RUNNER_SA=substrate-runner
export WORKER_NS=sandbox-workers WORKLOAD=n8n-workspaces
export ATESPACE=agent-workspaces ACTOR_TEMPLATE=workspace-rootfs
n8n_namespace=automation
runner_spiffe="spiffe://cluster.local/ns/$SERVICE_NS/sa/$RUNNER_SA"
audience=api.ate-system.svc

scratch=$(mktemp -d)
forward_pid=
smoke_id=
cleanup() {
	if [[ -n $smoke_id ]]; then
		curl --noproxy '*' -fsS --max-time 30 -H @"$scratch/tenant-header" \
			-X DELETE "$api_url/sandboxes/$smoke_id" >/dev/null ||
			printf 'Could not clean up smoke sandbox %s.\n' "$smoke_id" >&2
	fi
	if [[ -n $forward_pid ]]; then
		kill "$forward_pid" 2>/dev/null || true
		wait "$forward_pid" 2>/dev/null || true
	fi
	rm -rf -- "$scratch"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

k() { kubectl --kubeconfig "$kubeconfig" --context "$context" "$@"; }
h() { helm --kubeconfig "$kubeconfig" --kube-context "$context" "$@"; }
ate() { "$scratch/kubectl-ate" --kubeconfig "$kubeconfig" --context "$context" "$@"; }
wait_until() {
	local description=$1 deadline=$((SECONDS + $2))
	shift 2
	while ! "$@"; do
		((SECONDS < deadline)) || fail "Timed out waiting for $description. Inspect the cluster with kubectl --kubeconfig $kubeconfig."
		sleep 3
	done
}

log 'Create Kind with ATE certificate projections and the local registry'
printf 'Kubeconfig: %s\n' "$kubeconfig"
git clone --quiet --depth 1 --branch "$ate_version" https://github.com/agent-substrate/substrate.git "$scratch/substrate"
mkdir -p -- "$HOME/.kube"
(
	cd "$scratch/substrate"
	KUBECONFIG="$kubeconfig" KIND_CLUSTER_NAME="$cluster" KIND_REGISTRY_PORT=5001 IP_FAMILY=ipv4 hack/create-kind-cluster.sh
	go build -o "$scratch/kubectl-ate" ./cmd/kubectl-ate
)

log 'Build and push the sandbox API, Substrate runner and Actor images'
build_and_push() {
	docker buildx build --platform linux/amd64 --load -f "$root/$1" -t "$2:$tag" "$root"
	docker push "$2:$tag"
}
build_and_push Dockerfile.api "$api_repository"
build_and_push Dockerfile.runner-substrate "$runner_repository"
build_and_push Dockerfile.actor "$actor_repository"
api_digest=$(crane digest "$api_repository:$tag")
runner_digest=$(crane digest "$runner_repository:$tag")
actor_digest=$(crane digest "$actor_repository:$tag")
export ACTOR_IMAGE="$actor_repository:$tag@$actor_digest"

log 'Install ATE, gVisor and local RustFS snapshot storage'
printf 'Runner SPIFFE ID: %s\nRunner JWT subject: system:serviceaccount:%s:%s\n' "$runner_spiffe" "$SERVICE_NS" "$RUNNER_SA"
(
	cd "$scratch/substrate"
	go run ./cmd/ate-setup --no-dev-env --kubeconfig "$kubeconfig" --context "$context" \
		deploy ate-system --kind --kind-cluster-name "$cluster" --namespace ate-system \
		--image-repo "$ate_images" --image-tag "$ate_version" --sandbox-classes=gvisor \
		--credential-provider='{"enabled":false}' --ingress-allowed-spiffe-ids="$runner_spiffe" \
		--rollout-timeout 10m
)
k -n ate-system wait --for=condition=complete job/rustfs-bucket-init --timeout=5m

log 'Create the worker pool, Atespace, JWT binding and ROOTFS template'
k create namespace "$SERVICE_NS"
k label namespace "$SERVICE_NS" ate.dev/api-access=true
k create namespace "$n8n_namespace"
k create namespace "$WORKER_NS"
k label namespace "$WORKER_NS" pod-security.kubernetes.io/enforce=privileged
worker_digest=$(crane digest "$ate_images/ateworker-gvisor:$ate_version")
k --namespace "$WORKER_NS" create --filename - <<EOF
apiVersion: ate.dev/v1
kind: WorkerPool
metadata:
  name: "$WORKLOAD"
  namespace: "$WORKER_NS"
  labels:
    workload: "$WORKLOAD"
spec:
  replicas: 1
  workerImage: "$ate_images/ateworker-gvisor:$ate_version@$worker_digest"
  sandboxClasses:
    - name: gvisor
  template:
    nodeSelector:
      kubernetes.io/arch: amd64
    resources:
      requests:
        cpu: '1'
        memory: 8Gi
      limits:
        cpu: '4'
        memory: 8Gi
EOF

worker_ready() {
	ate get workers --namespace "$WORKER_NS" --selector "workload=$WORKLOAD" -o json |
		jq -e 'any(.workers[]?; .status.state == "WORKER_STATE_ACTIVE")' >/dev/null
}
wait_until 'an active gVisor worker' 600 worker_ready

ate create atespace "$ATESPACE"
envsubst "\${SERVICE_NS} \${RUNNER_SA}" <"$resources/ate/access-policy.yaml" |
	ate create access-policy --atespace "$ATESPACE" --filename -
envsubst "\${ATESPACE} \${ACTOR_TEMPLATE} \${WORKLOAD} \${ACTOR_IMAGE}" <"$resources/ate/actor-template.yaml" |
	ate --preview create actor-template --filename -

template_ready() {
	ate --preview get actor-template "$ACTOR_TEMPLATE" --atespace "$ATESPACE" -o json |
		jq -e '(.status.goldenSnapshotStatus.goldenTag.name // "") != ""' >/dev/null
}
wait_until 'the ActorTemplate golden snapshot' 600 template_ready

log 'Install cert-manager and sandbox-service in Substrate mode'
h upgrade --install cert-manager oci://quay.io/jetstack/charts/cert-manager --version v1.21.3 \
	--namespace cert-manager --create-namespace --set crds.enabled=true --wait --timeout 5m
h upgrade --install sandbox "$root/charts/n8n-sandbox-service" --namespace "$SERVICE_NS" \
	--values - --wait --timeout 10m <<EOF
fullnameOverride: sandbox
auth:
  autoGenerate: true
tls:
  mode: certManager
  certManager:
    autoCreate: true
api:
  image:
    repository: "$api_repository"
    tag: "$tag@$api_digest"
runner:
  isolation: substrate
  substrate:
    createServiceAccount: true
    serviceAccountName: "$RUNNER_SA"
    tokenAudience: "$audience"
    atespace: "$ATESPACE"
    actorTemplate: "$ACTOR_TEMPLATE"
    image: "$runner_repository:$tag@$runner_digest"
    # Assistant requests public mode. Keep the demo allowlist narrow.
    publicWebHosts:
      - registry.npmjs.org
EOF

log 'Verify registration and create a tenant-scoped key for n8n'
k -n "$SERVICE_NS" port-forward --address 127.0.0.1 service/sandbox-api :8080 >"$scratch/forward.log" 2>&1 &
forward_pid=$!
forward_ready() {
	local port
	port=$(sed -n 's/^Forwarding from 127\.0\.0\.1:\([0-9]*\) -> .*$/\1/p' "$scratch/forward.log")
	[[ $port =~ ^[0-9]+$ ]] || return 1
	api_url="http://127.0.0.1:$port"
	curl --noproxy '*' -fsS --max-time 5 "$api_url/healthz" >/dev/null
}
wait_until 'the sandbox API port-forward' 30 forward_ready
{
	printf 'X-Api-Key: '
	k -n "$SERVICE_NS" get secret sandbox-auth -o jsonpath='{.data.api-keys}' | base64 --decode
	printf '\n'
} >"$scratch/admin-header"
admin_api() { curl --noproxy '*' -fsS --max-time 15 -H @"$scratch/admin-header" "$@"; }
runner_ready() {
	admin_api "$api_url/admin/runners" |
		jq -e 'any(.runners[]?; .id == "sandbox-substrate-runner-0" and .healthy and (.cordoned | not))' >/dev/null
}
wait_until 'a healthy registered runner' 120 runner_ready
admin_api -H 'Content-Type: application/json' --data '{"name":"n8n-kind"}' "$api_url/admin/tenants" |
	jq -erj '.key.api_key | select(type == "string" and length > 0)' >"$scratch/tenant-key"
k -n "$n8n_namespace" create secret generic sandbox-tenant --from-file=api-key="$scratch/tenant-key"

log 'Check offline and Assistant-compatible sandbox creation and command execution'
{
	printf 'X-Api-Key: '
	cat "$scratch/tenant-key"
	printf '\n'
} >"$scratch/tenant-header"
tenant_api() { curl --noproxy '*' -fsS --max-time 240 -H @"$scratch/tenant-header" "$@"; }
for egress in none public; do
	smoke_id=$(tenant_api -H 'Content-Type: application/json' --data "{\"egress\":\"$egress\",\"ephemeral\":true}" "$api_url/sandboxes" |
		jq -er --arg egress "$egress" 'select(.egress == $egress) | .id | select(type == "string" and length > 0)')
	tenant_api -H 'Content-Type: application/json' --data '{"command":"echo substrate-kind-ok","timeout_ms":10000}' \
		"$api_url/sandboxes/$smoke_id/executions" |
		jq -es 'any(.[]; .type == "stdout" and .data == "substrate-kind-ok\n") and any(.[]; .type == "exit" and .exit_code == 0)' >/dev/null
	tenant_api -X DELETE "$api_url/sandboxes/$smoke_id" >/dev/null
	smoke_id=
done

log 'Install stock n8n with the sandbox API URL and key from a Secret'
h upgrade --install n8n oci://8gears.container-registry.com/library/n8n --version 2.1.1 \
	--namespace "$n8n_namespace" --values - --wait --timeout 10m <<EOF
image:
  tag: '3.5.4@sha256:2d478fc87a2b675685d9ac298f890b85c3f040358acb3ef881bae38d034ea15c'
main:
  persistence:
    enabled: true
    type: dynamic
  extraEnv:
    N8N_INSTANCE_AI_SANDBOX_PROVIDER:
      value: n8n-sandbox
    N8N_INSTANCE_AI_SANDBOX_ENABLED:
      value: 'true'
    N8N_AGENTS_AI_SANDBOX_ENABLED:
      value: 'true'
    N8N_SANDBOX_SERVICE_URL:
      value: 'http://sandbox-api.$SERVICE_NS.svc:8080'
    N8N_SANDBOX_SERVICE_API_KEY:
      valueFrom:
        secretKeyRef:
          name: sandbox-tenant
          key: api-key
EOF

printf '\nTo delete this cluster: bash scripts/deploy-substrate-kind.sh delete %q\n' "$cluster"

printf '\nOpen http://localhost:5684 after running:\n  kubectl --kubeconfig %q --context %q -n %q port-forward service/n8n 5684:80\n' \
	"$kubeconfig" "$context" "$n8n_namespace"
