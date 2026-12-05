# Changelog

## v0.1.0 (unreleased)

First version.

- `run`: baseline → inject → timed checks → revert → timed recovery checks → scorecard (Markdown + JSON).
- Injector backends: `mokka` (NVIDIA nvml-mock-ctl, auto-revert also on error/Ctrl-C), `dcgmi` (irreversible; flag + node opt-in label + pod-on-node checks), `manual`.
- Checks: `detected`, `cordoned`, `drained`, `rescheduled` (with "pod back on the faulted node" violation), `alert` (Alertmanager v2), `http`, `command`, `log`, `cleared`, `uncordoned`; `after` dependencies, targets, timeouts, optional checks.
- `validate`, `run --dry-run` (exact commands, no cluster), `report` (re-render a scorecard).
- Live runs require an explicit `--context` and a typed confirmation.
