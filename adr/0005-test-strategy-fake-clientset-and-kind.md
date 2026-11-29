# 5. Test strategy: unit tests and kind smoke tests

## Status

Accepted

## Context

Unit tests cover the watcher logic, but nothing tested the shipped binary
against a real API server, and no CI ran the tests.

A real cluster is needed to test the shipped binary, RBAC and informer
behaviour. kind is the cluster of choice, but kind nodes only report
`InternalIP` and `Hostname`, and the kubelet rewrites `status.addresses` on
every status update, so a real kind node can't be given an `ExternalIP`.

## Decision

Two layers, both in Go:

1. **Unit tests** (`main_test.go`, `make test`): no cluster needed, run
   with `-race`.
2. **Smoke tests** (`e2e/`, build tag `e2e`, `make e2e`): run the built binary
   against kind with a kubeconfig for the least-privilege `node-ip-watcher`
   ServiceAccount from `k8s-manifests/`. The tests create **fake `Node`
   objects** (no kubelet behind them) and set `ExternalIP` via the status
   subresource. The node lifecycle controller marks them NotReady but never
   deletes them; the watcher ignores readiness.

CI (`.github/workflows/ci.yml`) runs both on PRs and pushes to `main`.

## Consequences

- Edge cases that are hard to trigger on a real cluster (tombstones, command
  failures, timeouts) stay in the fast unit tests.
- The smoke test also verifies that the RBAC manifests are sufficient.
- Fake nodes get tainted and DaemonSet pods for them stay Pending; harmless
  in a throwaway test cluster.
- The watcher is tested as a host binary only; the in-cluster fallback is
  covered by unit tests, not by running it as a pod.
