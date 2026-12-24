# 0001: Poll upstreams in the background; serve every request from memory

**Status:** accepted (2026-09-02)

## Context

About 95 upstream sources, most of them slow (OpenSky ~60 s, FIRMS ~3 h), rate-limited
(PeeringDB answers 429) or volunteer-run. A request path that calls them would inherit their
latency and multiply their load by the number of users.

## Decision

One goroutine per source polls on the source's own cadence and writes to an in-memory store.
HTTP handlers only read the store. Exceptions are explicit and protected: place search and live
region sources (ARCHITECTURE.md section 9).

## Consequences

- Response latency is independent of upstreams; upstream load is independent of users.
- Data is as fresh as the poll interval, and the interval is published (`interval_seconds`) so
  clients do not guess.
- A restart loses the in-memory state; heavy sources are protected by a disk cache.
- Go was chosen for this shape: cheap goroutines, millisecond cold start, small memory.

## Rejected

- A proxy that calls upstream per request (latency and abuse).
- A database for the latest state (the state is a snapshot that fits in RAM).
