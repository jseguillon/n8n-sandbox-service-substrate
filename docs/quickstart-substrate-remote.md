# Agent Substrate remote adapter proof of concept

This is a trusted-lab integration against experimental n8n Sandbox Service
commit `b2c68a840306ebbdfd63b302fbc40793139b406f` (the stack ending in
[#525](https://github.com/n8n-io/n8n-sandbox-service/pull/525)). The design,
build location and deployment are subject to change. The adapter has its own
binary and image, but is built and deployed from this fork for now. It can
move to another repository by generating Go bindings into its own package
from the same pinned remote-runtime proto and moving the adapter code and
image build together. The runner must not import adapter code.

- Lifecycle: `runner-remote → gRPC/TLS + bearer → adapter → ATE Control API/TLS + projected token`.
- Workspace: `runner-remote → mTLS CONNECT on atenet-router → HTTP daemon on Actor port 8081`.
- The adapter returns a fixed router origin, `ate-target-actor` and an
  Actor-specific CONNECT authority. The runner shares one origin-scoped
  transport between its health probe and workspace proxy. It reloads the
  projected key pair on new TLS handshakes. The adapter never proxies commands.
- The daemon runs in the stock digest-pinned n8n sandbox image without a
  command or entrypoint override. The ActorTemplate probes `/healthz:8081`.
- Workspace only, no volumes and offline requests only. The runner passes
  the create-time egress mode and blocked CIDRs; the adapter installs an
  empty ATE policy before waking an offline Actor. It rejects `PUBLIC`
  rather than ignoring any requested restriction.

## Before deploying

Use a disposable Kind cluster with Agent Substrate and an active WorkerPool,
a dedicated Atespace and a dedicated Sandbox Service API with no other
eligible runner. This example does not provision the API, Substrate
controllers, certificates or NetworkPolicies. Do not send customer workloads
to the POC. Substrate v1.0 does not expose every isolation control in the
n8n remote runtime contract (notably no-new-privileges and a per-Actor PID
limit). This POC does not claim production conformance. Verify actual UID,
capabilities, isolation and empty egress on the chosen worker before any
shared deployment. Projected pod identity requires the corresponding
Kubernetes features and Substrate signers. Allow only the runner's ServiceAccount
identity on the lab router and limit access to the runner, adapter and ATE
Control API to their intended clients.

1. Prepare `docs/examples/substrate-remote/access-policy.yaml` and
   `actor-template.yaml` with `envsubst`. Install the policy in the dedicated
   Atespace and create the new template with `kubectl ate`. Do not replace
   an existing Atespace policy. Use the same stock `SANDBOX_IMAGE` digest
   for the template and runner. Check that the router Service exposes its
   TLS CONNECT listener (normally 8444); the ordinary HTTPS listener routes
   to Actor port 80. The adapter's Kubernetes ServiceAccount needs Control
   access; the runner's SPIFFE ID needs router ingress access.
2. In the example namespace, provision `substrate-remote-auth` with a
   strong random `token` and `substrate-remote-tls` with `tls.crt`,
   `tls.key` and `ca.crt`. Issue the adapter server certificate for
   `substrate-remote-adapter.<namespace>.svc`. Prepare the separate runner
   registration environment Secret with the API address, registration token,
   runner API key and TLS file variables documented in
   [Configuration](configuration.md#shared-runner-config). Those variables must
   point to files provided by `RUNNER_TLS_SECRET`, mounted at `/runner-tls`.
   The runner serving certificate must include
   `substrate-remote-runner-0.substrate-remote-runner.<namespace>.svc`.
3. With the required variables at the top of
   [the deploy script](../scripts/deploy-substrate-remote-kind.sh) exported,
   run `make substrate-remote-kind`. It builds the separate runner and
   adapter images, loads them into the named Kind cluster, and applies the
   single-runner overlay. Set `KIND_IMAGE_REGISTRY` to an already-configured
   Kind registry mirror (such as `localhost:5001`) to push images and deploy
   by digest instead of using `kind load`. Rollout status alone is not a
   functional check.

## Acceptance checks

1. Confirm this runner is registered. Create a workspace explicitly with
   `POST /sandboxes` and `{"egress":"none"}` in the
   [Sandbox Service API](API.md#post-sandboxes). Verify the Actor is running
   and the runner's probe reaches the stock daemon through the CONNECT
   listener. Create a file through the API, execute a command to read it,
   then read it back through the file API. Check the actor cannot reach the
   network; confirm a `public` request creates no Actor.
2. Trigger idle stop and access the workspace again. The same Actor should
   resume and return the file; process memory is not promised. A local
   ROOTFS checkpoint can be usable before the durable upload completes.
   The upstream runner still deletes its own Actors at startup and shutdown;
   stop/start does not preserve workspaces across a runner rollout.
3. Delete the sandbox and confirm its Actor is gone. Keep this explicit lab
   check separate from local tests, which use an in-memory ATE client and an
   mTLS CONNECT test server rather than a real Kubernetes worker.

## GitHub Actions

[Substrate remote on Kind](../.github/workflows/e2e-substrate-remote.yml) uses
an ephemeral GitHub-hosted runner and generates disposable credentials; it
does not use a developer's kubeconfig. The focused race tests gate a single
Kind smoke job. That job creates two offline workspaces, checks distinct file
markers at the same path and an exec stream, observes the first Actor enter
`SUSPENDED` via the Sandbox Service idle sweeper, wakes it through the API and
checks the same Actor UID and retained file. It touches the second workspace
while it waits and checks that its marker is unchanged. This tests local
ROOTFS continuation, not recovery after worker loss or snapshot upload.

The job uploads `substrate-kind-diagnostics-<attempt>` even on test failure.
It collects Kind node logs, pod logs, events, HTTP status, and exec events before
cleanup. It does not collect the kubeconfig, Secret manifests or TLS key files.
