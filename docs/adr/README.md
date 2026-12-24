# Architecture decision records

Each record states one decision: the context that forced it, what was decided, what it costs,
and what was rejected. [ARCHITECTURE.md](../../ARCHITECTURE.md) describes the system as a whole.

| # | Decision | Status |
|---|---|---|
| [0001](0001-poll-into-memory.md) | Poll upstreams in the background; serve every request from memory | Accepted |
| [0002](0002-versioned-snapshots.md) | One version sequence; encode once per version; ETag and 304 | Accepted |
| [0003](0003-sse-change-stream.md) | Push changes over Server-Sent Events, resync by state | Accepted |
| [0004](0004-lease-and-epoch-fencing.md) | One poller by Redis lease, epochs as fencing tokens | Accepted |
| [0005](0005-state-based-replication.md) | Replicate state through Redis, not a log; replicas adopt versions | Accepted |
