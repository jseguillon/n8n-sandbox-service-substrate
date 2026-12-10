# Prepare Agent Substrate for n8n on Kubernetes

## Step 1 — Install Agent Substrate

Follow the [official Substrate operator guide](https://github.com/agent-substrate/substrate/blob/v1.0.0/docs/guides/operator-install.md) for your Kubernetes distribution. The quickstart was tested with v1.0.0; use the installer and CLI that match your ATE release.
Configure a gVisor SandboxConfig, snapshot storage, the required Kubernetes certificate projections, and an identity authorized to use the ATE API. Continue when the control plane and atelet are Ready and your operator can list Atespaces. An empty list is normal on a fresh install.

**For the n8n integration:** allow the runner's SPIFFE ID, `spiffe://<trust-domain>/ns/<service-namespace>/sa/<runner-service-account>`, in the ATE router's ingress allowlist. The runner Pod receives its certificate through the ATE PodIdentity signer. You do not create a SPIFFE object or a certificate by hand. For an existing installation, skip the control-plane install and follow [Authorize the runner on an existing router](#authorize-the-runner-on-an-existing-router) after choosing the namespace and ServiceAccount below.

## Step 2 — Select or create a gVisor WorkerPool

Run the examples in one Bash shell from the root of the sandbox-service checkout. Choose your Kubernetes context and writable registry project. The other names below are examples; set them once and the manifests will use them consistently. Use DNS-compatible names. You need `kubectl`, the v1.0.0 `kubectl-ate` plugin, `envsubst`, Docker Buildx and `crane`.

```bash
set -euo pipefail
export CTX='<your-kubernetes-context>'
export REGISTRY='<your-registry>/<your-project>'
export WORKER_NS=sandbox-workers WORKLOAD=n8n-workspaces
export SERVICE_NS=sandbox-system RUNNER_SA=substrate-runner
export ATESPACE=agent-workspaces ACTOR_TEMPLATE=workspace-rootfs-v2
export N8N_NS=automation N8N_RELEASE=n8n
ex=docs/quickstart-k8s-agent-substrate-resources
kubectl --context "$CTX" get nodes
kubectl ate --context "$CTX" get atespaces
```

**Reuse an existing pool** by setting `WORKER_NS` to its namespace and `WORKLOAD` to its `workload` label. If your pool uses a different label key, change both the template selector and the verification command. The WorkerPool belongs to the platform operator; the sandbox-service Helm chart does not create it.

**Only if you need a new pool:** prepare a dedicated worker namespace with the pod security permissions required by your platform for ATE workers. Review [the WorkerPool example](docs/quickstart-k8s-agent-substrate-resources/k8s/worker-pool.yaml): it requests one CPU and 8 GiB for one amd64 worker. Match its image, architecture and resources to your install. Then create it:

```bash
envsubst '${WORKER_NS} ${WORKLOAD}' < "$ex/k8s/worker-pool.yaml" | kubectl --context "$CTX" create -f -
```

Check worker registration for either path. Continue when at least one matching worker reports `WORKER_STATE_ACTIVE`:

```bash
kubectl ate --context "$CTX" get workers --namespace "$WORKER_NS" --selector "workload=$WORKLOAD"
```

## Step 3 — Give the runner access to its Atespace

The runner Pod lives in a Kubernetes namespace; its Actors live in an ATE Atespace. These are separate resources. For a fresh install, create both and grant the runner's future ServiceAccount the `editor` role in that Atespace. Helm will create the ServiceAccount. If either resource already exists, inspect it and its access policy rather than replacing bindings.

```bash
kubectl --context "$CTX" create namespace "$SERVICE_NS"
kubectl --context "$CTX" label namespace "$SERVICE_NS" ate.dev/api-access=true
kubectl ate --context "$CTX" create atespace "$ATESPACE"
envsubst '${SERVICE_NS} ${RUNNER_SA}' < "$ex/ate/access-policy.yaml" | \
  kubectl ate --context "$CTX" create access-policy --atespace "$ATESPACE" --filename -
kubectl ate --context "$CTX" get access-policy --atespace "$ATESPACE"
```

**Expected:** the `editor` binding names `user:system:serviceaccount:<service-namespace>:<runner-service-account>`. Check this against the router identity from step 1.

### Authorize the runner on an existing router

The runner uses two identities for different operations: its Kubernetes token and Atespace access policy authorize lifecycle RPCs; its projected certificate authorizes file and exec requests through `atenet-router`. Grant access to the **runner** ServiceAccount, not to the n8n application. In [Substrate v1.0.0](https://github.com/agent-substrate/substrate/blob/v1.0.0/docs/guides/operator-install.md#ingress-to-actors), an allowlisted client can reach any Actor through this router, so use a dedicated account.

Inspect the live allowlist and compare it with the ID the runner certificate will carry. Set `TRUST_DOMAIN` to the domain used by the installed PodIdentity signer:

```bash
TRUST_DOMAIN='<your-ATE-trust-domain>'
RUNNER_SPIFFE_ID="spiffe://${TRUST_DOMAIN}/ns/${SERVICE_NS}/sa/${RUNNER_SA}"
printf 'Runner ID: %s\n' "$RUNNER_SPIFFE_ID"
kubectl --context "$CTX" --namespace ate-system get deployment atenet-router --output json \
  | jq -r '.spec.template.spec.containers[] | select(.name == "atenet-router") | .args[] | select(startswith("--ingress-allowed-spiffe-ids="))'
```

If the exact ID is already listed, no router rollout is needed. Otherwise, append it to the comma-separated `ingressAllowedSPIFFEIDs` setting in the **existing Substrate install configuration**, preserving all other callers. If GitOps owns the router, change its source manifest and reconcile it. For an `ate-setup` install, use the matching Substrate checkout and the complete configuration for this cluster (including its original credential-provider settings):

```bash
# Run from the Substrate checkout, with the updated configuration for this installation.
go run ./cmd/ate-setup deploy atenet --context "$CTX" --config /path/to/substrate-install.yaml
kubectl --context "$CTX" --namespace ate-system rollout status deployment/atenet-router
```

This reapplies the ATE networking components rather than reinstalling the control plane. Repeat the allowlist check after rollout. Once the runner is installed, execute a sandbox command or read a file through sandbox-service: runner registration alone does not exercise router authorization.

#### Edit a manually managed router with kubectl

If the runner ID is missing and you manage the Deployment directly, open it in your editor:

```bash
kubectl --context "$CTX" --namespace ate-system edit deployment/atenet-router
```

Under `spec.template.spec.containers`, find the container named `atenet-router`. In its `args` list, append the runner ID printed above to `--ingress-allowed-spiffe-ids=`. Keep it **one argument**, with commas and no spaces between IDs. For example, if the only existing caller is `atenet-client`, the change looks like this:

```diff
-        - --ingress-allowed-spiffe-ids=spiffe://cluster.local/ns/ate-system/sa/atenet-client
+        - --ingress-allowed-spiffe-ids=spiffe://cluster.local/ns/ate-system/sa/atenet-client,spiffe://cluster.local/ns/sandbox-system/sa/substrate-runner
```

Preserve **all** existing callers; substitute your actual runner ID for the example. If the flag is absent, add it once with the approved callers. If your ID is already listed, exit without saving.

After saving, wait for the router and verify an exact match in the deployed argument:

```bash
kubectl --context "$CTX" --namespace ate-system rollout status deployment/atenet-router
kubectl --context "$CTX" --namespace ate-system get deployment atenet-router --output json \
  | jq -e --arg id "$RUNNER_SPIFFE_ID" 'any(.spec.template.spec.containers[] | select(.name == "atenet-router") | .args[] | select(startswith("--ingress-allowed-spiffe-ids=")) | ltrimstr("--ingress-allowed-spiffe-ids=") | split(",")[]; . == $id)'
```

If GitOps or `ate-setup` also manages this Deployment, record the same addition in its source configuration or the next reconciliation can undo the edit.

## Step 4 — Build the workspace image and prepare the ActorTemplate

The example pins the published Linux/amd64 workspace image with workflow SDK 1.5.2 for n8n 3.5.4. The registry must be reachable by **atelet**, which pulls Actor images separately from Kubernetes Pods. To build for another n8n version, see the [ActorTemplate instructions in the quickstart](docs/quickstart-k8s-agent-substrate.md#1-check-or-create-the-required-resources).

```bash
envsubst '${ATESPACE} ${ACTOR_TEMPLATE} ${WORKLOAD}' < "$ex/ate/actor-template.yaml" | \
  kubectl ate --context "$CTX" --preview create actor-template --filename -
kubectl ate --context "$CTX" --preview get actor-template "$ACTOR_TEMPLATE" --atespace "$ATESPACE"
```

**Expected:** a non-empty `GOLDEN TAG` and no `ERROR`. The tag identifies the prepared snapshot for new Actors. ROOTFS restores workspace and root filesystem writes, without restoring running processes. If preparation stalls, check worker registration, image pull access, and snapshot storage. Templates are immutable: use a new name for a changed image.

## Step 5 — Set up TLS for sandbox-service

The API and runner use mutual TLS when the runner registers and when the API sends it requests. The example Helm values ask cert-manager to issue the four leaf certificates from a private CA created with the sandbox-service release. This CA is separate from the Substrate identities in step 3.

Check whether your cluster already has cert-manager. If it does, reuse that installation. On a fresh cluster, install it once using the [official Helm chart](https://cert-manager.io/docs/installation/helm/):

```bash
helm --kube-context "$CTX" upgrade --install cert-manager \
  oci://quay.io/jetstack/charts/cert-manager --version v1.21.3 \
  --namespace cert-manager --create-namespace \
  --set crds.enabled=true --wait --timeout 5m
```

For a fresh installation, keep `tls.certManager.autoCreate: true` in the example service values. The CA issuer is created during step 6. To keep an existing issuer, use the following values instead, replacing the name and kind to match your installation:

```yaml
tls:
  mode: certManager
  certManager:
    autoCreate: false
    issuerRef:
      name: sandbox-ca
      kind: Issuer
      group: cert-manager.io
```

**Expected:** cert-manager is Ready before installing sandbox-service. A referenced `Issuer` must already be Ready in the service namespace; a `ClusterIssuer` is cluster-scoped.

## Step 6 — Install sandbox-service and check runner registration

Follow the [sandbox-service Helm install commands](docs/quickstart-k8s-agent-substrate.md#2-install-sandbox-service), starting at the runner image build. For `RUNNER_IMAGE`, use a registry the Kubernetes nodes can pull from. Wait until both the API Deployment and the runner StatefulSet are ready:

```bash
kubectl --context "$CTX" --namespace "$SERVICE_NS" rollout status deployment/sandbox-api
kubectl --context "$CTX" --namespace "$SERVICE_NS" rollout status statefulset/sandbox-substrate-runner
```

Check registration through the API. In a second terminal with the same context and namespace variables, open a loopback port-forward:

```bash
kubectl --context "$CTX" --namespace "$SERVICE_NS" port-forward svc/sandbox-api 8080:8080
```

Back in the first terminal, send the API key as a header without printing it. This example uses the chart-generated `sandbox-auth` Secret:

```bash
{
  printf 'X-Api-Key: '
  kubectl --context "$CTX" --namespace "$SERVICE_NS" get secret sandbox-auth \
    --output jsonpath='{.data.api-keys}' | base64 -d
  printf '\n'
} | curl --fail --silent --show-error --header @- http://127.0.0.1:8080/admin/runners \
  | jq '.runners[] | {id, healthy, cordoned}'
```

**Expected:** `sandbox-substrate-runner-0` reports `healthy: true` and `cordoned: false`. Registration checks the API-to-runner link. To verify the Actor path too, create a disposable sandbox, execute a command and delete it through the [sandbox-service API](docs/API.md#post-sandboxes).

## Step 7 — Connect stock n8n to sandbox-service

**Optional, recommended:** [create a tenant-scoped key](docs/quickstart-k8s-agent-substrate.md#optional-create-a-tenant-key) so n8n can manage only its own sandboxes. Skip creation if you already have a tenant key. A trusted single-instance installation can instead use an existing sandbox-service admin key, but that gives n8n access to every tenant. Authentication is required in all cases.

**Required:** [configure the n8n Helm release](docs/quickstart-k8s-agent-substrate.md#install-n8n). Set `N8N_INSTANCE_AI_SANDBOX_PROVIDER=n8n-sandbox`, point `N8N_SANDBOX_SERVICE_URL` at `http://sandbox-api.${SERVICE_NS}.svc:8080`, and supply the chosen API key through a Secret in the n8n namespace. The earlier port-forward is for the operator; the n8n Pod uses the Service directly.

**Checkpoint:** ask the Assistant or a custom Agent to run `echo sandbox-$((6*7))` with its sandbox tool. Check that the **tool result** contains `sandbox-42`. This verifies the n8n-to-service connection with the credentials you selected.
