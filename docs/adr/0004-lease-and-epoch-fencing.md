# 0004: One poller by Redis lease, epochs as fencing tokens

**Status:** accepted (2026-12-24)

## Context

Scaling out must not multiply upstream load: every source must be polled once, whatever the
number of servers, and a crashed poller must be replaced without operator action.

## Decision

- Pollers compete for one key with `SET NX PX`; renewal and release are Lua scripts that act
  only if the key still holds the caller's owner id.
- The leader renews every TTL/3 and steps down when its last confirmed renewal is older than
  the TTL minus a margin.
- Each election runs `INCR epoch`; the leader seeds its version sequence with `epoch << 32`.
  Versions of a later term exceed all versions of earlier terms, so a deposed leader's late
  writes are rejected by the publish script and by replicas.

## Consequences

- Failover takes at most one TTL; replicas keep serving meanwhile.
- Split brain cannot corrupt data: stale writes are older by construction.
- 32-bit shift keeps versions below 2^53 (Lua and JavaScript use doubles) for two million
  elections.
- Leadership depends on Redis availability.

## Rejected

- Consensus (etcd, Raft): correct but heavy for one leader key.
- Leases without fencing: a paused leader could overwrite newer data after it resumed.
