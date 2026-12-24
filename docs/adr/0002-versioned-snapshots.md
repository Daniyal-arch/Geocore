# 0002: One version sequence; encode once per version; ETag and 304

**Status:** accepted (2026-12-24)

## Context

Every browser re-downloaded every layer on its cadence. A 20,000-point snapshot was
JSON-encoded per request, although it changes only when its poller runs. Most responses
carried data the client already had.

## Decision

- Every store mutation takes the next number from one atomic, store-wide sequence.
- The encode cache keeps the JSON and gzip bytes of each part for exactly one version, built on
  the first read; concurrent misses share one encode (singleflight).
- Responses carry a strong ETag derived from the version and `Cache-Control: no-cache`;
  `If-None-Match` is answered with 304 after a version lookup, before any data is touched.

## Consequences

- CPU scales with the rate of change, not the number of readers. Unchanged feeds cost a 304
  with no body; a measured feed went from 58 KB to 11 KB with gzip.
- The same integer later serves as the SSE event id (ADR 0003) and replication watermark
  (ADR 0005).
- Memory holds one encoded copy per part that someone has requested.
- The cached handlers are hand-written `StreamResponse`s, so their OpenAPI schemas are
  registered explicitly.

## Rejected

- Per-request encoding plus on-the-fly compression (repeats the same work).
- Timestamps as ETags (two changes within a clock tick collide; clocks differ across replicas).
