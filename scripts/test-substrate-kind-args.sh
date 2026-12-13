#!/usr/bin/env bash
# Exercise the CLI and both Make entrypoints without accessing Docker or Kubernetes.
set -euo pipefail
cd "$(dirname "$0")/.."
tmp=$(mktemp -d)
trap 'rm -rf -- "$tmp"' EXIT
export HOME="$tmp" PATH="$tmp:$PATH"
export CALLS="$tmp/calls"
cat >"$tmp/kind" <<'STUB'
#!/bin/bash
echo "kind $*" >> "$CALLS"
echo delete
echo chosen-name
STUB
cat >"$tmp/docker" <<'STUB'
#!/bin/bash
echo "docker $*" >> "$CALLS"
echo x86_64
STUB
chmod +x "$tmp/"{docker,kind}
for tool in kubectl go helm crane jq envsubst curl; do ln -s "$tmp/docker" "$tmp/$tool"; done
reject() {
	if bash scripts/deploy-substrate-kind.sh "$@"; then exit 1; fi
	[[ ! -e $CALLS ]]
}
reject delete
reject deploy ''
reject unknown chosen-name
reject deploy chosen-name extra
reject delete ../unsafe
for name in delete chosen-name; do
	if output=$(make up-substrate-kind KIND_CLUSTER_NAME="$name" 2>&1); then exit 1; fi
	[[ $output == *"Kind cluster $name already exists"* ]]
	done_calls=$(<"$CALLS")
	[[ $done_calls == *'docker buildx version'* && $done_calls == *'kind get clusters'* ]]
	rm -- "$CALLS"
	if output=$(make down-substrate-kind KIND_CLUSTER_NAME="$name" 2>&1); then exit 1; fi
	[[ $output == *"Missing dedicated kubeconfig: $HOME/.kube/kind-$name.yaml"* ]]
	[[ $(<"$CALLS") == 'kind get clusters' ]]
	rm -- "$CALLS"
done
