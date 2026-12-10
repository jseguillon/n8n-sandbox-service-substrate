# Connect stock n8n to a Substrate sandbox runner on Kubernetes

Start with a working [Agent Substrate installation](https://github.com/agent-substrate/substrate/blob/v1.0.0/docs/guides/operator-install.md) with gVisor, snapshot storage, PodCertificate and ClusterTrustBundle projections. The steps below use the v1.0.0 ATE CLI. Run them in one Bash shell from the sandbox-service repository root. You need `kubectl`, `kubectl-ate`, Helm, `envsubst`, `jq`, `curl`, and Docker Buildx and `crane` if building images. The example uses amd64 images and PVCs.

## 1. Check or create the required resources

The [quickstart resources](quickstart-k8s-agent-substrate-resources/) separate ATE API manifests (`ate/`), Kubernetes manifests (`k8s/`), and Helm values (`helm/`). Set the names to match your installation. Run each create command only if the corresponding resource is missing; a permission or connectivity error is not a missing resource.

```bash
set -euo pipefail
export CTX='<target-context>' REGISTRY='<your-registry>/<project>'
export SERVICE_NS=sandbox-system RUNNER_SA=substrate-runner
export WORKER_NS=sandbox-workers WORKLOAD=n8n-workspaces
export ATESPACE=agent-workspaces ACTOR_TEMPLATE=workspace-rootfs-v2
export N8N_NS=automation N8N_RELEASE=n8n
resources=docs/quickstart-k8s-agent-substrate-resources
kubectl --context "$CTX" get nodes
kubectl --context "$CTX" get namespaces
```

**Namespaces.** Create the runner and n8n namespaces only if missing. The standard ATE Control API network policy requires the `ate.dev/api-access=true` label on the runner namespace; add it if permitted by your platform operator.

```bash
for namespace in "$SERVICE_NS" "$N8N_NS"; do
  existing=$(kubectl --context "$CTX" get namespace "$namespace" --ignore-not-found --output name)
  if [ -z "$existing" ]; then
    kubectl --context "$CTX" create namespace "$namespace"
  fi
done
kubectl --context "$CTX" label namespace "$SERVICE_NS" ate.dev/api-access=true --overwrite
```

**WorkerPool.** Reuse a matching gVisor pool, and set `WORKER_NS` and `WORKLOAD` to its namespace and `workload` label. Check both the Kubernetes resource and ATE registration:

```bash
kubectl --context "$CTX" --namespace "$WORKER_NS" get workerpools
kubectl ate --context "$CTX" get workers --namespace "$WORKER_NS" --selector "workload=$WORKLOAD"
```

If no suitable pool exists, review the [WorkerPool example](quickstart-k8s-agent-substrate-resources/k8s/worker-pool.yaml). It requests one CPU and 8 GiB for one amd64 worker. Prepare a dedicated worker namespace with the pod security settings required by ATE. If a new namespace requires privileged Pod Security, use:

```bash
kubectl --context "$CTX" create namespace "$WORKER_NS"
kubectl --context "$CTX" label namespace "$WORKER_NS" pod-security.kubernetes.io/enforce=privileged
```

Create the pool only if missing, then repeat the worker check until a matching worker is active:

```bash
envsubst '${WORKER_NS} ${WORKLOAD}' < "$resources/k8s/worker-pool.yaml" \
  | kubectl --context "$CTX" create --filename -
```

**Atespace and access policy.** An Atespace is separate from the Kubernetes namespace. Check the target:

```bash
kubectl ate --context "$CTX" get atespace "$ATESPACE"
```

If the Atespace is missing, create it as an ATE global owner:

```bash
kubectl ate --context "$CTX" create atespace "$ATESPACE"
```

Check whether it already has an access policy:

```bash
kubectl ate --context "$CTX" get access-policy --atespace "$ATESPACE"
```

If there is no policy yet, create the [access policy example](quickstart-k8s-agent-substrate-resources/ate/access-policy.yaml) as an authorized ATE operator. If a policy exists, check that `user:system:serviceaccount:<service-namespace>:<runner-service-account>` has `editor` access. For a missing binding, add it with `kubectl ate update access-policy` using the existing policy's UID and version, and preserve its other bindings. The example Helm values create the named runner ServiceAccount on a fresh install.

```bash
envsubst '${SERVICE_NS} ${RUNNER_SA}' < "$resources/ate/access-policy.yaml" \
  | kubectl ate --context "$CTX" create access-policy --atespace "$ATESPACE" --filename -
```

**Router authorization.** The Atespace policy authorizes lifecycle calls. For file and command requests, the [ATE router](https://github.com/agent-substrate/substrate/blob/v1.0.0/docs/guides/operator-install.md#ingress-to-actors) separately checks the runner certificate's SPIFFE ID. Compare the ID with the live allowlist:

```bash
TRUST_DOMAIN='<your-ATE-trust-domain>'
RUNNER_SPIFFE_ID="spiffe://${TRUST_DOMAIN}/ns/${SERVICE_NS}/sa/${RUNNER_SA}"
printf 'Runner SPIFFE ID: %s\n' "$RUNNER_SPIFFE_ID"
kubectl --context "$CTX" --namespace ate-system get deployment atenet-router --output json \
  | jq -r '.spec.template.spec.containers[] | select(.name == "atenet-router") | .args[] | select(startswith("--ingress-allowed-spiffe-ids="))'
```

If the exact ID is present, move on. Otherwise, append it to the existing allowlist in the platform configuration (`ingressAllowedSPIFFEIDs` for `ate-setup`). For a manually managed router, use `kubectl --context "$CTX" --namespace ate-system edit deployment/atenet-router`. In the `atenet-router` container, append the ID to the comma-separated `--ingress-allowed-spiffe-ids=` argument. Preserve all existing callers. After applying the change, check the rollout and recheck the argument:

```bash
kubectl --context "$CTX" --namespace ate-system rollout status deployment/atenet-router
```

**ActorTemplate.** Inspect the template. Reuse it if its image, worker selector, per-Actor CPU and memory limits, and ROOTFS fidelity match. If it differs, choose a new template name; templates are immutable.

```bash
kubectl ate --context "$CTX" --preview get actor-template "$ACTOR_TEMPLATE" \
  --atespace "$ATESPACE" --output yaml
```

The example pins the `actor-n8n-3.5.4-sdk-1.5.2-v1` image [published by GitHub Actions](https://github.com/jseguillon/n8n-sandbox-service-substrate/actions/runs/48638935143) by digest. It contains workflow SDK **1.5.2** for n8n **3.5.4**, and **atelet** pulls it from GHCR. For another n8n version, check which SDK it ships, build [Dockerfile.actor](../Dockerfile.actor) with the matching `WORKFLOW_SDK_VERSION`, and put the published digest in the template. The chart's `appVersion` is the sandbox-service version; it does not select an SDK.

Review the [ActorTemplate example](quickstart-k8s-agent-substrate-resources/ate/actor-template.yaml) and create it only if the chosen name is missing:

```bash
envsubst '${ATESPACE} ${ACTOR_TEMPLATE} ${WORKLOAD}' \
  < "$resources/ate/actor-template.yaml" \
  | kubectl ate --context "$CTX" --preview create actor-template --filename -
kubectl ate --context "$CTX" --preview get actor-template "$ACTOR_TEMPLATE" --atespace "$ATESPACE"
```

Wait for a golden tag and no error. The Actor image installs the SDK directly in `/home/user/workspace`; its writable files need a ROOTFS checkpoint to survive suspend and restore.

## 2. Install sandbox-service

The API and runner use mutual TLS. With cert-manager installed, the [service Helm values](quickstart-k8s-agent-substrate-resources/helm/service-values.yaml) set `tls.certManager.autoCreate: true`: Helm provisions a namespaced CA issuer. If cert-manager is missing, install it with the [official chart](https://cert-manager.io/docs/installation/helm/). To keep an existing issuer, set `autoCreate: false` and set `tls.certManager.issuerRef` to its name, kind (`Issuer` or `ClusterIssuer`), and group. You can also [use existing TLS Secrets](cert-manager-k8s.md).

Build the **runner** image from this checkout, or set `RUNNER_IMAGE` to an existing digest and skip the build. Kubernetes pulls this image separately from the Actor image pulled by atelet.

```bash
runner_tag="$REGISTRY/runner-substrate:$(git rev-parse --short HEAD)"
docker buildx build --platform linux/amd64 --push -t "$runner_tag" -f Dockerfile.runner-substrate .
digest=$(crane digest "$runner_tag")
export RUNNER_IMAGE="$REGISTRY/runner-substrate@$digest"
```

Review the values before installing. For an existing release, merge the relevant settings into its existing configuration rather than replacing it with the fresh-install example. For a fresh install:

```bash
envsubst '${RUNNER_SA} ${ATESPACE} ${ACTOR_TEMPLATE} ${N8N_NS} ${N8N_RELEASE}' \
  < "$resources/helm/service-values.yaml" | helm --kube-context "$CTX" upgrade --install sandbox charts/n8n-sandbox-service \
  --namespace "$SERVICE_NS" --values - --set-string runner.substrate.image="$RUNNER_IMAGE" \
  --wait --timeout 5m
kubectl --context "$CTX" --namespace "$SERVICE_NS" get pods,services
```

Review the example values first. Set the ATE API endpoint, token audience and router URL under `runner.substrate` if your installation uses different endpoints from the chart defaults. Size `runner.config.capacityTotal` for your fleet. Select a StorageClass for the API PVC if there is no suitable default. The example uses one runner for general workspaces; shared service volumes and Code-node task sandboxes are not supported.

On a fresh install the chart creates the runner ServiceAccount and the `sandbox-auth` Secret. Upgrades reuse the live credentials. For an existing identity and Secret, set `runner.substrate.createServiceAccount=false`, `auth.autoGenerate=false` and `auth.existingSecret` to your Secret name. Use an existing Secret for render-only GitOps: `helm template` cannot look up live credentials. Protect Helm release Secrets too.

## 3. Connect n8n

n8n needs a sandbox-service API key. **Creating a new tenant is optional.** A tenant key is recommended because it limits n8n to its own sandboxes. For a trusted single-instance deployment, upstream also supports using an admin key, which can manage all tenants and sandboxes. See [API keys and tenants](API.md#api-keys-and-tenants).

Check whether the example's Secret exists in the n8n namespace:

```bash
kubectl --context "$CTX" --namespace "$N8N_NS" get secret sandbox-tenant
```

If you already have a tenant key or choose the admin key, skip key creation. Reference your existing Secret in the Helm values. If the Secret is missing, import **only the chosen key** from a protected file before installing n8n:

```bash
kubectl --context "$CTX" --namespace "$N8N_NS" create secret generic sandbox-tenant \
  --from-file=api-key=/secure/path/to/sandbox-service-api-key
```

### Optional: create a tenant key

For a new tenant, use a temporary loopback port-forward for the **operator**. Choose a free port and keep the tunnel running in another terminal, with the same context and namespace variables:

```bash
kubectl --context "$CTX" --namespace "$SERVICE_NS" port-forward service/sandbox-api 8080:8080
```

Run the following once in the original shell. [`POST /admin/tenants`](API.md#post-admintenants) returns the plaintext key only on creation. This uses the API's default tenant quota; set `max_sandboxes` in the request if your deployment needs a different limit. Keep a recoverable copy of the key in your secret manager.

```bash
umask 077
secrets=$(mktemp -d); trap 'rm -rf "$secrets"' EXIT
{
  printf 'X-Api-Key: '
  kubectl --context "$CTX" --namespace "$SERVICE_NS" get secret sandbox-auth \
    --output jsonpath='{.data.api-keys}' | base64 --decode
  printf '\n'
} > "$secrets/header"
curl -fsS -H @"$secrets/header" -H 'Content-Type: application/json' \
  -d "$(jq -nc --arg name "$N8N_RELEASE" '{name:$name}')" http://127.0.0.1:8080/admin/tenants \
  | jq -erj '.key.api_key' > "$secrets/tenant-key"
kubectl --context "$CTX" --namespace "$N8N_NS" create secret generic sandbox-tenant --from-file=api-key="$secrets/tenant-key"
```

### Install n8n

With the chosen key available in the n8n namespace, install the official n8n image using the [n8n Helm values](quickstart-k8s-agent-substrate-resources/helm/n8n-values.yaml). They select `n8n-sandbox`, point n8n at the in-cluster API Service, and read the key from the Secret. Supply your HTTPS editor/webhook URLs, ingress and storage settings in an additional values file if needed. For an existing n8n release, merge the sandbox settings into its existing configuration. The service NetworkPolicy selects n8n Pods by release label and namespace.

```bash
envsubst '${SERVICE_NS}' < "$resources/helm/n8n-values.yaml" | helm --kube-context "$CTX" upgrade --install "$N8N_RELEASE" \
  oci://8gears.container-registry.com/library/n8n --version 2.1.1 --namespace "$N8N_NS" \
  --values - --wait --timeout 5m
```

Open your configured editor URL, complete owner setup, and configure a model. Select the **`n8n-sandbox`** provider. Only the runner needs Substrate credentials. To migrate an existing SQLite instance, stop source writes and copy the data volume and matching encryption key to a separate PVC. Check integrity and avoid duplicate scheduled workflows or pending executions before starting the copy. Never share a writable SQLite volume between two mains.

## 4. Verify and troubleshoot

1. Use a sandbox tool in Assistant or an Agent preview to write and read a unique marker under `/home/user/workspace`. Check the tool result. Use `kubectl ate --context "$CTX" get actors --atespace "$ATESPACE"` to see the Actor.
2. Inspect `kubectl ate --context "$CTX" get egress-policy <actor-name> --atespace "$ATESPACE" --output yaml`. With the example's `publicWebHosts: ['*']`, **Sandbox internet access** on allows all hostnames over HTTP/80 and TLS passthrough on all ports. Off selects a distinct workspace with no egress rules or external DNS. A wildcard is not a public-IP filter: enforce private, metadata and cluster destination restrictions on the actual egress path before enabling it for untrusted workloads. To restrict public workspaces, specify exact trusted hosts (HTTP/80 and TLS/443). Existing Actors retain their policies after Helm upgrades.
3. Stop using a non-ephemeral workspace and wait for idle suspension (example: five minutes plus sweep delay). Read the marker again in the same workspace. ROOTFS restores files but starts fresh processes. Async suspend acknowledges a local checkpoint; before removing a node, verify the latest generation's `durableSnapshot.state` is `SNAPSHOT_STORAGE_STATE_COMPLETED`. Ephemeral workspaces can be deleted at idle stop instead.
4. To check stream recovery, request a six-minute sleep followed by a unique output with a 370-second timeout. If the router closes the stream, the runner can follow the same execution ID and return its exit result. Do not retry commands by issuing a second POST.

If creates fail, check runner registration and template readiness. If lifecycle works but file or exec requests fail, check router SPIFFE authorization, CA trust and mounted cert/key. After ATE CA rotation, roll out the runner to reload its trust roots. When upgrading an immutable ActorTemplate, keep its old version; `SUBSTRATE_PREVIOUS_ACTOR_TEMPLATE` in `runner.extraEnv` lets the runner serve existing Actors until they drain.

**Cleanup:** delete disposable sandboxes through sandbox-service before uninstalling its Helm release. Keep PVCs, snapshots, templates, router identities and CA material while they are still in use. Uninstalling the release does not reclaim ATE Actors.
