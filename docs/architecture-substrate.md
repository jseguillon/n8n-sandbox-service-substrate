# Architecture: Substrate runner

With `runner.isolation=substrate`, stock n8n uses the same [sandbox-service REST API](API.md) as it does with the Docker runner. Substrate changes where the daemon runs: each sandbox is an **Actor** scheduled on a worker, outside the runner Pod. See the [service architecture](architecture.md) for the common API, store, runner registration and idle sweeper.

## System Overview

```text
Stock n8n ── REST + API key ──▶ Sandbox Service API ──▶ sandbox metadata store
                                      ▲       │
                       registration   │       │ lifecycle (gRPC) / exec and files (HTTPS)
                       and heartbeat  │       ▼
                                  Substrate runner
                                    │          │
                         lifecycle  │          │ daemon requests + Actor target
                                    ▼          ▼
                              ATE Control    ATE router
                                API            │
                                 │             ▼
                                 └──────▶ Actor on a WorkerPool worker
                                            ├─ sandbox daemon → files and processes
                                            └─ outbound web → ATE egress gateway
```

There are two placement decisions. Sandbox-service chooses **which runner owns the sandbox**. ATE chooses **which worker runs the Actor**, using the ActorTemplate's worker selector. The runner Pod does not host the user process or its workspace files.

## Components

| Component | Responsibility |
| --- | --- |
| **Sandbox Service API** | Authenticates clients; records sandbox UUID, tenant, runner assignment, status and last activity. Enforces quotas and decides when to stop or delete idle sandboxes. |
| **[Substrate runner](../internal/runner/runtime/substrate/runtime.go)** | Implements the shared runtime interface. Maps sandbox UUIDs to Actor names in its configured Atespace and calls ATE for lifecycle operations. Uses a stable runner-specific name prefix so it can find its Actors after restart. |
| **ATE Control API, WorkerPool and ActorTemplate** | The Atespace scopes resources and permissions. The template supplies the workspace image, worker selector, resources and snapshot fidelity. The runner becomes ready after it observes a ROOTFS template with a golden snapshot. |
| **ATE router and sandbox daemon** | The router delivers requests to the selected Actor. The daemon executes commands, streams events, and reads or writes files. The [runner image](../Dockerfile.runner-substrate) contains the runner binary; the [Actor image](../Dockerfile.actor) contains the daemon and workspace tools. |

## Communication Patterns

| Link | Authentication and purpose |
| --- | --- |
| n8n → sandbox-service API | `X-Api-Key` for sandbox operations. A tenant key limits n8n to its own sandboxes; an admin key has service-wide access. n8n does not need ATE credentials. |
| Runner ↔ sandbox-service API | The unchanged registration stream uses mTLS and a registration token. Control RPCs and proxied requests from the API to the runner use mTLS and the runner API key. |
| Runner → ATE Control API | gRPC over TLS using the projected ServiceAccount token. The runner reads the token for each RPC. An Atespace access policy grants lifecycle access. |
| Runner → ATE router | HTTPS with the runner's projected client certificate. The [router transport](../internal/runner/runtime/substrate/connection.go) selects the Actor with `ate-target-actor: <atespace>/<actor>`. It builds fresh headers so caller credentials and target overrides are not forwarded. The router must authorize the runner's SPIFFE identity separately. |

### Which identity does the router authorize?

The runner's projected certificate carries `spiffe://<trust-domain>/ns/<runner-namespace>/sa/<runner-service-account>`. All replicas using that ServiceAccount share the ID. Authorize it once in the `atenet-router` argument `--ingress-allowed-spiffe-ids`; certificate rotation does not change the entry. No per-Actor ID or manually minted certificate is needed for this link.

The Control API's JWT and Atespace `editor` binding do not grant router access. A runner can register and create an Actor yet still be unable to execute a command or read a file. Conversely, an [allowlisted router client can reach any Actor](https://github.com/agent-substrate/substrate/blob/v1.0.0/docs/guides/operator-install.md#ingress-to-actors), so authorize only trusted runner identities.

For an existing installation, append the ID to the router's existing comma-separated list and preserve the other callers. The [manual `kubectl edit` example](../inst-guide.md#edit-a-manually-managed-router-with-kubectl) shows the exact Deployment argument and rollout check. For GitOps or `ate-setup`, update the installation's source configuration so the change persists.

## Key Data Flows

### Creating a sandbox

1. n8n sends `POST /sandboxes`. The API authenticates the request and selects an eligible runner for a new allocation.
2. The runner checks capacity and creates an Actor from the configured template. It refuses to adopt an existing Actor during a new allocation: a matching name alone does not establish tenant ownership.
3. Before resume, the runner creates the Actor's `default` egress policy. Offline Actors have no rules. Public Actors use the operator's configured hostnames. A sole `*` allows HTTP on port 80 and TLS passthrough on all ports. Public and offline Actor names are distinct. A wildcard is not an IP filter; private and metadata destinations require controls on the egress path.
4. The runner resumes the Actor and returns the sandbox ID. The API records the allocation. If policy setup or resume fails after creation, the runner attempts to delete the Actor it just created.

### Executing commands and accessing files

The API looks up the sandbox's assigned runner. For a request that needs a running daemon, the runner resolves or wakes the Actor, then sends the request through the router. The same transport serves file operations, execution requests and reconnects. If a command's response stream breaks after execution starts, the [exec proxy](../internal/runner/exec_proxy.go) can follow the **same execution ID** from the last sequence number it received. It does not submit the command a second time.

### Stopping, waking and deleting

For a non-ephemeral sandbox, the API's idle sweeper calls `StopSandbox`. The runner requests **asynchronous ROOTFS suspension**: ATE captures a checkpoint on the node and uploads it to durable storage in the background. `stopped` does not mean the upload is complete. A later wake cold-boots the Actor with its writable root filesystem and durable volumes restored; running processes and their memory do not survive.

A stopped sandbox still counts toward the tenant quota and this runner's capacity. The API deletes it after its idle-delete window; an ephemeral sandbox is deleted rather than retained at idle stop. For a delete, the runner checks the Actor's template and sends the observed Actor UID as a precondition. Uninstalling the runner is not an Actor cleanup operation.

## Scope and operations

This runtime serves **general workspaces**. It does not implement Code-node task sandboxes or sandbox-service shared-volume attachments. A crashed Actor requires operator recovery; the runner does not silently revert workspace writes to an older snapshot.

For installation and verification, see the [Substrate runner walkthrough](quickstart-k8s-agent-substrate.md). For the underlying scheduling, networking and snapshot components, see the [upstream ATE architecture](https://github.com/agent-substrate/substrate/blob/v1.0.0/docs/concepts/architecture.md).
