# Scenario reference (`kube-gpu-gameday/v1`)

Unknown fields are errors. Durations are Go durations (`90s`, `5m`) or plain seconds.

```yaml
apiVersion: kube-gpu-gameday/v1          # required
name: my-scenario                   # required
description: free text
target:
  node: worker-1                    # required: the node that gets the fault
  gpu: "0"                          # index, "all" or GPU UUID (default "0")
workload:                           # needed by drained / rescheduled
  namespace: default
  selector: app=vllm                # label selector
  minReady: 1                       # Ready pods wanted on healthy nodes (default 1)
baseline: true                      # pre-fault health checks (default true)

inject:
  backend: mokka | dcgmi | manual
  mokka:
    namespace: mokka                # default
    podSelector: app.kubernetes.io/name=nvml-mock   # default
    container: ""                   # optional
    command: fail | temp            # default fail
    mode: lost | fallen_off_bus | ecc_uncorrectable # for fail
    xid: 79                         # optional, for fail
    afterCalls: 0                   # optional, for fail
    tempC: 142                      # for temp
    revert: true                    # default true: clear the fault after the fault checks
  dcgmi:                            # real nodes, irreversible
    namespace: default
    pod: xid-inject                 # running on target.node, with dcgmi + route to nv-hostengine
    container: ""
    gpuID: 0
    xid: 79
    fieldID: 230                    # default: DCGM_FI_DEV_XID_ERRORS
    allowLabel: kube-gpu-gameday/allow-irreversible=true  # required; the node must carry it
  manual:
    instructions: "what the operator should do"

checks:                             # timed from the injection
  - name: detected                  # default: the type
    type: detected
    target: 60s                     # pass only if done within this (optional)
    timeout: 5m                     # stop waiting (default settings.defaultTimeout)
    required: true                  # default true; optional checks never fail the run
    after: other-check              # start only once that check passed (time still counts from injection)
    hint: "fix suggestion for the report"
    signals:                        # detected / cleared only; any one is enough
      conditionsTrue: [SysLogsXIDError, SysLogsGPUFallenOff, GpuThermalMarginWatch]
      conditionsFalse: [AcceleratedHardwareReady]
      taints: [nvidia.com/gpu-error]
      labels: [k8saas.nvidia.com/cordon-reason]     # key or key=value
      allocatableDrop: nvidia.com/gpu
  - type: cordoned
  - type: drained
  - type: rescheduled
  - type: alert
    alertmanager: http://localhost:9093
    alertname: GPUXidError
    matchers: {node: worker-1}      # optional label equality
    receiver: oncall                # optional receiver regex
  - type: http
    url: http://localhost:8000/health
    expectStatus: 200               # default
    maxLatency: 500ms               # optional
    consecutive: 3                  # healthy responses in a row (default 3)
  - type: command                   # local command; exit 0 = pass
    command: ["./check-resume.sh"]  # gets GAMEDAY_NODE and GAMEDAY_T0 in its environment
  - type: log
    namespace: training
    selector: job-name=ft
    container: ""
    pattern: "(?i)resumed from checkpoint"   # Go regexp, searched in logs since the injection

afterRevert:                        # timed from the revert; mokka with revert: true only
  - type: cleared                   # no fault signals left (same signals block)
  - type: uncordoned

settings:
  pollInterval: 2s                  # default
  defaultTimeout: 10m               # default
```

The signals shown under `detected` are also the defaults when none are given.

## Results

| Status | Meaning |
|---|---|
| pass | happened within the target (or no target set) |
| late | happened, after the target: counts as a failure |
| timeout | never happened before the timeout |
| violated | something that must not happen did (a workload pod placed back on the faulted node) |
| skipped | its `after` check did not pass, or an optional check failed its baseline |
| error | interrupted (Ctrl-C) or could not run |

`command` checks run local programs from the scenario file: only run scenarios you trust.
