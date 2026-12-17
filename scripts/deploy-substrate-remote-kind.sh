#!/usr/bin/env bash
# Create a disposable Kind cluster if needed and deploy the remote-runtime workloads.
set -euo pipefail

if ! command -v kind >/dev/null; then
	echo 'Kind (kind) is not on PATH. Install it: https://kind.sigs.k8s.io/docs/user/quick-start/#installation' >&2
	exit 1
fi

root=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
cd "$root"
: "${KIND_CLUSTER:=substrate-remote}"
: "${SERVICE_NS:=sandbox-system}"
: "${ATESPACE:=substrate-remote}"
: "${ACTOR_TEMPLATE:=substrate-remote-stock-rootfs}"
: "${ATE_WORKLOAD:=substrate-remote}"
# Stock n8n Sandbox Service 1.19.0 (linux/amd64 and linux/arm64).
: "${SANDBOX_IMAGE:=docker.io/n8nio/n8n-sandbox-service-sandbox@sha256:83d7cf8eb48ec0a5098f66fed2d02939490065f57e83f59a78e8fd9c0428d953}"
: "${ROUTER_CONNECT_ORIGIN:=https://atenet-router.ate-system.svc:8444}"
: "${RUNNER_REGISTRATION_SECRET:=substrate-remote-runner-registration}"
: "${RUNNER_TLS_SECRET:=substrate-remote-runner-tls}"
: "${ATE_API_ENDPOINT:=api.ate-system.svc:443}"
: "${ATE_TOKEN_AUDIENCE:=api.ate-system.svc}"
: "${RUNNER_ID:=substrate-remote-runner-0}"
: "${ADAPTER_IMAGE:=n8n-substrate-adapter:poc}"
: "${RUNNER_IMAGE:=n8n-runner-remote:poc}"
: "${KIND_IMAGE_REGISTRY:=}"
[[ $SANDBOX_IMAGE =~ @sha256:[a-f0-9]{64}$ ]] || {
	echo "SANDBOX_IMAGE must be pinned by digest" >&2
	exit 1
}
[[ $ROUTER_CONNECT_ORIGIN =~ ^https://[a-zA-Z0-9.-]+:[0-9]+$ ]] || {
	echo "Set an HTTPS router origin and explicit CONNECT port" >&2
	exit 1
}

export SERVICE_NS ATESPACE ACTOR_TEMPLATE ATE_WORKLOAD SANDBOX_IMAGE ROUTER_CONNECT_ORIGIN
export RUNNER_REGISTRATION_SECRET RUNNER_TLS_SECRET ATE_API_ENDPOINT ATE_TOKEN_AUDIENCE RUNNER_ID ADAPTER_IMAGE RUNNER_IMAGE
for tool in kubectl docker envsubst make; do
	command -v "$tool" >/dev/null || {
		echo "Missing required tool: $tool" >&2
		exit 1
	}
done

if ! kind_clusters=$(kind get clusters); then
	echo 'Could not list Kind clusters. Check that the Docker daemon is running and accessible.' >&2
	exit 1
fi

# Use credentials from Kind without switching the user's current context.
kubeconfig_dir=$(mktemp -d)
trap 'rm -rf -- "$kubeconfig_dir"' EXIT
kubeconfig="$kubeconfig_dir/config"
if grep -Fxq -- "$KIND_CLUSTER" <<<"$kind_clusters"; then
	kind get kubeconfig --name "$KIND_CLUSTER" >"$kubeconfig"
else
	printf 'Creating Kind cluster %s\n' "$KIND_CLUSTER"
	kind create cluster --name "$KIND_CLUSTER" --kubeconfig "$kubeconfig" --wait 120s --config - <<'YAML'
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
featureGates:
  ClusterTrustBundle: true
  ClusterTrustBundleProjection: true
  PodCertificateRequest: true
runtimeConfig:
  certificates.k8s.io/v1beta1: "true"
YAML
fi

kubectl_cmd=(kubectl --kubeconfig "$kubeconfig" --context "kind-$KIND_CLUSTER")
assets=docs/examples/substrate-remote
namespace=$("${kubectl_cmd[@]}" get namespace --ignore-not-found "$SERVICE_NS" \
	-o 'go-template={{.metadata.name}}{{with index .metadata.labels "n8n.io/substrate-remote-lab"}} {{.}}{{end}}')
case "$namespace" in
'' | "$SERVICE_NS pending" | "$SERVICE_NS platform-ready")
	KUBECONFIG="$kubeconfig" KIND_CLUSTER="$KIND_CLUSTER" KIND_IMAGE_REGISTRY="$KIND_IMAGE_REGISTRY" \
		bash scripts/bootstrap-substrate-remote-kind.sh
	;;
esac
for secret in substrate-remote-auth substrate-remote-tls "$RUNNER_REGISTRATION_SECRET" "$RUNNER_TLS_SECRET"; do
	if ! "${kubectl_cmd[@]}" -n "$SERVICE_NS" get secret "$secret" -o name >/dev/null; then
		printf 'Cannot read Secret %s in %s on kind-%s. See docs/quickstart-substrate-remote.md for lab setup.\n' \
			"$secret" "$SERVICE_NS" "$KIND_CLUSTER" >&2
		exit 1
	fi
done

make substrate-remote-images ADAPTER_IMAGE="$ADAPTER_IMAGE" RUNNER_IMAGE="$RUNNER_IMAGE"
if [[ -n $KIND_IMAGE_REGISTRY ]]; then
	# Use the cluster registry mirror when kind load cannot read containerd.
	command -v crane >/dev/null || {
		echo "Missing required tool: crane" >&2
		exit 1
	}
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

envsubst <"$assets/workloads.yaml" | "${kubectl_cmd[@]}" -n "$SERVICE_NS" apply -f -
"${kubectl_cmd[@]}" -n "$SERVICE_NS" rollout status deployment/substrate-remote-adapter --timeout=120s
"${kubectl_cmd[@]}" -n "$SERVICE_NS" rollout status statefulset/substrate-remote-runner --timeout=120s
