# Lab: a GPU game day on a laptop (kind + Mokka + NVSentinel)

No GPUs, no cloud bill. NVIDIA's Mokka project ships a demo that builds a kind cluster with mock GPUs, the GPU Operator (DCGM, device plugin) and NVSentinel wired for detect → cordon → drain → uncordon. We run `kube-gpu-gameday` on top of it.

> **Status:** written from NVIDIA's published docs (links below). The end-to-end run of `kube-gpu-gameday` against this lab has **not been recorded yet**. Treat the first run as a rehearsal and report anything that differs.

## 1. Build the lab (≈30 min, more on a cold image cache)

Needs Docker, kind, Helm ≥ 3.8, kubectl. Works on arm64 (Apple Silicon) and amd64.

```sh
git clone https://github.com/NVIDIA/k8s-test-infra
cd k8s-test-infra/docs/guides/nv-sentinel
./run.sh
```

What it creates (per NVIDIA's guide):

- kind cluster `nvml-mock-nvsentinel` (context `kind-nvml-mock-nvsentinel`): one control plane + two workers labelled `nvml-mock-gpu=true`;
- nvml-mock DaemonSet in namespace `mokka` (pods labelled `app.kubernetes.io/name=nvml-mock`), 8 mock H100s per worker by default;
- GPU Operator with standalone DCGM; NVSentinel with the thermal-margin watch active, the circuit breaker **off** and the drainer in `Immediate` mode (demo settings; keep the defaults on real clusters).

`run.sh` runs NVIDIA's own heat-then-cool check and leaves the cluster up. It creates its own cluster and does not touch your current context.

## 2. Put a workload on the worker you will break

```sh
CTX=kind-nvml-mock-nvsentinel
kubectl --context $CTX get nodes
kubectl --context $CTX apply -f examples/kind-lab/gpu-workload.yaml
kubectl --context $CTX get pod -l app=gpu-sample -o wide     # note the NODE
```

Set `target.node` in the scenario to that node. The workload is a Deployment, so an evicted replica is recreated elsewhere; a bare Pod would not come back.

## 3. Rehearse with a dry run

```sh
kube-gpu-gameday run -f examples/mokka-thermal-recovery.yaml --dry-run --context $CTX
```

## 4. Run it

```sh
kube-gpu-gameday run -f examples/mokka-thermal-recovery.yaml --context $CTX
```

What happens:

1. Baseline: node schedulable, no `GpuThermalMarginWatch=True`, workload Ready on the node.
2. Inject: `kubectl exec` into the nvml-mock pod on that node: `nvml-mock-ctl temp --gpu 0 142` (above the H100 profile's 87 °C slowdown limit).
3. Timed: detected → cordoned → drained → rescheduled.
4. Revert: `nvml-mock-ctl reset --gpu 0`; timed: cleared → uncordoned (the thermal watch is a live gauge, so NVSentinel uncordons without a DCGM restart).
5. Scorecard in `out/<scenario>-<time>/scorecard.{md,json}`.

## 5. The Xid / ECC scenario

`examples/mokka-xid79-ecc.yaml` runs `nvml-mock-ctl fail --gpu 0 --mode ecc_uncorrectable --xid 79`.

- The Xid reaches the kernel log only when Mokka runs with `nodeAgent.kernelLog.enabled=true` (privileged node agent). Mokka's docs say the nv-sentinel demo enables it.
- On kind, the kernel ring buffer is shared by every node container on the host. NVIDIA's demo ingests it on one worker only; otherwise every node "sees" the Xid.
- Xid/ECC faults are **latched**: NVSentinel will not uncordon on its own. Expect to recreate the lab (`kind delete cluster --name nvml-mock-nvsentinel`) or restart DCGM afterwards. That's why this scenario has no `afterRevert` checks.
- The lab has no Alertmanager, so the optional `alert` check is skipped at baseline unless you add one and port-forward it.

## 6. Clean up

```sh
kind delete cluster --name nvml-mock-nvsentinel
```

## What is verified

| Item | Source | Status |
|---|---|---|
| `nvml-mock-ctl fail --gpu <t> --mode <healthy\|lost\|fallen_off_bus\|ecc_uncorrectable> [--after-calls N] [--xid CODE]`, `temp --gpu <t> <celsius>`, `reset [--gpu <t>]` | [Mokka runtime control](https://nvidia.github.io/k8s-test-infra/nvml-mock-ctl/) | verified (docs) |
| nvml-mock pods: namespace `mokka`, label `app.kubernetes.io/name=nvml-mock`, per-node scope, run via `kubectl exec` | same | verified (docs) |
| Lab cluster/context names, thermal flow, `GpuThermalMarginWatch=True` condition, recovery via `reset` | [Mokka NVSentinel guide](https://nvidia.github.io/k8s-test-infra/guides/nv-sentinel/) | verified (docs) |
| NVSentinel condition names `SysLogsXIDError`, `SysLogsSXIDError`, `SysLogsGPUFallenOff` | [syslog-health-monitor docs](https://github.com/NVIDIA/nvsentinel/blob/main/docs/configuration/syslog-health-monitor.md) | verified (docs) |
| Cordon labels `k8saas.nvidia.com/cordon-by`, `cordon-reason`, `cordon-timestamp` (default prefix) | [fault-quarantine docs](https://github.com/NVIDIA/nvsentinel/blob/main/docs/configuration/fault-quarantine.md) | verified (docs) |
| Taint `nvidia.com/gpu-error` | same | **example only**: taints are set per rule set; configure yours under `signals.taints` |
| `dcgmi test --inject --gpuid N -f 230 -v XID`, privileged host-network pod, irreversible, EKS `AcceleratedHardwareReady=False` | [EKS GPU node repair guide](https://docs.aws.amazon.com/eks/latest/userguide/ml-validate-gpu-node-repair.html) | verified (docs) |
| Alertmanager `/api/v2/alerts?active=true&filter=…&receiver=…` | Alertmanager OpenAPI | from the API spec; not run against a live Alertmanager here |
| Whole run against this lab | — | **not yet run** |
