# Run stock n8n with a Substrate sandbox runner

Use this walkthrough when you already operate [Agent Substrate v1.0.0](https://github.com/agent-substrate/substrate/blob/v1.0.0/docs/guides/operator-install.md). It installs two Helm releases: `vanilla` (official n8n 3.5.4, amd64) and `sandbox` (sandbox-service API and Substrate runner). Select **`n8n-sandbox`** in n8n. Only the runner talks to the ATE Control API and router. Actor files and command output travel through the normal sandbox-service API.

## 1. Prepare images and an isolated workspace

Use Bash from the root of this checkout. You need Docker Buildx, Helm, kubectl with the v1.0.0 `ate` plugin, `jq`, `envsubst`, `crane`, a default RWO StorageClass, cert-manager, and a working ATE gVisor WorkerPool and snapshot backend. The target cluster must support PodCertificate and ClusterTrustBundle projections. Give atelet registry access separately from the Kubernetes image-pull identity.

```bash
set -euo pipefail
export KUBECTL_CONTEXT='<target-context>'
k() { kubectl --context "$KUBECTL_CONTEXT" "$@"; }
a() { kubectl ate --context "$KUBECTL_CONTEXT" --preview "$@"; }
h() { helm --kube-context "$KUBECTL_CONTEXT" "$@"; }
export ATE_CLIENT_SERVICE_ACCOUNT=ate-operator  # or authenticate the CLI with your operator token file
ex=docs/examples/substrate
REGISTRY='<your-registry>/<project>'
docker buildx build --platform linux/amd64 --push -t "$REGISTRY/runner-substrate:poc" -f Dockerfile.runner-substrate .
make docker-substrate-actor-amd64
# yq v4: select the local Actor image built by CI from the chart defaults.
local_actor=$(helm show values charts/n8n-sandbox-service | yq -r '.runner.substrate.actorImage')
docker tag "$local_actor" "$REGISTRY/workspace:poc"
docker push "$REGISTRY/workspace:poc"
export RUNNER_IMAGE="$REGISTRY/runner-substrate@$(crane digest "$REGISTRY/runner-substrate:poc")"
export ACTOR_IMAGE="$REGISTRY/workspace@$(crane digest "$REGISTRY/workspace:poc")"
```

The Actor image contains the workspace SDK for the pinned n8n version. The SDK is installed directly in `/home/user/workspace`. The template starts the daemon without a workspace mount. Edits depend on a ROOTFS checkpoint; a volumes-only checkpoint would not preserve them.

```bash
k create namespace n8n-runner-poc
k label namespace n8n-runner-poc ate.dev/api-access=true
# Create n8n-app only if the namespace does not exist.
k get namespace n8n-app || k create namespace n8n-app
a create atespace n8n-runner-poc
a create access-policy -a n8n-runner-poc -f "$ex/access-policy.yaml"
a get workers -l workload=n8n-sandbox
envsubst '${ACTOR_IMAGE}' < "$ex/actor-template.yaml" | a create actor-template -f -
a get actor-template workspace-rootfs-v2 -a n8n-runner-poc
```

Check for an active worker and wait for a non-empty golden tag. If your existing pool uses a different label, adjust the ActorTemplate selector before creating the template. **Add `spiffe://cluster.local/ns/n8n-runner-poc/sa/substrate-runner` to the ATE router's `--ingress-allowed-spiffe-ids`** and wait for its rollout. Preserve existing identities. The editor binding authorizes lifecycle RPCs; it does not authorize file and exec traffic through the router. This SPIFFE allowlist is cluster-wide: trust the runner as infrastructure.

## 2. Install sandbox-service

The API and runner use mutual TLS. With cert-manager already installed, the example values set `tls.certManager.autoCreate: true`: Helm provisions a namespaced CA issuer as part of the service release. For an existing installation, keep its CA by setting `autoCreate: false` and `tls.certManager.issuerRef` to its name, kind (`Issuer` or `ClusterIssuer`), and group. See the [chart options](../charts/n8n-sandbox-service/README.md#cert-manager) or [provide existing TLS Secrets](cert-manager-k8s.md).

```bash
h upgrade --install sandbox charts/n8n-sandbox-service -n n8n-runner-poc \
  -f "$ex/service-values.yaml" --set-string runner.substrate.image="$RUNNER_IMAGE" \
  --set-string runner.substrate.actorImage="$ACTOR_IMAGE" --wait --timeout 5m
k -n n8n-runner-poc get pods,svc
```

For fresh installs the example creates the `substrate-runner` ServiceAccount and `sandbox-auth` Secret as ordinary release resources. Upgrades reuse the live credentials. For an existing installation with externally managed resources, **keep** `runner.substrate.createServiceAccount=false`, `auth.autoGenerate=false` and `auth.existingSecret=sandbox-auth`. Do not delete the old identity or keys. Use an existing Secret for render-only GitOps: `helm template` cannot look up live credentials. Protect Helm release Secrets as well as application Secrets.

With `publicWebHosts: ['*']`, **Sandbox internet access** selects one of two ATE Actor `default` egress policies before resume. On: all hostnames, HTTP on port 80 and TLS passthrough on all ports. Off: an empty rule list, including no external DNS. The switch selects a different workspace identity; it does not edit the golden template. Inspect either Actor with `a get egress-policy <actor-name> -a n8n-runner-poc -o yaml`. A wildcard hostname policy is not a public-IP filter: enforce private, metadata and cluster destination restrictions on the actual egress path before enabling it for untrusted workloads. To restrict public workspaces instead, list exact trusted hosts (HTTP/80 and TLS/443); an empty list refuses public creates. Existing Actors retain their stored policy across Helm upgrades. To migrate them without deleting workspace files, update only known public Actors' policies with the ATE CLI, retaining the policy UID and version.

ATE CPU and memory limits come from the template. Shared service volumes and Code-node task sandboxes are not supported by this runner. Use a dedicated API/runner fleet with consistent capabilities.

### Automatic ATE provisioning

As an alternative to manually creating the access policy and ActorTemplate, the API image can run `sandbox-api bootstrap-substrate` in an ordinary Helm-managed Job. **Create the Atespace first**, and check for a matching active worker. The runner namespace still needs Control API access and the router must authorize the runner's SPIFFE ID. The chart uses the existing Substrate router by default. To use a platform-managed dedicated router, set `runner.substrate.routerUrl` to its HTTPS Service address. ATE v1.0.0 binds the ingress router's system identity on both the Control API and workers; Helm cannot deploy an independent second router identity just by creating a Deployment.

Provide a short-lived ATE token in an existing Secret in the release namespace under key `token`. The credential must be authorized to create or update the target Atespace's policy and create its template. Prefer an Atespace owner; to bootstrap a space with no access policy, use an existing ATE global owner. Keep the Secret in a namespace where only trusted operators can read Secrets, create Pods, or exec into the Job. The chart mounts it only in the Job. The Job also uses the runner ServiceAccount's projected token and client certificate to verify the resulting access, including an actual `/healthz` request to a disposable offline Actor through the configured router. It deletes the probe afterward.

Add these values to the sandbox-service release. Use the bootstrap-capable build of `Dockerfile.api` via `api.image` and a matching build of `Dockerfile.runner-substrate` via `runner.substrate.image`. Pin the API image by digest before mounting the bootstrap token. Replace the example image digests and worker labels:

```yaml
api:
  image:
    repository: registry.example.com/sandbox/api
    tag: build@sha256:<api-image-digest>
  substrateBootstrap:
    enabled: true
    existingSecret: substrate-bootstrap
    workerSelector:
      matchLabels:
        workload: n8n-sandbox
    cpuMillicores: 1000
    memoryMiB: 512
runner:
  substrate:
    image: registry.example.com/sandbox/runner-substrate@sha256:<runner-image-digest>
    actorImage: registry.example.com/sandbox/workspace@sha256:<digest>
```

The Job uses `runner.substrate.atespace` and `actorTemplate`. Helm passes the limits as `SANDBOX_API_SUBSTRATE_CPU_MILLICORES` and `SANDBOX_API_SUBSTRATE_MEMORY_MIB` to the Job. They limit **each Actor**, not the runner Pod. The Job adds a missing runner binding without dropping other members, verifies the immutable template and waits for its golden tag. The runner checks the same template configuration before becoming ready and before each new Actor allocation. Choose a **new template name** to change the image or limits. Keep the previous template available for existing sandboxes.

For synchronous install verification, add `--wait --wait-for-jobs --timeout 10m` to the Helm command. Check the `substrate-bootstrap` Job's logs if it fails. Updating the token Secret alone does not rerun a completed Job; set a new `api.substrateBootstrap.revision` to retry with a fresh token. You can remove the short-lived token Secret after completion. Uninstalling the release does not remove its ATE template, policy or Actors.

## 3. Connect the n8n Helm release

Mint a tenant-scoped key using [`POST /admin/tenants`](API.md#post-admintenants). Give n8n the tenant key, not the admin or runner secrets. For example, with `kubectl --context "$KUBECTL_CONTEXT" -n n8n-runner-poc port-forward svc/sandbox-api 18683:8080` in another terminal:

```bash
umask 077
secrets=$(mktemp -d); trap 'rm -rf "$secrets"' EXIT
{ printf 'X-Api-Key: '; k -n n8n-runner-poc get secret sandbox-auth -o jsonpath='{.data.api-keys}' | base64 -d; printf '\n'; } > "$secrets/header"
curl -fsS -H @"$secrets/header" -H 'Content-Type: application/json' \
  -d '{"name":"vanilla-n8n","max_sandboxes":8}' http://127.0.0.1:18683/admin/tenants \
  | jq -erj '.key.api_key' > "$secrets/tenant-key"
k -n n8n-app create secret generic vanilla-sandbox-tenant --from-file=api-key="$secrets/tenant-key"
h upgrade --install vanilla oci://8gears.container-registry.com/library/n8n --version 2.1.1 \
  -n n8n-app -f "$ex/n8n-values.yaml" --wait --timeout 5m
k -n n8n-app port-forward svc/vanilla-n8n 18678:80
```

Open **http://localhost:18678**. Complete owner setup and configure a model. These HTTP/cookie settings are for loopback only. The n8n service port is **80**; the pod listens on **5678**. An explicit `N8N_PORT=5678` prevents a Kubernetes service-link variable being parsed as a port.

**Migrating an existing instance?** Stop source writes, copy the complete n8n data volume to a separate PVC, and preserve the original encryption key (including any Secret used to supply it). Sync the copy and verify the SQLite integrity, credential count and settings JSON before use. Check that the clone won't activate duplicate workflows, webhooks or pending executions. Restart the original. For the clone set `main.persistence.type=existing` and `main.persistence.existingClaim=<copied-pvc>` in the n8n release. Don't point two n8n mains at one SQLite volume or export LLM credentials in plaintext. Logging in verifies the owner record; a successful model response verifies credential usability.

## 4. Verify and troubleshoot

1. In Assistant or a custom Agent preview, request a sandbox tool call that writes a random marker under `/home/user/workspace` and reads it back. Wait for the tool result, not just a model-generated answer. Address any UI approval prompt.
2. Observe `a get actors -a n8n-runner-poc`. Inspect `a get egress-policy <actor> -a n8n-runner-poc -o yaml`. An offline Actor should have no rules. For a known public test hostname, verify public access and offline refusal.
3. Leave the workspace idle. The example sets `idleStopAfter: 5m` and sweeps every 30s. For a **non-ephemeral** sandbox, re-read the marker through the same sandbox ID after suspension. Like stopping and starting a Docker/Sysbox container, a ROOTFS restore keeps writable root filesystem changes and durable volumes, but starts fresh processes without saved RAM or CPU registers. ATE acknowledges async suspend once the checkpoint is local. The object-store upload finishes later: `SUSPENDED` alone does not mean safe to remove the node. Inspect the latest generation's `durableSnapshot.state` for `SNAPSHOT_STORAGE_STATE_COMPLETED`. Ephemeral sandboxes can be deleted at idle stop instead.

   For an immutable template upgrade in the same dedicated Atespace, keep the old template and optionally set `SUBSTRATE_PREVIOUS_ACTOR_TEMPLATE` in `runner.extraEnv` to its exact name until old Actors drain. They retain their original fidelity. Only new Actors use the new template.
4. To check a long execution, request `sleep 360` and then a unique output with `timeout: 370000`. ATE's default route deadline is five minutes. The runner can follow the **same execution ID** after a midstream disconnect. Check for one initial POST, a follow GET, and one exit result. Do not retry arbitrary commands by issuing a second POST.

If the API is Ready but creates fail, check registration and template readiness. If lifecycle works but files/exec fail, check router SPIFFE authorization, CA trust and mounted cert/key. If setup repeatedly times out before a tool runs, verify the image workspace, SDK version and npm registry access. After ATE CA rotation roll out the runner to reload its trust roots. A crashed Actor or interrupted create may need operator reconciliation; inspect the dedicated Atespace rather than deleting by prefix across the cluster.

**Cleanup:** delete disposable sandboxes through the authenticated sandbox-service API **before** uninstalling its Helm release. Keep PVCs, snapshots, template, router allowlist entry and CA until you have confirmed they are no longer in use. Uninstalling the Helm release does not reclaim ATE Actors, and deleting an Actor removes that workspace.

### Tested on Talos (2026-12-08)

With an existing ATE v1.0.0 control plane and a new Atespace, service account and template, both Helm releases ran on Kubernetes 1.37.0. Playwright signed in with the copied owner account and the stock Assistant returned the sandbox arithmetic result. A custom Agent returned the output of a six-minute command: the ATE router closed the initial POST at 300 seconds, a GET reattached, and sandbox-service completed the same execution at 360 seconds. A separate non-ephemeral offline sandbox could not reach the public test host. It suspended after 318.5 seconds, resumed with its marker file intact, and disappeared from the Atespace after API deletion. The public sandbox reached the allowlisted host. These checks cover one runner, not multi-runner failover.

For the ROOTFS template, three two-Actor bursts per mode measured median suspend acknowledgement at 1.00 s synchronous and 0.29 s asynchronous (4 MiB of fresh rootfs data per Actor per burst). Both workspace and rootfs markers survived immediate wake; the old process did not. The final async checkpoint left asleep went from pending to completed in about five minutes. These are measurements from one node, not a durability or latency guarantee.
