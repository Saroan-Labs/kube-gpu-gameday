# Contributing

Thanks for helping. The most useful contribution is a report of a real run: which platform (NVSentinel, EKS/GKE/AKS auto-repair, your own tooling), which scenario, what the scorecard said, and whether that matched what really happened.

## Signals and injectors

Fault signals (condition names, taints, labels) and injector commands must come from an official source: the vendor's docs, release notes or code. In the pull request, link the source and quote the line that supports the change. If something can't be verified, make it configurable and say so in the docs.

## Code changes

```sh
make check   # gofmt, go vet, tests with -race
make build   # ./bin/kube-gpu-gameday
make demo    # validate examples + dry run, no cluster
```

- Go, standard library first. The only dependency is a YAML parser.
- Tests use the in-memory fake cluster (`internal/kube.Fake`). Never point tests at a real cluster.
- The tool must not write to the cluster except the injection itself.
- Open an issue before large changes so we can agree on the approach.
