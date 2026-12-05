# Security

Please report vulnerabilities privately through GitHub's **Report a vulnerability** button on the Security tab of this repository. Do not open a public issue.

We aim to acknowledge reports within 3 working days.

## Design notes

- Every kubectl call is pinned to the `--context` you pass; the current context is never used implicitly.
- Cluster writes: only the injection (`kubectl exec` into the injector pod you named or that Mokka runs). Everything else is `get` / `logs`.
- `command` checks run local programs listed in the scenario file. Only run scenarios you trust.
- HTTP calls go only to the Alertmanager and service URLs in the scenario.
- No telemetry.
