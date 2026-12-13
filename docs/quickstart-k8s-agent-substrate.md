# Quickstart: Agent Substrate on Kubernetes

This guide covers running the n8n Sandbox Service with an in-cluster Agent Substrate runner.

- [Quick test with a new Kind cluster](#quick-test-with-a-new-kind-cluster)
- [Requirements](#requirements)
- [Helm values for sandbox-service](#helm-values-for-sandbox-service)
- [Verify the deployment](#3-verify)

## How the n8n Sandbox Service runner integrates with Agent Substrate

The Substrate runner uses two network paths. It calls the **ATE Control API** over gRPC to create, resume, suspend, and delete Actors. It sends **command and file requests** over HTTPS to the **ATE router**, which uses the `ate-target-actor` header to forward each request to the sandbox daemon inside the intended Actor. When an Actor is suspended, the runner explicitly resumes it through the Control API before forwarding the request.

### Authenticate to the Control API

Kubernetes issues a short-lived JWT for the runner’s ServiceAccount. The Helm chart requests it through a projected `serviceAccountToken` volume, with the audience set by `runner.substrate.tokenAudience` (`api.ate-system.svc` by default). The runner reads the current token from `/run/substrate/token` and sends it as a bearer token on each gRPC call.

The ATE Control API validates the token. To authorize lifecycle calls, grant `user:system:serviceaccount:<namespace>:<service-account>` the `editor` role in the target Atespace’s access policy.

### Authenticate to the ATE router

The runner uses mTLS to connect to the router. The Helm chart requests a Pod Identity X.509 certificate through a Kubernetes `podCertificate` projected volume using the `podidentity.podcert.ate.dev/identity` signer. Substrate’s `podcertcontroller` signs the certificate, and Kubernetes mounts the certificate and private key together at `/run/substrate/bundle.pem`.

The certificate carries the runner’s SPIFFE ID, `spiffe://<trust-domain>/ns/<namespace>/sa/<service-account>`. Add that ID to the ATE router’s `ingressAllowedSPIFFEIDs` configuration so it accepts the runner’s requests.

### Actor template and web egress

**ActorTemplate.** The runner uses an existing ActorTemplate to create sandbox Actors in Agent Substrate. Set the Atespace and template name in the Helm values. The chart passes both settings to the runner as environment variables.

**EgressPolicy.** The runner creates an Actor-scoped policy named `default` before resuming the Actor. When sandbox internet access is enabled, the configured public egress hosts determine which destinations the Actor can reach. An empty host list causes requests for internet-enabled sandboxes to fail. When internet access is disabled, the runner creates the policy with no outbound rules.

| Name | Helm path and default | Environment variable and default |
| --- | --- | --- |
| Atespace | `runner.substrate.atespace` (default `""`, required) | `SUBSTRATE_ATESPACE` (no default, required) |
| ActorTemplate | `runner.substrate.actorTemplate` (default `""`, required) | `SUBSTRATE_ACTOR_TEMPLATE` (no default, required) |
| Allowed public egress hosts | `runner.substrate.publicWebHosts` (default `[]`) | `SUBSTRATE_PUBLIC_WEB_HOSTS` (empty by default, comma-separated when set) |

## Quick test with a new Kind cluster

Run the Make target from the sandbox-service checkout. It calls the [Kind deployment script](../scripts/deploy-substrate-kind.sh), which installs ATE v1.0.1 with gVisor and RustFS, builds and pushes the API, runner, and Actor images to the local Kind registry, verifies offline and public-mode sandboxes, and installs stock n8n with a tenant-scoped key. The demo allows only `registry.npmjs.org` for public-mode sandboxes so Assistant can start a sandbox. Use a new cluster name and a local amd64 Docker host with room for an 8 GiB worker plus the control plane. Install Make, Go, Kind, Docker Buildx, and the command-line tools listed below; the script builds its own `kubectl-ate` plugin.

```bash
make up-substrate-kind KIND_CLUSTER_NAME=n8n-ate-demo
# Or: bash scripts/deploy-substrate-kind.sh deploy n8n-ate-demo
```

The script prints the port-forward command for opening n8n on `http://localhost:5684`. To delete the test cluster, its data (including n8n and RustFS), and its dedicated kubeconfig, run:

```bash
make down-substrate-kind KIND_CLUSTER_NAME=n8n-ate-demo
# Or: bash scripts/deploy-substrate-kind.sh delete n8n-ate-demo
```

Stop any port-forward you started for this cluster. The shared Kind registry and its images are kept. Use the manual steps below for an existing cluster.

## Requirements

- **Agent Substrate v1.0.1 or later** with a ready gVisor WorkerPool and [working snapshot storage](https://github.com/agent-substrate/substrate/blob/v1.0.1/docs/guides/operator-install.md#snapshot-storage).
- **Kubernetes** with `PodCertificateRequest`, `ClusterTrustBundle`, and `ClusterTrustBundleProjection`. These features are enabled by default starting with Kubernetes 1.37. Check that the certificate APIs used by your ATE release are served.
- **API–runner mTLS certificates.** The Helm commands below use cert-manager; you can also supply existing TLS Secrets.
- **Tools:** [kubectl](https://kubernetes.io/docs/tasks/tools/), [Helm](https://helm.sh/docs/intro/install/), [crane](https://github.com/google/go-containerregistry/tree/main/cmd/crane), `envsubst`, `jq`, and `curl`. To build and publish images, you also need Make, Git, Docker with Buildx, and push access to your registry.

## Prepare the environment

Install the `kubectl-ate` plugin from the [release matching your ATE installation](https://github.com/agent-substrate/substrate/releases). Download the binary and `.sha256` file for your platform, verify the checksum, and install the binary as `kubectl-ate` on your `PATH`. You can also [build it from the matching source checkout](https://github.com/agent-substrate/substrate/blob/v1.0.1/docs/reference/kubectl-ate.md#running-the-cli). Check the plugin with `kubectl ate --version`.

Check your Kubernetes context before beginning:

```bash
kubectl config get-contexts
kubectl config current-context
```

If it points to the wrong cluster, select the correct context once and confirm it:

```bash
kubectl config use-context '<target-context>'
kubectl config current-context
```

Use the same kubeconfig and context throughout the manual steps, including in the port-forward terminal. Run the sandbox-service steps from the repository root in one Bash shell.

## 1. Check or create the required resources

The [quickstart resources](quickstart-k8s-agent-substrate-resources/ate/) contain the ATE access policy and ActorTemplate manifests. Set the names to match your installation. Run each create command only if the corresponding resource is missing; a permission or connectivity error is not a missing resource.

Set the environment variables:

```bash
set -euo pipefail
export REGISTRY="${REGISTRY:-<your-registry>/<project>}"  # Registry reachable by Kubernetes and atelet.
export SERVICE_NS="${SERVICE_NS:-sandbox-system}"         # Namespace for the sandbox-service API and runner.
export RUNNER_SA="${RUNNER_SA:-substrate-runner}"         # Runner ServiceAccount for the JWT and SPIFFE identity.
export WORKER_NS=sandbox-workers                          # Namespace of the existing ATE WorkerPool.
export WORKLOAD=n8n-workspaces                            # Value of that WorkerPool's workload label.
export ATESPACE=agent-workspaces                          # ATE namespace for the ActorTemplate and Actors.
export ACTOR_TEMPLATE=workspace-rootfs-v2                 # Template name used to create sandbox Actors.
resources=docs/quickstart-k8s-agent-substrate-resources
```

Check that a matching worker is active before preparing the ActorTemplate:

```bash
kubectl ate get workers --namespace "$WORKER_NS" --selector "workload=$WORKLOAD"
```

### Create and label the runner namespace

Create the namespace if missing. The standard ATE NetworkPolicy admits Control API traffic from eligible pods in namespaces labeled `ate.dev/api-access=true`. Label the runner namespace if permitted by your platform operator. The runner still needs the Atespace binding below.

```bash
existing=$(kubectl get namespace "$SERVICE_NS" --ignore-not-found --output name)
if [ -z "$existing" ]; then
  kubectl create namespace "$SERVICE_NS"
fi
kubectl label namespace "$SERVICE_NS" ate.dev/api-access=true --overwrite
```

### Grant the runner access to its Atespace

The Substrate runner needs an `editor` role binding in the target Atespace to manage Actors through the ATE Control API. An Atespace is separate from the Kubernetes namespace. Check that it exists:

```bash
kubectl ate get atespace "$ATESPACE"
```

If the Atespace is missing, create it as an ATE global owner:

```bash
kubectl ate create atespace "$ATESPACE"
```

Check the Atespace's access policy as an authorized ATE operator:

```bash
kubectl ate get access-policy --atespace "$ATESPACE"
```

If the policy is missing, create it from the [runner access policy manifest](quickstart-k8s-agent-substrate-resources/ate/access-policy.yaml):

```bash
envsubst '${SERVICE_NS} ${RUNNER_SA}' < "$resources/ate/access-policy.yaml" \
  | kubectl ate create access-policy --atespace "$ATESPACE" --filename -
```

If the policy already exists, confirm that `user:system:serviceaccount:<service-namespace>:<runner-service-account>` has the `editor` role. To add a missing binding, export the policy with `--output yaml`, preserve its existing bindings and `metadata.uid` and `metadata.version`, and submit the edited file with `kubectl ate update access-policy --atespace "$ATESPACE" --filename policy.yaml`.

### Authorize the runner on the ATE router

The Atespace policy authorizes lifecycle calls. For file and command requests, the [ATE router](https://github.com/agent-substrate/substrate/blob/v1.0.1/docs/guides/operator-install.md#ingress-to-actors) checks the SPIFFE ID in the runner's projected client certificate. Use the runner ServiceAccount, not the n8n ServiceAccount.

`TRUST_DOMAIN` is the part between `spiffe://` and the first `/`. The [bundled ATE PodIdentity signer](https://github.com/agent-substrate/substrate/blob/v1.0.1/docs/guides/authentication.md#pods-in-the-substrate-cluster) uses `cluster.local`, so the defaults below produce `spiffe://cluster.local/ns/sandbox-system/sa/substrate-runner`.

If your platform uses a custom signer, use the domain from the runner certificate's SPIFFE URI. The signer determines this value independently of the Kubernetes context, API endpoint, and Atespace name.

```bash
TRUST_DOMAIN=cluster.local  # ATE PodIdentity signer's trust domain.
RUNNER_SPIFFE_ID="spiffe://${TRUST_DOMAIN}/ns/${SERVICE_NS}/sa/${RUNNER_SA}"
printf 'Runner SPIFFE ID: %s\n' "$RUNNER_SPIFFE_ID"

# Check the ATE router's SPIFFE allowlist in its deployement arguments.
kubectl --namespace ate-system get deployment atenet-router --output json \
  | jq -r '.spec.template.spec.containers[] | select(.name == "atenet-router") | .args[] | select(startswith("--ingress-allowed-spiffe-ids="))'
```

If the exact ID is present, skip to [Prepare the ActorTemplate](#prepare-the-actortemplate). Otherwise, append it to the allowlist, preserving all existing callers.

```diff
-        - --ingress-allowed-spiffe-ids=spiffe://cluster.local/ns/ate-system/sa/atenet-client
+        - --ingress-allowed-spiffe-ids=spiffe://cluster.local/ns/sandbox-system/sa/substrate-runner,spiffe://cluster.local/ns/ate-system/sa/atenet-client
```

After applying the change, wait for the rollout and confirm the exact ID is present:

```bash
kubectl --namespace ate-system rollout status deployment/atenet-router
kubectl --namespace ate-system get deployment atenet-router --output json \
  | jq -e --arg id "$RUNNER_SPIFFE_ID" 'any(.spec.template.spec.containers[] | select(.name == "atenet-router") | .args[] | select(startswith("--ingress-allowed-spiffe-ids=")) | ltrimstr("--ingress-allowed-spiffe-ids=") | split(",")[]; . == $id)'
```

### Prepare the ActorTemplate

Build the Actor workspace image from the repository root. This target builds for `linux/amd64` and loads the image into local Docker. It includes workflow SDK **1.5.2** for n8n **3.5.4**. For a different n8n version, build [Dockerfile.actor](../Dockerfile.actor) with `--build-arg WORKFLOW_SDK_VERSION=...` set to the SDK version shipped with that release.

Set `REGISTRY` to your registry and project in step 1 (for example, `registry.example.com/my-project`). Push the image to a registry that **atelet** can pull from. For a private registry, configure pull access in your ATE installation.

```bash
make docker-substrate-actor-amd64
ACTOR_IMAGE_TAG="$REGISTRY/actor:git-$(git rev-parse --short HEAD)"
docker tag n8n-sandbox-service-actor:latest-amd64 "$ACTOR_IMAGE_TAG"
docker push "$ACTOR_IMAGE_TAG"
```

Set `WORKLOAD` to the `workload` label value on the gVisor WorkerPool. The [ActorTemplate manifest](quickstart-k8s-agent-substrate-resources/ate/actor-template.yaml) uses that value in `workerSelector.matchLabels` to select the workers. Review its resource limits and create the template only if the name is missing. `crane` resolves the pushed tag to the digest ATE requires.

```bash
ACTOR_IMAGE="${ACTOR_IMAGE_TAG}@$(crane digest "$ACTOR_IMAGE_TAG")"
export ACTOR_IMAGE
envsubst '${ATESPACE} ${ACTOR_TEMPLATE} ${WORKLOAD} ${ACTOR_IMAGE}' \
  < "$resources/ate/actor-template.yaml" \
  | kubectl ate --preview create actor-template --filename -
kubectl ate --preview get actor-template "$ACTOR_TEMPLATE" --atespace "$ATESPACE"
```

Wait for a golden tag and no error. The Actor image installs the SDK directly in `/home/user/workspace`; its writable files need a ROOTFS checkpoint to survive suspend and restore.

## 2. Install sandbox-service

**Set up mutual TLS.** The sandbox-service release uses cert-manager to create a namespaced CA issuer for the API and runner. This CA is separate from the runner's ATE identity. Reuse cert-manager if installed; otherwise install the [official chart](https://cert-manager.io/docs/installation/helm/) once:

```bash
helm upgrade --install cert-manager \
  oci://quay.io/jetstack/charts/cert-manager --version v1.21.3 \
  --namespace cert-manager --create-namespace \
  --set crds.enabled=true --wait --timeout 5m
```

To use an existing issuer, set `tls.certManager.autoCreate: false` and set `tls.certManager.issuerRef` to its name, kind (`Issuer` or `ClusterIssuer`), and group (`cert-manager.io`). A namespaced `Issuer` must be Ready in `SERVICE_NS`. You can also [use existing TLS Secrets](cert-manager-k8s.md).

Build the **runner** image from this checkout, or set `RUNNER_IMAGE` to an existing digest and skip the build. Kubernetes pulls this image separately from the Actor image pulled by atelet.

```bash
runner_tag="$REGISTRY/runner-substrate:$(git rev-parse --short HEAD)"
docker buildx build --platform linux/amd64 --push -t "$runner_tag" -f Dockerfile.runner-substrate .
digest=$(crane digest "$runner_tag")
export RUNNER_IMAGE="$REGISTRY/runner-substrate@$digest"
```

### Helm values for sandbox-service

Run the command below for a fresh install. The YAML between `<<EOF` and `EOF` is the configuration Helm receives. It selects the Substrate runner and sets its ServiceAccount, Atespace, ActorTemplate, and image. `RUNNER_SA` must match the Atespace binding and router allowlist. The chart already defaults to one runner replica.

```bash
helm upgrade --install sandbox charts/n8n-sandbox-service \
  --namespace "$SERVICE_NS" --values - --wait --timeout 5m <<EOF
fullnameOverride: sandbox
auth:
  autoGenerate: true
tls:
  mode: certManager
  certManager:
    autoCreate: true
runner:
  isolation: substrate
  substrate:
    createServiceAccount: true
    serviceAccountName: "$RUNNER_SA"
    atespace: "$ATESPACE"
    actorTemplate: "$ACTOR_TEMPLATE"
    image: "$RUNNER_IMAGE"
    # Optional: uncomment to allow public workspaces to reach trusted hosts.
    # publicWebHosts:
    #   - registry.npmjs.org
EOF
```

- **Cluster-specific settings:** override `runner.substrate.apiEndpoint`, `tokenAudience`, or `routerUrl` if your ATE installation differs from the defaults. For storage, ingress, and registry settings, see the [chart README](../charts/n8n-sandbox-service/README.md).

The Substrate runner supports general workspaces; shared service volumes and Code-node task sandboxes are not supported.

On a fresh install the chart creates the runner ServiceAccount and the `sandbox-auth` Secret. Upgrades reuse the live credentials. For an existing identity and Secret, set `runner.substrate.createServiceAccount=false`, `auth.autoGenerate=false` and `auth.existingSecret` to your Secret name. Use an existing Secret for render-only GitOps: `helm template` cannot look up live credentials. Protect Helm release Secrets too.

## 3. Verify

In a second terminal, check `kubectl config current-context`, set `SERVICE_NS` to the namespace from step 1, and forward the API port:

```bash
kubectl --namespace "$SERVICE_NS" port-forward service/sandbox-api 8080:8080
```

Back in the first shell, check API health and runner registration. The second request uses the generated admin key without printing it. If you supplied an existing Secret, adjust its name and key field below.

```bash
curl -fsS http://127.0.0.1:8080/healthz

admin_header() {
  printf 'X-Api-Key: '
  kubectl --namespace "$SERVICE_NS" get secret sandbox-auth \
    --output jsonpath='{.data.api-keys}' | base64 --decode
  printf '\n'
}
admin_header | curl -fsS -H @- http://127.0.0.1:8080/admin/runners \
  | jq '.runners[] | {id, healthy, cordoned}'
```

Expect `sandbox-substrate-runner-0` with `healthy: true` and `cordoned: false`. To check the ATE path as well, create an offline sandbox and execute a command through the API:

```bash
sandbox_id=$(admin_header | curl -fsS -H @- -H 'Content-Type: application/json' \
  --data '{"egress":"none","ephemeral":true}' http://127.0.0.1:8080/sandboxes | jq -er '.id')
admin_header | curl -fsS -H @- -H 'Content-Type: application/json' \
  --data '{"command":"echo substrate-ok","timeout_ms":10000}' \
  "http://127.0.0.1:8080/sandboxes/$sandbox_id/executions"
admin_header | curl -fsS -H @- -X DELETE "http://127.0.0.1:8080/sandboxes/$sandbox_id"
```

Expect `substrate-ok` and an `exit` event with `exit_code: 0`. Run the delete command separately if the execution request fails.

## Troubleshooting

- **The runner is not ready:** verify that the WorkerPool has an active worker and the ActorTemplate has a golden tag. Check the runner's Control API access and Atespace binding.
- **Lifecycle calls work, but commands or file requests fail:** check the router's SPIFFE allowlist and the runner's projected certificate and trust bundle. After ATE CA rotation, roll out the runner to reload its trust roots.
- **Public-mode creation fails:** the default empty `runner.substrate.publicWebHosts` list refuses public requests, including those from n8n Assistant in 3.5.4. Configure trusted hostnames (HTTP on port 80 and TLS passthrough on port 443). A sole `'*'` allows HTTP on port 80 and TLS passthrough on all ports. It does not filter resolved destination IPs. Existing Actors retain their policies after Helm upgrades.
- **Files appear missing after a worker is removed:** async ROOTFS suspension first saves a local checkpoint. Before removing a node, verify that the latest generation's `durableSnapshot.state` is `SNAPSHOT_STORAGE_STATE_COMPLETED`. ROOTFS restores files, not running processes.
- **Changing the ActorTemplate:** keep the previous template while old sandboxes drain. Set `SUBSTRATE_PREVIOUS_ACTOR_TEMPLATE` in `runner.extraEnv` so the runner can still serve them.

**Cleanup:** delete disposable sandboxes through sandbox-service before uninstalling its Helm release. Keep PVCs, snapshots, templates, router identities and CA material while they are still in use. Uninstalling the release does not reclaim ATE Actors.
