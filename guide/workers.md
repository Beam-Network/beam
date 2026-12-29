---
id: workers
title: Workers
sidebar_label: Workers
sidebar_position: 5
---

# Workers

Workers are the execution layer of Beam. They connect to an orchestrator over BeamLink/WCP, receive workload offers, move data between source and destination backends or Room transfer leases, and report results.

## Role

A worker is responsible for:

1. Connecting to its owning orchestrator over BeamLink/WCP.
2. Queuing every valid workload offer and starting execution as capacity becomes available.
3. Executing chunk transfers, Room transfer lanes and, when enabled, Room streams.
4. Advertising capabilities and reporting results through BeamLink/WCP.

Workers are identified by their BeamCore `worker_id` and Bittensor hotkey. A worker is assigned to one orchestrator endpoint at a time.

## Connection

Workers connect to `BEAM_WCP_ADDRESS` using `BEAM_WORKER_ID`, `BEAM_ORCHESTRATOR_ID`, a stable node key, orchestrator membership, `BEAM_WCP_CA`, and `BEAM_WCP_SERVER_NAME`.

```text
./bin/beam-worker serve --node-key data/worker/node.key \
  --capabilities transfer.multipart,room.transfer,room.transfer.direct.v1,room.transfer.e2ee.v2,room.transfer.lease_renewal.v1,room.transfer.stream_relay.v1 \
  --room-transfer-addr 0.0.0.0:9470 \
  --room-transfer-advertise-url http://worker.example.com:9470
```

```mermaid
sequenceDiagram
    participant Worker
    participant WCP as BeamLink/WCP
    participant Orchestrator
    participant BeamCore

    Worker->>WCP: Connect with worker_id, node identity, membership
    WCP-->>Worker: Session established
    Worker-->>WCP: capability manifest
    BeamCore->>Orchestrator: task_offer_batch / room_task_offer_batch
    Orchestrator->>WCP: workload.offer
    WCP->>Worker: workload.offer
    Worker-->>WCP: workload.result
    WCP-->>Orchestrator: workload.result
    Orchestrator->>BeamCore: task_offer_result / room_task_result
```

Workers keep their runtime session on WCP and use BeamCore HTTP separately for registration.

## WCP Events

| Event to worker | Description |
| --- | --- |
| `workload.offer` | Assigned work |
| `workload.commit` | Workload commit confirmation |
| `workload.cancel` | Workload cancellation |
| `evidence.receipt_ack` | Receipt acknowledgement |
| `worker.drain` | Drain request |

| Event from worker | Description |
| --- | --- |
| `heartbeat` | Worker status, resources, and capability manifest |
| `workload.decision` | Worker admission decision |
| `workload.progress` | Workload progress |
| `workload.checkpoint` | Durable checkpoint |
| `workload.result` | Workload result |
| `evidence.receipt` | Workload receipt |

Current public workers advertise `transfer.multipart` and `room.transfer` in canonical capability manifests. Room streams are opt-in; see [Room Streams](#room-streams). Keepalive uses WCP heartbeats.

## Task Execution

For normal transfers, the worker receives a `workload.offer`:

```json
{
	"kind": "transfer.multipart",
	"workload_id": "uuid",
	"attempt_id": "uuid",
	"payload": {
		"parts": [
			{
				"index": 0,
				"length": 41943040,
				"source": { "url": "https://presigned-source-url" },
				"destination": { "url": "https://presigned-dest-url", "method": "PUT" }
			}
		]
	}
}
```

The worker downloads the source range, uploads the destination chunk or multipart part, and sends a result. Room transfer workloads use `room.transfer` with room-scoped source and target leases. For direct multipart signed URL transfers, the worker returns the provider `ETag`.

Agent-only room transfers require `room.transfer`, `room.transfer.direct.v1`, `room.transfer.e2ee.v2` and `room.transfer.lease_renewal.v1` together. The advertised `http://` URL must reach the worker's room-transfer listener through its firewall/NAT; the listener starts on the first room task. A healthy WCP connection alone does not establish room-transfer reachability.

Storage-backed room publications require `room.transfer.storage.v2` and `room.transfer.lease_renewal.v1` with `room.transfer`, plus `--room-storage-addr` and a directly reachable `https://` `--room-storage-advertise-url`. See the participant [worker setup](https://github.com/Beam-Network/beam/blob/main/docs/worker.md) for transport requirements.

## Pool Membership

A worker appears in an orchestrator's assignable pool when:

1. It has registered with BeamCore and received a worker API key.
2. It has an active BeamLink/WCP session.
3. Its owning orchestrator selects it for work.
4. The owning orchestrator is connected to BeamCore over NATS and ready.

## Room Streams

Workers can serve Room stream channels directly. Streams are opt-in:

1. Add `room.stream,room.stream.direct.v1` to `--capabilities`. Enable both together: a worker with `room.stream` alone refuses to start.
2. Set the direct room listener: `--room-message-addr` (`BEAM_ROOM_MESSAGE_LISTEN_ADDR`) and `--room-message-advertise-url` (`BEAM_ROOM_MESSAGE_ADVERTISE_URL`), an `https://` URL that reaches this worker. Direct room messages use the same listener.
3. Open that TCP port inbound. Agents pin the worker's own TLS certificate, so traffic must reach the worker directly, with no TLS-terminating proxy or load balancer in front of it.

```text
./bin/beam-worker serve --node-key data/worker/node.key \
  --capabilities transfer.multipart,room.transfer,room.stream,room.stream.direct.v1 \
  --room-message-addr 0.0.0.0:9480 \
  --room-message-advertise-url https://worker.example.com:9480
```

The orchestrator places streams only on workers that advertise `room.stream.direct.v1`, so update the orchestrator and its workers together. Stream frames are end-to-end encrypted between agents: the worker holds each frame until every live target has acknowledged it and never sees plaintext.

## Media Roles

Workers with a public IP can also serve calls, stages and broadcasts: SFU,
relay, ingest, transcode, packager, shield and edge roles, enabled with
`--media-roles`. See [Media Roles](./media-roles).

## GPU Workers

Workers with an NVIDIA GPU can host run seats: Beamify trainings and the model servers behind Try it and deployments. The orchestrator places a seat on a worker whose free GPUs, VRAM, CPU, memory and scratch fit it, and the worker runs the program in a Docker sandbox.

| Host requirement | Notes |
| --- | --- |
| GPU | NVIDIA, with its driver and `nvidia-smi`. A seat takes whole GPUs, and Beamify's GPU classes start at 16 GB of VRAM. |
| Docker | Docker with the NVIDIA Container Toolkit, so that `docker run --rm --gpus all ubuntu nvidia-smi` lists the GPU. |
| Linux | cgroup v2 with PSI (`/sys/fs/cgroup/cpu.pressure`): the worker then detects its CPUs, memory and scratch. Elsewhere, set `--cpu-millis` and `--memory-bytes`, or the worker declares one CPU and 512 MiB and no seat fits. |
| Disk | Room for the program images (a trainer image is about 6 GB) and the models of its seats under `--action-scratch`; 100 GB or more. |
| Network | An inbound TCP port for the compute listener (`--run-addr`, `--run-advertise-url`). Without one, serve seats answer through a relay on another worker of the orchestrator. |

The program images are public. The worker pulls each one by digest the first time a seat needs it, with no registry login.

```text
./bin/beam-worker serve --node-key data/worker/node.key \
  --capabilities run.seat,run.workspace,run.serve \
  --gpu-count auto \
  --action-oci-runtime docker \
  --action-max-timeout 6h \
  --action-registry-hosts 'api.b1m.ai,beamify.io,*.r2.cloudflarestorage.com' \
  --action-cache data/worker/action-cache \
  --action-scratch data/worker/action-scratch \
  --run-addr 0.0.0.0:9490 \
  --run-advertise-url https://worker.example.com:9490
```

- `--action-max-timeout` bounds one seat task. Without it a task stops after 5 minutes, and trainings fail.
- `--action-registry-hosts` lists the hosts seats download from: the Registry and run coordinator, Beamify's models and datasets, and object storage.
- `--gpu-count auto` declares the GPUs `nvidia-smi` lists. `--gpu-model` and `--gpu-vram-bytes` fill in from it.
- Open the `--run-addr` port inbound. Clients pin the worker's own certificate, so nothing may terminate TLS in front of it.

The orchestrator offers GPU workers to BeamCore once its action runtime and serve seats are on:

| Flag (environment) | Value |
| --- | --- |
| `--action-runtime` (`BEAM_ACTION_RUNTIME`) | `true` |
| `--run-serve` (`BEAM_RUN_SERVE`) | `true` (run seats are on by default) |
| `--action-trust-levels` (`BEAM_ACTION_TRUST_LEVELS`) | `builtin,verified,external`: Beamify's programs are published as `external` |
| `--serve-hub-origins` (`BEAM_SERVE_HUB_ORIGINS`) | `https://beamify.io`, whose models serve seats and trainings load |

Update the orchestrator and its workers together.

## Human Verification

A worker can prove that a live person operates it with the YanezYID app. One YanezYID identity verifies one worker at a time: verifying the same person on another worker moves the verification to that worker. A verification lasts 90 days, and verifying again renews it.

```text
BEAM_PUBLIC_API_URL=https://beamcore.b1m.ai BEAM_WORKER_API_KEY=<worker API key from /workers/register> ./bin/beam-worker human-verify
```

Run the command on the worker's host while the worker runs. It prints a link that stays valid for 10 minutes and a one-time code. Send both to the person who operates the worker: they open the link from the worker's network, enter the code on the verify page, scan the QR code with the YanezYID app ([iOS](https://apps.apple.com/us/app/yanezyid/id6784028862), [Android](https://play.google.com/store/apps/details?id=ai.yanez.yid)) and complete the face scan. When the worker already has a verified person, that person also receives a notification on their phone. `--new-person` verifies a different person.

The person counts toward the orchestrator's [worker diversity](./weights#worker-diversity) while the worker's presence is current: run `human-verify` again and approve from the worker's network before `presence.reapprove_due_at`. For a worker on a server, open the link through an SSH tunnel to the worker's host and set the browser's SOCKS5 proxy to `127.0.0.1:1080` while the verify page is open:

```text
ssh -D 1080 -N <user>@<worker host>
```

`GET /workers/{worker_id}` with the worker's API key reports `human_verification`: `status` (`verified`, `expired` or `unverified`), `tier`, `verified_at`, `eligible_until` and `presence` (`approved_at` and `reapprove_due_at`, or `null`).

## Requirements

| Requirement          | Notes                                                                      |
| -------------------- | -------------------------------------------------------------------------- |
| Network connectivity | Stable outbound internet to storage backends and the orchestrator endpoint |
| Bittensor hotkey     | Used for worker identity and authentication                                |
| Capability            | Default public worker advertises `transfer.multipart` and `room.transfer`  |
| Room streams (optional) | `room.stream` + `room.stream.direct.v1` and a directly reachable TLS port; see [Room Streams](#room-streams) |
| GPU seats (optional) | An NVIDIA GPU, Docker with the NVIDIA Container Toolkit and `run.seat,run.workspace,run.serve`; see [GPU Workers](#gpu-workers) |

## Session Displacement

If a worker connects from a new endpoint while an existing session for the same worker identity is active, the older session is displaced. In-progress work from the displaced session is reassigned through the normal orchestrator assignment flow.
