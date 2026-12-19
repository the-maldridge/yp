# Sending watchers only what changed

Status: implemented and passed in the lab ([results](results/2026-12-18.md#deltas)).
Bursts turned out to need combining, which was first listed as an alternative.

## Problem

A watcher is sent the whole result whenever any part of it changes. For a
service on 8000 hosts that is 55 KB gzipped to each of 8000 watchers, 441 MB for
one health change. Three servers on 1 Gbit/s links therefore keep up with 0.5
changes/s and fail at 1 ([results](results/2026-12-18.md)). When they fail,
heartbeats queue behind results and healthy hosts can expire.

## Proposal

A watcher says which version it holds, as it does today, and adds `delta=1`. If
the server still knows how to get from that version to the current one, it
answers with the difference. If not, it answers with the full result, as now.

Measured with the repo's own types, 8000 instances in the result:

| Instances changed | Full, gzipped | Delta, removed | Delta, added or changed |
|---|---|---|---|
| 1 | 52 KB | 122 B | 215 B |
| 100 | 52 KB | 384 B | 865 B |
| 1000 | 52 KB | 2.7 KB | 7.2 KB |
| 4000 | 52 KB | 10.8 KB | 24.6 KB |

(Bodies only, gzipped from 100 up. 55 KB is the figure for the lab's data.)

## API

Request: `GET /v1/services?service=web&index=N&wait=55s&delta=1`

A delta answer carries the header `X-Svc-Since: N` and this body:

```json
{
  "index": 1766098800000412,
  "since": 1766098800000411,
  "removed": [{"dc": "dc1", "node": "host1", "id": "web"}],
  "changed": [{"node": "host2", "dc": "dc1", "address": "10.1.0.2", "service": {}}]
}
```

- `changed` holds whole instances, both new and altered. An instance is
  identified by `dc`, `node` and service `id`, which is unique on a node.
- `removed` means "no longer in this result". With the default health filter, a
  host that turns critical is removed, and is in `changed` when it recovers.
- `X-Svc-Index` is as now. `X-Svc-Count` is still the size of the whole result.
- A wait that times out gets a delta with neither list. Today it gets the full
  result, which costs a quiet 8000-host fleet about 8 MB/s.
- No `X-Svc-Since` header means the body is a full result.

Nothing changes without `delta=1`. An old client on a new server gets full
results, and so does a new client on an old server, which ignores the parameter.
Servers and agents can be upgraded in any order.

Only queries that name a service get deltas. Others have no shared result to
compare and keep getting full answers.

## Version numbers must stop repeating

This had to be fixed first, and has been; the text below describes the old behaviour. Each result's version starts at 1 and counts up, and
goes back to 1 when the server restarts or when its result cache is wiped, which
happens after 4096 distinct queries. The same number can then mean two different
lists, and a delta applied to the wrong one leaves a watcher wrong until its next
full result.

It is already a bug. In a test, a watcher held version 1, the cache was wiped, a
second instance registered, and the new result was also version 1: the watcher
slept through the change until its wait ran out.

Fix: take each new version from the clock, in microseconds, and always above the
last one given out. The catalog index, which is the version for queries that name
no service, also starts from the clock instead of 0. An empty catalog used to
have index 0, which means "holding nothing", so such a query hung.

A version stays an opaque number that clients compare only for equality, and fits exactly in a JavaScript number. It could repeat only if
the clock were set back across a restart, or if a server made over a million
versions a second for its whole life.

## Server

`catalog`: when a cached result is recomputed and differs, merge the old and new
lists, which are both sorted, into one step: from version, to version, removed,
changed. This took about 6 ms for 8000 instances, once per change. The cached
result keeps its recent steps.

To answer a watcher at version N, join the steps from N to now, the last word on
each instance winning. Send the full result instead when N is not in the history.
The history drops its oldest steps beyond 64 steps, or once they hold more
entries between them than half the result. A watcher wakes on every change, so
only one on a stalled connection should fall that far behind.

`api`: cache the encoding of each (from, to) pair, so that watchers at the same
version share one body. Skip gzip below 1 KB, where it does not help. The full
body is then built only when someone needs it, saving about 16 ms per change.

Combining bursts: a caller is given new versions of a result at least 1s apart.
A change after a quiet spell goes out at once; those close behind it are joined
and wait for up to 1s. Versions are times, so the version a caller holds says how
long to wait, and all watchers stay in step and share encodings. Without this
each change is a separate round to every watcher. 240 hosts recovering together
then kept three servers busy for over 30s, worse than full results, which a
full link had been combining by accident.

`/metrics`: count watch answers by kind (full, delta, unchanged) and their bytes,
to show whether deltas are really being used.

## Client

`Watch` asks for deltas and still delivers complete lists, so its callers do not
change. It applies each delta to a copy, because the reader may still hold the
previous list. `Services` still makes plain, full queries.

It drops its version and fetches the full result if `X-Svc-Since` is not the
version it asked from, or if the list's length afterwards is not `X-Svc-Count`.
After any error or change of server it starts from a full result, as now.

## What to expect

- Wire: with headers, under 1 KB per watcher per change (estimated), so under
  8 MB across the fleet instead of 441 MB. The links stop being the limit.
- CPU becomes the next limit. One small watch answer cost about 115 us of server
  CPU over mTLS, and a heartbeat about 240 us (1000 connections over loopback on
  a 2-core i3). For 8000 watchers on three servers that is about 0.3 CPU-seconds
  per server per change: fine at 2 changes/s, and likely to run short at around
  5. This is a projection, for the lab to check.
- Heartbeats no longer queue behind results, so a separate connection for them
  should not be needed.

Not improved: a first fetch, a move to another server, and a full restart all
still send full results. The 42.7s restart time is mostly the 30s warmup.

## Alternatives

- **Identify a result by a hash of its contents.** Servers would then agree on
  versions, and a watcher could change server without a full fetch. But that
  fetch already takes about a second for a third of the fleet, so it buys little
  now. It can be added later, because clients treat the version as opaque.
- **Stream changes over one open response.** Saves the request per change, but
  needs new handling for slow readers, timeouts and failover. Worth another look
  if CPU proves to be the limit.
- **Stronger compression or more servers.** Each raises the limit only in
  proportion, where deltas raise it by a factor of 50 or more.

## Order of work

1. Non-repeating versions, with the test above. Worth having on its own.
2. Catalog history and joined deltas. A randomized test applies deltas from
   watchers at random lags and checks each list against the full result.
3. API, encoding cache and metrics.
4. Client. Tests cover an old server, an old client, a restart, a cache wipe, a
   mismatched base and a wrong count.
5. svcload: at the end of a run, decoding watchers compare the list they built
   with a fresh full result, so that a wrong list fails the run.
6. Lab, 8000 agents on three and five servers: single health change and death,
   churn at 0.5, 1 and 2/s, then 5 and 10/s to find the new limit, and the
   phase C restarts.

Done when three servers pass 2 changes/s: every change seen within 10s, no failed
heartbeats or false expiries, heartbeat p99 under 1s, and no wrong lists.
