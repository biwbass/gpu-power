# gpu-power

Powers the homelab's GPU worker on and off on demand. The worker is a Proxmox
VM (`gpu.k8s.internal`, VM 201) with a passed-through GPU. gpu-power starts it
when GPU work is waiting, and shuts it down cleanly once it has been idle.

The design is in
[bootstrap-device ADR 0001](https://github.com/biwbass/bootstrap-device/blob/main/docs/adr/0001-gpu-worker-sleep-wake.md).
This repo holds the code and builds the image. Where it runs is in
[homelab-infra `apps/gpu-power`](https://github.com/biwbass/homelab-infra/tree/main/apps/gpu-power).

## What it does

It is a single-replica controller that runs on the Pis, never on the GPU
node. It keeps its state in the Node label `power.homelab.internal/state`:

```
asleep ──(GPU pod Pending, hold, or maintenance)──▶ waking ──(ready)──▶ awake
   ▲                                                                       │
   └──(Proxmox reports stopped)── draining ◀──(idle for --idle-grace)──────┘
                                     │
                                     └──(work arrived / drain stuck / shutdown failed)──▶ awake
```

- **Wake.** Something needs the node when a pod is unschedulable and either
  tolerates the `dedicated` taint or requests `nvidia.com/gpu`. The same
  applies when the node has the annotation `power.homelab.internal/hold=awake`,
  or during the maintenance window. gpu-power then calls Proxmox
  `status/start`. It uncordons the node only once three things are true: the
  Node is Ready, the Cilium agent on it is Ready, and `nvidia.com/gpu` is
  allocatable.
- **Sleep.** The node sleeps after `--idle-grace` with no pods on it other
  than DaemonSet, static and finished pods. gpu-power cordons it, evicts what
  is left through the Eviction API, and checks again. It then calls
  `status/shutdown` with `--shutdown-timeout` and waits for `stopped`. The
  node stays cordoned while asleep.
- **Abort.** A sleep is abandoned if a GPU pod goes Pending during the drain,
  if pods are still there after `--drain-timeout`, or if the shutdown call
  fails. The node is uncordoned and goes back to `awake`. A guest that does
  not stop within the timeout is also left running.
- **Never** sends `stop`, `reset` or `forceStop`. The Proxmox client has no
  way to express them. A VM that is running while its Node is unreachable is
  reported (`gpu_power_node_unreachable_while_running`) and left alone.
- **Restarts resume.** Timestamps are Node annotations
  (`power.homelab.internal/idle-since`, `wake-started`, `drain-started` and
  `shutdown-started`), so a restarted controller picks up mid-wake or
  mid-sleep.

### Keeping it awake by hand

```bash
kubectl annotate node gpu.k8s.internal power.homelab.internal/hold=awake
```

```bash
kubectl annotate node gpu.k8s.internal power.homelab.internal/hold-
```

The first command blocks sleep and wakes the VM if it is asleep. The second
removes the hold.

### Observe-only

`--observe-only` (`OBSERVE_ONLY=true`) runs the state machine on an in-memory
copy of the Node and logs every step it would take. It makes no Proxmox power
calls, no cordons, no evictions, no Node patches and no Events. Use it for a
first deployment, then turn it off.

## Configuration

Every flag can also be set by its environment variable. A flag wins over the
variable.

| Flag | Env | Default | |
|---|---|---|---|
| `--node-name` | `NODE_NAME` | `gpu.k8s.internal` | The GPU worker's Node |
| `--taint-key` | `TAINT_KEY` | `dedicated` | A Pending pod that tolerates this taint key is a wake signal |
| `--pve-url` | `PVE_URL` | | `https://<proxmox-domain>:8006`. HTTPS only, verified against the system CA bundle |
| `--pve-node` | `PVE_NODE` | | Proxmox node hosting the VM |
| `--vmid` | `PVE_VMID` | `201` | |
| | `PVE_TOKEN_ID`, `PVE_TOKEN_SECRET` | | From the `proxmox-api-token` Secret |
| `--idle-grace` | `IDLE_GRACE` | `10m` | |
| `--shutdown-timeout` | `SHUTDOWN_TIMEOUT` | `180s` | Must exceed the kubelet's `shutdownGracePeriod` (60s) |
| `--drain-timeout` | `DRAIN_TIMEOUT` | `5m` | |
| `--wake-timeout` | `WAKE_TIMEOUT` | `10m` | Slower wakes are reported, not acted on |
| `--unreachable-after` | `UNREACHABLE_AFTER` | `10m` | |
| `--require-gpu` | `REQUIRE_GPU` | `true` | |
| `--maintenance-schedule` | `MAINTENANCE_SCHEDULE` | `0 3 1 * *` | Cron, in UTC. Empty disables it |
| `--maintenance-duration` | `MAINTENANCE_DURATION` | `2h` | |
| `--observe-only` | `OBSERVE_ONLY` | `false` | |
| `--leader-elect` | `LEADER_ELECT` | `true` | Lease in `POD_NAMESPACE` |

The maintenance wake exists because the kubelet rotates its client
certificate only while it runs. Unattended upgrades and DaemonSet rollouts
also only happen while the VM is up.

## Metrics

Served on `:8080/metrics`. Health and readiness probes are on `:8081`.

| Metric | |
|---|---|
| `gpu_power_state{state}` | 1 for the current state |
| `gpu_power_last_wake_duration_seconds` | From the start call to uncordon |
| `gpu_power_last_sleep_duration_seconds` | From the shutdown call to `stopped` |
| `gpu_power_sleeps_aborted_total` | |
| `gpu_power_sleep_failures_total` | The guest did not stop in time |
| `gpu_power_wake_timeouts_total` | |
| `gpu_power_proxmox_api_errors_total{op}` | `status`, `start`, `shutdown` |
| `gpu_power_node_unreachable_while_running` | |
| `gpu_power_observe_only` | |

## Permissions

The Kubernetes RBAC is in homelab-infra:
- nodes: get, list and watch, plus patch on `gpu.k8s.internal` only;
- pods: list and watch;
- `pods/eviction`: create;
- events: create;
- leases in its own namespace.

RBAC cannot limit eviction to one node, so the code only evicts pods whose
`spec.nodeName` is the GPU node.

The Proxmox token has `VM.Audit` and `VM.PowerMgmt` on `/vms/201` and nothing
else. See bootstrap-device's README, "Done by hand on Proxmox".

## Development

```bash
go test -race ./...
```

```bash
docker buildx build --platform linux/arm64,linux/amd64 -t gpu-power:dev .
```

The tests run the state machine against controller-runtime's fake client and
a fake Proxmox. The Proxmox client is tested against an `httptest` server.

CI (`.github/workflows/ci.yml`) runs on the `biwbass` org's ARC runners:
- **Every push:** gofmt, vet and tests (without `-race`: the runners have no
  C compiler, so run that locally).
- **Merges to `main`:** also builds the image for arm64 and amd64 and pushes
  it to `registry.jordanthomas.site/gpu-power:<short-sha>`.
- **After that:** opens a PR in homelab-infra that bumps the image line, once
  `BUMP_APP_CLIENT_ID` is set.

It needs the repo secrets `REGISTRY_USERNAME` and `REGISTRY_PASSWORD`.
