# 2. Watcher event semantics

Date: 2026-11-27

## Status

Accepted

## Context

Writing tests (ADR 1) surfaced five places where the watcher's behaviour was
wrong or undefined:

1. A node deleted while the watch was disconnected reaches the delete
   handler as `cache.DeletedFinalStateUnknown`; the handler panicked.
2. The render hash was saved before the command ran, and events without an
   IP change returned early, so a failed command was never retried for the
   same node set.
3. Nodes were rendered in map order, so output differed between restarts.
4. At startup the informer fires ADD for every node, so once `minNodeCount`
   was reached the command ran once per further node, each time with a
   partial list.
5. A node whose `ExternalIP` disappeared kept its old IP in the output until
   the node was deleted.

## Decision

1. The delete handler unwraps tombstones; anything else is logged and ignored.
2. A failed render or command is retried on the **next event of any kind,
   including informer resync** (`resyncInterval`, default 300s), at most once
   per 30s so a resync burst does not re-run it once per node. No separate
   retry timer or setting.
3. Nodes are rendered **sorted by node name**; static IPs follow in config order.
4. Events before the initial sync only update state; the initial sync rebuilds
   state from the informer cache and renders once with the full node list.
5. A node that loses its `ExternalIP` is **dropped from the output**, like a
   delete, and subject to the same `minNodeCount` check. A stale IP may
   point traffic at an address the provider has reassigned.

## Consequences

- Worst-case retry delay after a failed command is one resync interval.
- Output now changes when a node briefly loses its external address;
  `minNodeCount` remains the guard against emptying the list.
