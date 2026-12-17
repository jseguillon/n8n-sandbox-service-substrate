#!/usr/bin/env bash
# Build and install the two remote-runtime workloads in an existing disposable Kind cluster.
set -euo pipefail

root=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
cd "$root"
: "${KIND_CLUSTER:?Set the existing disposable Kind cluster name}"
: "${SERVICE_NS:?Set the existing Sandbox Service namespace}"
: "${ATESPACE:?Set a dedicated POC Atespace}"
: "${ACTOR_TEMPLATE:?Set a new immutable POC ActorTemplate name}"
: "${ATE_WORKLOAD:?Set the WorkerPool workload label}"
: "${SANDBOX_IMAGE:?Set the unmodified stock n8n sandbox image by digest}"
: "${ROUTER_CONNECT_ORIGIN:?Set the HTTPS ATE CONNECT listener origin}"
: "${RUNNER_REGISTRATION_SECRET:?Set the existing runner registration env secret}"
: "${RUNNER_TLS_SECRET:?Set the existing runner TLS secret}"
: "${ATE_API_ENDPOINT:=api.ate-system.svc:443}"
: "${ATE_TOKEN_AUDIENCE:=api.ate-system.svc}"
: "${RUNNER_ID:=substrate-remote-runner-0}"
: "${ADAPTER_IMAGE:=n8n-substrate-adapter:poc}"
: "${RUNNER_IMAGE:=n8n-runner-remote:poc}"
[[ $SANDBOX_IMAGE =~ @sha256:[a-f0-9]{64}$ ]] || { echo "SANDBOX_IMAGE must be pinned by digest" >&2; exit 1; }
[[ $ROUTER_CONNECT_ORIGIN =~ ^https://[a-zA-Z0-9.-]+:[0-9]+$ ]] || { echo "Set an HTTPS router origin and explicit CONNECT port" >&2; exit 1; }

export SERVICE_NS ATESPACE ACTOR_TEMPLATE ATE_WORKLOAD SANDBOX_IMAGE ROUTER_CONNECT_ORIGIN
export RUNNER_REGISTRATION_SECRET RUNNER_TLS_SECRET ATE_API_ENDPOINT ATE_TOKEN_AUDIENCE RUNNER_ID ADAPTER_IMAGE RUNNER_IMAGE
for tool in kubectl kind docker envsubst make; do
	command -v "$tool" >/dev/null || { echo "Missing required tool: $tool" >&2; exit 1; }
done
kubectl_cmd=(kubectl --context "kind-$KIND_CLUSTER")
assets=docs/examples/substrate-remote
for secret in substrate-remote-auth substrate-remote-tls "$RUNNER_REGISTRATION_SECRET" "$RUNNER_TLS_SECRET"; do
	"${kubectl_cmd[@]}" -n "$SERVICE_NS" get secret "$secret" -o name >/dev/null
done

make substrate-remote-images ADAPTER_IMAGE="$ADAPTER_IMAGE" RUNNER_IMAGE="$RUNNER_IMAGE"
if [[ -n ${KIND_IMAGE_REGISTRY:-} ]]; then
	# Use the cluster registry mirror when kind load cannot read containerd.
	command -v crane >/dev/null || { echo "Missing required tool: crane" >&2; exit 1; }
	adapter_ref="$KIND_IMAGE_REGISTRY/n8n-ci/substrate-adapter:poc"
	runner_ref="$KIND_IMAGE_REGISTRY/n8n-ci/runner-remote:poc"
	docker tag "$ADAPTER_IMAGE" "$adapter_ref"
	docker tag "$RUNNER_IMAGE" "$runner_ref"
	docker push "$adapter_ref"
	docker push "$runner_ref"
	ADAPTER_IMAGE="$adapter_ref@$(crane digest "$adapter_ref")"
	RUNNER_IMAGE="$runner_ref@$(crane digest "$runner_ref")"
else
	kind load docker-image --name "$KIND_CLUSTER" "$ADAPTER_IMAGE" "$RUNNER_IMAGE"
fi

# Access policy and the ActorTemplate are provisioned separately to avoid
# replacing an existing policy or Atespace implicitly.
envsubst <"$assets/workloads.yaml" | "${kubectl_cmd[@]}" -n "$SERVICE_NS" apply -f -
"${kubectl_cmd[@]}" -n "$SERVICE_NS" rollout status deployment/substrate-remote-adapter --timeout=120s
"${kubectl_cmd[@]}" -n "$SERVICE_NS" rollout status statefulset/substrate-remote-runner --timeout=120s
