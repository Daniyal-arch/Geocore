# 0005: Replicate state through Redis, not a log; replicas adopt versions

**Status:** accepted (2026-12-24)

## Context

API replicas need the leader's store. Redis pub/sub delivers at most once and nothing while a
subscriber is disconnected. Replicas behind a load balancer must agree on ETags and SSE event
ids, or every switch between replicas would invalidate a browser's cache and stream position.

## Decision

- One key per part holds its latest state; a hash holds every part's current version; pub/sub
  only announces `{kind, source, version}`.
- One Lua script compares versions, writes the part, records the version and publishes the
  notice atomically. All keys share the hash tag `{geocore}`.
- Followers subscribe first, reconcile from the hash, then apply notices and reconcile every
  30 s. A part is fetched only when its version is newer than the one applied.
- Replicas install snapshots with the leader's version (`Store.Replicate`), ignoring anything
  not newer. Trails are rebuilt locally from replicated positions.
- An API replica is ready only after its first sync.

## Consequences

- Correct under message loss, duplicates and reordering; pub/sub is only a latency path.
- No sticky sessions: ETags and `Last-Event-ID` are valid on every replica.
- Each change replicates the whole part; delta encoding is the next step for the largest
  layers.

## Rejected

- Trusting pub/sub alone (silent divergence after a reconnect).
- Redis Streams or Kafka as a log (retention and replay of states nobody needs).
- Replicas minting their own versions (cache misses and stream resets on every replica switch).
