# Agent protocol

`agent/1`, `agent/2`, and opt-in `agent/3` are the outbound-only JSON contracts between
DurpDeploy and a remote agent. Version 2 adds explicit interpreter
capabilities. This document freezes the wire vocabulary only; it adds no
listener, database state, runner authorization, or fallback path.

## Endpoints and payloads

Poll requests advertise a complete validated resource snapshot through `X-DurpDeploy-Resource-Policy`.
Use the versioned digest format in [configuration](configuration.md#policy-compatibility-go-interface).
Successful 200 and 204 poll responses can acknowledge the configured policy through the same header.
Policy-aware servers must check compatibility before dispatch and return their validated configured advertisement.
Do not echo an unchecked request header.

The client checks acknowledgements before decoding or returning a claim.
Custom policies require exactly one matching acknowledgement.
Default policies also accept an absent acknowledgement from a legacy server.
Repeated, explicitly empty, unknown, malformed, and mismatched acknowledgements fail with a typed incompatibility error.
The client closes rejected responses. Existing retry and error status handling stays unchanged.

The header does not replace mutual TLS authentication or certificate pinning.
Request JSON and encrypted payload schemas remain unchanged.
The executable accepts validated custom policies and requires matching acknowledgements before execution.
Server dispatch enforcement remains pending in the coordinated rollout.
Some legacy servers echo a well-formed digest while enforcing their own local
limits. A matching reply alone cannot prove the server checked compatibility.
Confirm server support before relying on custom limits for dispatch.

Package support uses the optional `X-DurpDeploy-Artifact: artifact/1` poll capability.
Package jobs also require `X-DurpDeploy-Staging: staging/1`.
The encrypted release object includes `artifact: {"sha256":"...","size":123}`.
These jobs contain one step and set `staging: true`.

Download the package from `POST /agent/v1/deployments/{id}/artifact`.
Send JSON `{"claim_token":"..."}` without a `protocol` field.
The response includes `X-Artifact-SHA256`, `X-Artifact-Size`, and `Content-Length`.
The agent checks these headers and the received bytes against the authenticated payload pin.
The server keeps upstream URLs and credentials private.
Changed pins or invalid packages return `422`.

Package downloads permit 300 MiB.
Extraction permits 512 MiB, 10,000 ZIP entries, and 19,999 filesystem nodes.
The shared parser limits ZIP metadata reads to 16 MiB.
It rejects unsafe paths, links, special files, and duplicate entries.
Transfers keep heartbeats active and stop after five minutes without progress.
Authenticated package HTTP transfers pause the server's remote step timeout.

Package jobs receive `ARTIFACT_PATH`, including jobs with variable selections.
Host jobs use a private package directory with read-only file permissions.
Container jobs mount the package read-only at `/artifacts` with noexec enabled.
The runtime imports each package into its own bounded tmpfs volume. A read-only
keeper retains the contents before the writable importer is removed and its
absence confirmed. Artifact volumes cannot be used as writable staging.
The same verified package is reused across a claimed step's retries. A later
claimed step downloads and verifies its own copy, potentially on another agent.
`noexec` blocks direct execution from the mount; interpreters may still read
scripts there, and a step can execute copies on another filesystem that allows it.
Copy package files into `DURPDEPLOY_STAGE_DIR` to publish changed outputs.
The original package directory stays outside writable staging.

The agent purges managed package files and volumes before reporting completion.
Unconfirmed cleanup blocks polling through the existing recovery contract.
Startup reconciliation removes orphaned importers, keepers, and volumes before
polling. Host package permissions remain part of the trusted operator boundary;
they are not read-only/noexec mounts and the file owner can change them.

Deployment staging uses the optional `X-DurpDeploy-Staging: staging/1` poll capability.
The encrypted release object contains `staging: true` when the job requires staging transfer.
These jobs contain exactly one step.
Download the input TAR from `POST /agent/v1/deployments/{id}/staging/download`.
Upload the final TAR to `POST /agent/v1/deployments/{id}/staging/upload` before reporting success.
Include the live claim token in `X-DurpDeploy-Claim` on both requests.

Downloads include `Content-Length` and `X-Artifact-SHA256`.
Uploads return `204` and accept identical retries.
Changed retries and expired claims return `409`.
Invalid archives return `422`, and oversized bodies return `413`.
Each snapshot permits 512 MiB of regular file content, 20,000 filesystem entries, and a 544 MiB TAR body.
The entry limit includes parent directories omitted from TAR headers.
The agent rejects an oversized download length before it reads the body.
The agent keeps heartbeats active during transfers and removes staging before reporting an outcome.

Active transfers have no fixed total timeout.
Requests stop after five minutes without transfer progress.
Local archive write failures end the job without another download attempt.

Host workspaces use private claim directories.
The agent rejects a renamed or replaced workspace before publication.
The agent clears its serialized staging root, including workspaces moved outside their claim directories.
If host cleanup fails, the agent saves a failed result and stops polling.
The agent removes retained staging before it delivers the saved result.

Staged host steps receive a private `DURPDEPLOY_STAGE_DIR` directory.
The agent keeps private host scripts under its managed staging root, outside the transfer workspace.
Every host attempt runs under a dedicated Linux child subreaper.
The supervisor stops and reaps every remaining descendant before publication, retry, or purge.
This includes processes that change sessions or double-fork.
Cancellation uses the same confirmed process cleanup.
If confirmation fails, the agent retains staging and exits for service-wide cleanup.
The restarted service purges recorded staging before it delivers the saved failed result.
Before a host step runs, recovery records the path, device, and inode of the staging root, private script directory and any transfer workspace.
Mixed claims retain the container recovery report until runtime cleanup succeeds.
After execution, the agent updates these records before purge.
Startup validates these records before it clears staging.
Recovery saves progress after each directory purge.
Recovery rejects replacement directories and symbolic links before purge.
The agent retains both the workspace handle and staging root handle until cleanup.
The supplied systemd unit uses `KillMode=control-group` for this restart boundary.

The server owner is responsible for deployment scripts and their effects.
Cleanup covers managed staging and normal job descendants.
Deliberate supervisor sabotage and script-created copies outside staging are outside this cleanup guarantee.
If a recorded directory is missing or replaced, recovery stays blocked.
Stop the agent service before restoring the original directory to its recorded path.
Restart the agent to retry cleanup.
Do not delete the claim marker to skip cleanup.
Staging transfer adds no per-job cgroup or delegation requirement.

Embedded executors must call `EnableHostSupervisor` and dispatch `HostSupervisorMain` before application startup.
Container steps receive `DURPDEPLOY_STAGE_DIR=/stage` through a private tmpfs volume.
Variable selections cannot remove this variable.
The server combines independent parallel changes and deletions, but conflicting changes fail the deployment.
The server purges encrypted transfer snapshots when the deployment ends.

All JSON lifecycle requests are exactly one object and require a present, non-null
protocol. They reject unknown fields, trailing JSON values, malformed JSON,
and unsupported protocol values. Pairing remains `agent/1`. Paired lifecycle
requests may use `agent/1`, `agent/2`, or `agent/3` during rollout.

| Endpoint | Request contract | Notes |
| --- | --- | --- |
| `POST /agent/v1/pairings/server-init` | `PairRequest` | Server-side pairing completion over mTLS. The first call uses `completion_ack: false`; after durable confirmation the same request is retried with `completion_ack: true` to perform listener cleanup.
| `POST /agent/v1/poll` | `PollRequest` | Protocol and agent version. Version 2 also requires `supported_interpreters`. A no-work response has no deployment payload. |
| `POST /agent/v1/deployments/{id}/start` | `StartRequest` | Acknowledges that the claimed work started. |
| `POST /agent/v1/deployments/{id}/heartbeat` | `HeartbeatRequest` | Response carries cancellation state and staged server fingerprints. |
| `POST /agent/v1/deployments/{id}/logs` | `LogBatchRequest` | Ordered line events. |
| `POST /agent/v1/deployments/{id}/result` | `ResultRequest` | Result state is only `succeeded` or `failed`. |
| `POST /agent/v1/deployments/{id}/cancelled` | `CancelledRequest` | Cancellation acknowledgement is distinct from a normal result. |

`ResultRequest.error` remains a string in every protocol version; no structured
fields or protocol negotiation are added. New ordinary failed results use
`<reason_code>: <safe message>`, with a maximum of 256 UTF-8 bytes:

- `execution_failed`: execution or deployment preparation/publication failed.
- `step_timeout`: a step exceeded its time limit, including container image preparation.
- `log_delivery_failed`: streaming logs or the final log flush could not be delivered.
- `execution_interrupted`: host staging recovery retained an interrupted deployment.

Messages come from a fixed catalogue. They never interpolate downstream error
strings, variable names or values, credentials, claim tokens, step names, or raw
script output. Successful results send `error: ""`. An execution failure retains
its diagnostic if the subsequent final log flush also fails. Log delivery errors
from inside execution take precedence over step timeout classification.

The agent seals the complete terminal result before delivery. An unavailable
result endpoint or restart replays that saved state and diagnostic without
executing the deployment again. Cancellation still uses `CancelledRequest`.
Existing cleanup and claim-state persistence failures retain their fixed operator
messages. Older saved reports and other clients may use empty or free-form error
strings; servers must continue accepting the existing string contract.

The endpoint route, active mTLS identity, and later persistence checks bind a
claim to one agent. This contract deliberately does not document credential
material, certificate bodies, or secret values.

## Bootstrap and pairing flow

The pairing flow is two-channel:

1. The unpaired local listener prints a short-lived pairing code.
2. The operator copies that code and the displayed agent fingerprint into the
   authenticated pairing form.
3. On confirmation, the server submits an mTLS request to
   `POST /agent/v1/pairings/server-init` with that code and fingerprint and
   `completion_ack: false`.
4. The listener verifies the request is over mTLS, validates the operator-
   confirmed identity values, and only then persists the server pin and pull
   endpoint.
5. The operator confirmation path uses the exact same identity, pin, and endpoint
   values for a second request with `completion_ack: true` when needed to recover a
   lost `204 No Content` response.
6. A listener may treat the second `completion_ack: true` request as idempotent and
   use it as the durable completion boundary for shutting down the temporary
   pairing callback.

Pairing code disclosure happens only on the local listener output; the code and
fingerprint are never surfaced through API responses.

## Bounds and timing

| Contract | Fixed value |
| --- | --- |
| Any request body | 1 MiB |
| Log batch | 100 events and 256 KiB |
| Log line | 16 KiB UTF-8 bytes |
| Poll interval / maximum long poll | 25 seconds |
| Heartbeat interval | 10 seconds |
| Pre-start claim expiry | 60 seconds |
| Started-work lost threshold | 45 seconds without heartbeat |
| Cancellation acknowledgement deadline | 30 seconds |

These are protocol constants, not configuration knobs. Oversize requests and
batches fail before later agent or persistence work consumes them.

## Direct assignment

An administrator explicitly assigns each remote environment to one paired
agent. Environments without an assignment execute locally. An assigned
environment creates work only for its paired agent; agents do not select work
or authorize themselves through labels.

## Dispatch state machine

| From | Allowed next state | Meaning |
| --- | --- | --- |
| `waiting` | `claimed` | A matching agent owns the pre-start claim. |
| `claimed` | `waiting` | Only the 60-second pre-start expiry can reclaim it. |
| `claimed` | `started`, `cancel_requested` | The agent starts, or cancellation overlays the claim. |
| `started` | `succeeded`, `failed`, `cancelled`, `lost`, `cancel_requested` | Started work reaches a terminal state, becomes lost after missed heartbeats, or receives cancellation. |
| `cancel_requested` | `cancelled`, `cancel_unconfirmed`, `lost` | The agent acknowledges cancellation, misses the 30-second acknowledgement deadline, or is lost. |

All other edges, including `started` to `waiting`, are invalid. A pre-start
claim may be reclaimed, but started work is never automatically replayed or
requeued and does not fall back to local execution; recovery is an explicit new
deployment.

## Transport trust

Agents initiate the connection. Both sides use self-signed X.509 identities
and pin the peer's SHA-256 certificate fingerprint directly. This has no
central CA, no trust-on-first-use mode, and no certificate-verification bypass.
Fingerprint rotation is staged over an already authenticated connection.

## Interpreter capabilities and payloads

The only interpreter values are `bash`, `pwsh`, and `python3`. An `agent/2`
poll reports a duplicate-free `supported_interpreters` array. The agent builds
that array with `exec.LookPath` inside its service or container boundary and
does not accept executable paths, command strings, or interpreter arguments.
An `agent/1` poll has no capability field and means Bash only.

Each immutable step may contain an `interpreter` field. A missing field means
Bash. Bash steps serialize without the field so strict v0.1.0 agents can decode
them during rollout. Non-Bash work is eligible only for an `agent/2` agent that
reported the selected value. The agent also checks the complete payload against
its discovered capabilities before acknowledging that a deployment started.

Each attempt writes `script.sh`, `script.ps1`, or `script.py` in private scratch
storage and invokes the resolved fixed executable directly with only the script
path as its argument. A missing executable fails the step without falling back
to Bash. The same environment filtering, process group, timeout, retry,
cancellation, log redaction, service identity, filesystem boundary, and cgroup
limits apply to every interpreter.

## Version 2 rollout

Upgrade every DurpDeploy server to a version that accepts both `agent/1` and
`agent/2` before starting v0.2.0 agents, because older servers reject the new
protocol and poll field. Keep accepting `agent/1` until all v0.1.0 agents are
retired. During the mixed-version window, omit the interpreter field for Bash
payloads and never dispatch non-Bash work to a v1 agent.

The agent's pairing state and `/agent/v1/...` endpoint paths do not change.
Protocol versions describe request contracts; they are independent of the
stable endpoint path namespace.

## Version 3 execution capabilities and rollout

Container execution is disabled by default. Enabling it selects `agent/3` for
polling and lifecycle requests. Pairing remains `agent/1`, and pairing state is
unchanged. An old server rejects v3 polling before issuing a claim; the agent
does not silently downgrade to an incompatible protocol.

A v3 poll contains all four non-null capability arrays:

```json
{
  "protocol": "agent/3",
  "agent_version": "v0.3.0",
  "supported_interpreters": ["bash"],
  "execution_modes": ["host", "container"],
  "container_runtimes": ["podman"],
  "container_interpreters": ["bash", "pwsh", "python3"]
}
```

`supported_interpreters` describes executables installed in the host/service
boundary. `container_interpreters` describes fixed entrypoints supported by the
runner; the selected image must supply that executable. These lists are separate
so a Bash-only agent image does not advertise host PowerShell or Python support.
Modes are only `host` and `container`; runtimes are only `docker` and `podman`.
Unknown values, duplicates, omitted/null arrays, and contradictory combinations
are rejected. A host mode requires host interpreters; container mode requires
both a ready runtime and container interpreters. A container-only agent reports
an empty host interpreter array and omits `host` from its modes.

Runtime preflight requires an accessible Unix socket and a responding runtime
client, without checking operating-system, seccomp, or CPU/memory/PID capability
metadata. Unsupported workload options fail at container launch.
PID-controller support is checked before each container attempt, including retries,
because some runtimes silently ignore process limits without a usable controller.
Container steps request no per-step RAM ceiling
or CPU quota, including retries; applicable external limits still govern them.
They retain the 128-process limit, read-only root, bounded 64 MiB tmpfs, non-root
user, network isolation, dropped capabilities, and seccomp policy. Operators must
provide external resource policy because a step can consume more host RAM and CPU.
Agent service and host-mode limits are unchanged.
The agent checks runtime access and inventories its namespace before each poll attempt, including transport retries.
Startup and PID checks read full runtime information through the configured socket when the native Podman API is available.
The agent reconciles any resources it finds in its namespace.
Interrupted runtime commands trigger full reconciliation checks.
The agent pauses polling while runtime access or cleanup is uncertain.
The agent validates the complete claimed payload and rechecks readiness before start.
Before each poll and claim start, the agent verifies the validated Podman socket's API version and inventories its containers and staging volumes.
The agent uses the full readiness check if the socket changes or an inventory check fails.
Podman returns the workload container ID to the supervisor in a private file.
The agent checks the removal receipt for that ID before it confirms cleanup.
The agent can upload verified staging output while it removes the workspace.
Completion requires successful upload and cleanup.

On Podman, the agent can import and export a claim archive through one attached helper session.
The helper confirms the archive import before execution and confirms export before completion.
After Podman confirms the successful workload exited its private PID namespace, export can begin during workload removal.
The agent validates and uploads the archive after it confirms workload removal.
The agent fails a claim if the staging helper is unavailable.
The agent removes both the workload and the staging helper before completion.

V3 immutable steps add `execution_mode`, `container_image`, and `variable_names`.
Missing mode means host. Host steps reject images; container steps require an
image. Empty variable selection passes all compatible resolved variables; a
non-empty selection passes only named variables. Missing selected variables,
duplicate names, or reserved container selections fail before running the step.

Host and container steps validate selected environment entries before execution.
Names permit 1–255 ASCII letters, digits, or underscores, starting with a letter or underscore.
Values cannot contain NUL. Empty and multiline values remain valid.
Explicit selections exclude unselected entries from this check.

Container defaults exclude runtime-client configuration variables. Secret values
are passed through environment entries, never command arguments, and all payload
secrets remain in the log scrubber even when a step does not select them.
Output lines are limited to 1 MiB. Exceeding this limit stops execution without
retry and confirms container removal before reporting failure.
The agent frames already-redacted output within the existing per-event and
encoded-batch byte limits, preserving UTF-8 boundaries.

Servers must use `executor.Step.MarshalForProtocol` (or an equivalent validated
payload boundary) after capability-aware selection. It omits every v3-only field
for compatible v1/v2 host work and refuses container or restricted-variable work
for legacy protocols. V1 also refuses non-Bash work. Do not remove fields from
incompatible work and dispatch it as a host step.

The v3-only result state `cleanup_unconfirmed` is terminal and cannot be replayed.
It takes precedence over success, failure, and cancellation acknowledgement when
container removal cannot be confirmed. The agent retains its non-secret claim
marker and stops polling until runtime reconciliation succeeds. The result's
`error` contains a fixed operator action, without workload output or secrets.
Coordinated server support must persist this state, block overlapping work, and
use subsequent authenticated ready polling to confirm reconciliation.

Upgrade all servers with the shared v3 contract, dispatch filtering, encrypted
payload generation, and cleanup-state handling before releasing or enabling v3
agents. Server implementation is tracked in DurpDeploy #99. Keep v1/v2 host
support during mixed-fleet rollout. Disable container mode and remove socket
access only after in-flight attempts and cleanup uncertainty are resolved;
container work remains ineligible for downgraded agents.
