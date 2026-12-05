# kube-gpu-gameday

**Break a GPU node on purpose, time the recovery, get a scorecard.**

GPU failures are the most common unplanned outage on GPU Kubernetes clusters, and most teams have never tested one. NVIDIA already ships good fault injectors ([Mokka / nvml-mock](https://nvidia.github.io/k8s-test-infra/), [DCGM error injection](https://docs.nvidia.com/datacenter/dcgm/latest/learn/dcgm-error-injection.html)) and good remediation ([NVSentinel](https://github.com/NVIDIA/nvsentinel), cloud node auto-repair). What's missing is the part in between: **did the platform actually recover, how fast, and against what target?**

`kube-gpu-gameday` does not fake GPUs or invent faults. It drives an existing injector, then times every recovery step with a stopwatch and asserts it against your targets:

| Check | Passes when |
|---|---|
| `detected` | a fault signal appears on the node: NVSentinel condition (e.g. `SysLogsXIDError=True`), EKS `AcceleratedHardwareReady=False`, a taint, a label, or fewer allocatable `nvidia.com/gpu` |
| `cordoned` | the node is unschedulable |
| `drained` | no workload pods are left on the node |
| `rescheduled` | enough Ready workload pods run on *other* nodes. **Fails at once** if a new pod lands back on the faulted node |
| `alert` | the named alert is active in Alertmanager (API v2) |
| `http` | your service answers N times in a row with the expected status and latency (records whether it ever degraded) |
| `command` / `log` | a script exits 0, or a pod logs a pattern (e.g. `resumed from checkpoint`) |
| `cleared` / `uncordoned` | after the fault is cleared: signals gone, node back in service |

Output is a scorecard (Markdown for the report, JSON for tooling): pass / late / timeout / violated, seconds against target, and a fix list.

## Quick look (no cluster needed)

```sh
go install github.com/saroan-labs/kube-gpu-gameday/cmd/kube-gpu-gameday@latest
kube-gpu-gameday validate -f examples/mokka-thermal-recovery.yaml
kube-gpu-gameday run -f examples/mokka-xid79-ecc.yaml --dry-run    # prints the exact kubectl/nvml-mock-ctl commands
```

## Run one on a laptop

Use NVIDIA's Mokka + NVSentinel demo as a zero-cost lab (kind, no GPUs): see **[docs/kind-lab.md](docs/kind-lab.md)**.

```sh
kube-gpu-gameday run -f examples/mokka-thermal-recovery.yaml --context kind-nvml-mock-nvsentinel
```

```
| Check | Phase | Result | Time | Target | Observed |
|---|---|---|---|---|---|
| detected | fault | ✅ pass | 14s | 60s | condition GpuThermalMarginWatch=True (GPU 0 thermal margin ...) |
| cordoned | fault | ✅ pass | 16s | 90s | cordoned by fault-quarantine |
| drained | fault | ✅ pass | 21s | 180s | no workload pods left on the node |
| rescheduled | fault | ✅ pass | 34s | 300s | 1 Ready pod(s) on healthy nodes |
| cleared | revert | ✅ pass | 9.8s | 120s | no fault signals left on the node |
| uncordoned | revert | 🟠 late | 220s | 180s | node schedulable again |
```
<sub>Illustrative layout only, not a recorded run.</sub>

## Injectors

| Backend | Where | Reversible | Safety rails |
|---|---|---|---|
| `mokka` | Mock GPUs (NVIDIA nvml-mock) on CPU nodes / kind | yes: `fail --mode healthy` or `reset`, run automatically, also on error and Ctrl-C | finds the nvml-mock pod on the target node only (`nvml-mock-ctl` is per node) |
| `dcgmi` | Real GPU nodes, staging only | **no**: the value stays in DCGM until the node is replaced | needs `--i-understand-this-is-irreversible` **and** a node label you add yourself (`allowLabel`), **and** the injection pod must run on that node |
| `manual` | Anything | operator's job | the stopwatch starts when the operator presses Enter |

## Safety

- Live runs need an explicit `--context`. The current kubeconfig context is never used implicitly.
- Before injecting, you must type the context name back (or pass `--yes`).
- A baseline runs first: if the node is already cordoned, signals are already present, the workload isn't on the node, the alert is already firing, or the service is already unhealthy, nothing is injected (exit 3). Optional checks with a failing baseline are skipped, not blocking.
- Read-only towards the cluster except the injection itself (`kubectl exec` into the injector pod). No telemetry.

## Scenario files

See [examples/](examples/) and [docs/scenarios.md](docs/scenarios.md). Short version:

```yaml
apiVersion: kube-gpu-gameday/v1
name: mokka-xid79-ecc
target: {node: worker-1, gpu: "0"}
workload: {namespace: default, selector: app=gpu-sample, minReady: 1}
inject:
  backend: mokka
  mokka: {command: fail, mode: ecc_uncorrectable, xid: 79}
checks:
  - {type: detected, target: 60s, timeout: 5m}
  - {type: cordoned, target: 2m}
  - {type: drained, target: 3m, after: cordoned}
  - {type: rescheduled, target: 5m}
  - {type: http, url: "http://localhost:8000/health", after: rescheduled, target: 6m, required: false}
```

Exit codes: `0` all required checks passed, `2` a required check failed, `3` aborted at baseline, `1` error.

## Limits (v0.1)

- Times are measured at poll resolution (default 2 s).
- "Not back onto the bad GPU" is checked per **node**, not per GPU device.
- It can see that an alert fired, not that a person acted on it; the scorecard lists that as an open question.
- Xid/ECC faults are latched in DCGM/NVSentinel: expect no automatic uncordon after those (the thermal scenario does recover).

## Status

v0.1. Unit-tested against simulated clusters; the injector commands follow NVIDIA's and AWS's published docs (see [docs/kind-lab.md](docs/kind-lab.md#what-is-verified)). Reports of how it behaves on your platform are very welcome.

Apache-2.0.
