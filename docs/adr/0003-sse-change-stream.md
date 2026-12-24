# 0003: Push changes over Server-Sent Events, resync by state

**Status:** accepted (2026-12-24)

## Context

With per-feed polling, each browser sent up to ~95 requests per refresh cycle, most answering
"nothing changed", and fast changes waited for the next tick.

## Decision

`GET /events` streams `change` events carrying `{source, kind, version, count}`, never the
data. Each stream starts with one `sync` event listing the current version of every part newer
than `Last-Event-ID`. The broker never blocks: a subscriber that falls behind gets `resync` and
is disconnected. The client pulls a layer when it changed, with the interval cadence as the
fallback when the stream is down.

## Consequences

- Requests follow changes, not timers; the follow-up fetch is a conditional GET (ADR 0002).
- Reconnects need no server-side log: a client away for an hour receives one `sync` event.
- Long-lived connections need care: the route sits outside the request timeout and
  compressor, clears its write deadline, sends heartbeats, and is capped per process.
- A slow client costs only its own buffer.

## Rejected

- WebSockets (bidirectional, which is not needed; more proxy and reconnect handling).
- Pushing data in events (every browser would receive every layer, shown or not).
- An event log with replay (state to retain; replays of intermediate states nobody needs).
