# Replicating between datacenters

Status: built, and tried in the lab with two sites of 3500 agents: see the
[results](results/2026-12-19-sites.md).

## Goal

An agent talks only to the servers of its own datacenter, and can still find the
services of every other one. A datacenter that is cut off keeps working, and one
that fails does not harm the others.

## Design

Agents register with all of their own site's servers, as now. In addition, each
server follows every other datacenter: it picks one of that site's servers, copies
the nodes registered there, and waits for changes.

```
 dc1 agents --> dc1 servers (x3) <--- follow ---> dc2 servers (x3) <-- dc2 agents
```

- **Only a site's own nodes are sent.** Copies are never passed on, so there are no
  loops, and one place decides what is true of each node. Every site must therefore
  be able to reach every other.
- **No leader.** Each server follows by itself. With D sites of S servers, a server
  holds D-1 connections. If the server it follows fails, it moves to another.
- **Heartbeats stay local.** A renewal is not a change, so it does not cross sites.
  A host's own site decides when it is dead, and the others are told.

## What changes for users

A query without `dc` means the local site. Otherwise remote instances would turn up
in every load balancer without anyone asking for them.

| `dc` | Result |
|---|---|
| not given | the server's own datacenter |
| `dc=dc2` | that one |
| `dc=any` | all of them |

This holds for the API, `yp query`, `yp watch` and templates. Preferring local
instances and falling back to remote ones is:

```jinja
{% for s in service("web") or service("web", dc="any") %}
```

`any` is refused as the name of a datacenter. Node addresses must be reachable
from the other sites; nothing here translates them.

## Configuration

On servers only:

```yaml
dc: dc1
state_dir: /var/lib/yp       # required with peers
peer_ttl: 1h                  # default; see "When a site cannot be reached"
peers:
- dc: dc2
  servers: [https://yp1.dc2.example.net:8500, https://yp2.dc2.example.net:8500]
  ca: /etc/yp/dc2-ca.pem     # default: the CA in tls
```

A separate `ca` lets sites have their own authorities, without a dc2 certificate
being able to register a host in dc1. Adding a site means adding it to the servers
of the others and restarting those one at a time.

## API

`GET /v1/replica` returns the server's own nodes, in full the first time:

```json
{"dc": "dc2", "feed": "9f3c...", "index": 123, "full": true, "nodes": [...]}
```

`?feed=9f3c...&index=123&wait=30s` then waits for a change and returns only what is
different: `nodes` that are new or altered, whole, and the names of those `removed`.

- `feed` is random for each server process. Indexes mean nothing on another server,
  so if `feed` does not match, or the index is older than the deletions still
  remembered (`tombstone_ttl`, 10m), the answer is full.
- It obeys the same rules as other reads: 503 while warming up and when stopping. A
  server that is still filling up therefore cannot empty another site's copy.
- A follower that was sent changes waits a second before it asks again, or a tenth of
  `peer_ttl` if that is less. So a change after a quiet spell goes at once, and a burst
  in few answers.
- Unknown fields are ignored, so that sites can be upgraded separately.
- It needs no client certificate. It tells no more than `/v1/nodes`, which anyone
  who can reach the server can read already.

## The copy

The copy of a site is **exactly what the server being followed last said**. It does
not compare generations, as registration does. If it did, then after moving from a
server that had seen a newer heartbeat to one that had not, a deletion could look
old and be ignored, and a dead host would stay forever. The price is that after a
move a node can step back to slightly older content, until that server has the next
heartbeat (a third of a lease, 10s).

- A full answer is compared with the copy, and only real differences are stored. So
  moving to another server does not wake watchers.
- Nodes that claim a `dc` other than the peer's are refused, and logged.
- Leases are checked only for the server's own nodes.
- A server accepts registrations only for its own `dc`, with or without TLS.

## When a site cannot be reached

**Its last known instances stay for `peer_ttl`.** A server cannot tell a broken link
from a dead site, and removing a whole site from every config at each network fault
would be the worse mistake. Until then they may be out of date, so programs that use
them should run their own checks, as load balancers do.

**Then the whole site is taken to be dead**, and all of its nodes are dropped at
once. They return with the first answer from any of its servers.

- The time counts from the last good answer of any server of the site. One server
  that answers is enough to keep it. Errors, and the 503 of a server that is
  starting or stopping, are not answers.
- An idle site answers every 30s, so the drop can come up to 30s less than
  `peer_ttl` after the fault. (A `peer_ttl` under 90s makes it answer more often.)
- Each server keeps its own time, so those of a site drop a peer within about 30s of
  each other.

Each server reports:

- `yp_peer_up{dc}`, `yp_peer_dead{dc}`, and `yp_peer_age_seconds{dc}`, the time
  since the last answer. An age over about a minute is a fault.
- The same in `GET /v1/dcs`, and log lines when a site is lost, dropped or back.

**Across restarts.** A restarted server has no copy. If it started answering while
the link was down, it would tell its site that the other one is empty, and a rolling
upgrade would do so on every server. So each copy is saved in `state_dir`, at most
every 10s and by a rename, and loaded at start. Reads are refused during the warmup
(30s), by when the site has normally answered and replaced it. Startup never waits
for another site. Time when the server was not running counts towards `peer_ttl`, so
a copy older than that is not loaded.

## What to expect

Estimates, except where measured:

- **Delay:** up to 1s at the feed and 1s at the watch, plus the link. I would accept
  3s from a health change at one site to the last watcher at another.
- **Full copy:** 8000 nodes with 5 services each came to 5.3 MB of JSON, 0.41 MB
  compressed (measured on made-up data, which compresses better than real data).
  With three servers that is about 1.2 MB per remote site when all restart.
- **Steady traffic:** one node, under 1 KB, for each change and each server
  following. Nothing grows with heartbeats or with the number of agents watching.
- **Memory:** every server holds every site.

## Limits

- If the server being followed has itself lost touch with its agents, it expires
  them, and the copy follows. That already happens to watchers in its own site. The
  node counts in `/metrics` are the place to alert on it.
- The same node name in two sites is two nodes.
- A mesh suits a handful of sites. Dozens would need nodes to be passed on.

## Alternatives

- **Agents register with every site.** No new code in the server, but every
  heartbeat crosses every link, and a broken link expires healthy hosts.
- **Queries forwarded to the other site when asked.** No copies to go stale, but a
  broken link empties results, and every watch crosses it.
- **One elected server per site does the copying.** Saves a few connections, at the
  price of an election.
- **Raft or gossip across sites.** Each node has one writer, so there is nothing to
  agree on.

## Order of work

1. The meaning of `dc`, registrations for the own `dc` only, and leases for own
   nodes only. Useful alone, and changes the API before anyone depends on it.
2. The feed, and copies in the catalog.
3. Following, configuration, saved copies and metrics.
4. Tests: failover without waking watchers, no dead host kept after a move, a
   broken link, a restart with the link down, and a peer that sends another site's
   nodes.
5. Lab run: the machines split into two sites of 4000 agents, with a small proxy
   between them that adds 80ms and can be cut. It needs no root. Pass: 3s across
   sites, no change to a site's own results while the link is cut, and the same
   catalogs everywhere 5s after it is back.

## Decided

1. A query without `dc` means the local site.
2. A site none of whose servers can be reached is dropped after `peer_ttl`.
