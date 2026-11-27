# 1. Test strategy: fake clientset logic tests and kind smoke tests

Date: 2026-11-27

## Status

Accepted

## Context

Only `calculateHash` and the HTTP endpoints had tests, and no CI ran them.
Logic problems in event handling (delete, IP change, minNodeCount, retries)
were not covered at all.

A real cluster is needed to test the shipped binary, RBAC and informer
behaviour. kind is the cluster of choice, but kind nodes only report
`InternalIP` and `Hostname`, and the kubelet rewrites `status.addresses` on
every status update, so a real kind node can't be given an `ExternalIP`.

## Decision

Two layers, both in Go:

1. **Logic tests** (`package main`, `make test`): build a `Watcher` with
   `k8s.io/client-go/kubernetes/fake`, run `Run(ctx)`, change nodes through
   the fake client, and assert on the output file, a command-invocation log
   and Prometheus metric deltas. No cluster needed. Run with `-race`.
2. **Smoke tests** (`e2e/`, build tag `e2e`, `make e2e`): run the built binary
   against kind with a kubeconfig for the least-privilege `node-ip-watcher`
   ServiceAccount from `k8s-manifests/`. The tests create **fake `Node`
   objects** (no kubelet behind them) and set `ExternalIP` via the status
   subresource. The node lifecycle controller marks them NotReady but never
   deletes them; the watcher ignores readiness.

CI (`.github/workflows/ci.yml`) runs both on PRs and pushes to `main`.

## Consequences

- Edge cases that are hard to trigger on a real cluster (tombstones, command
  failures) are covered by fast tests.
- The smoke test also verifies that the RBAC manifests are sufficient.
- Fake nodes get tainted and DaemonSet pods for them stay Pending; harmless
  in a throwaway test cluster.
- The watcher is tested as a host binary only; running it in-cluster is
  not supported or tested.
- Metrics are package globals, so logic tests can't run in parallel.
