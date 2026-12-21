# How yp works

## The parts

Everything is one program, `yp`.

- **The agent** (`yp agent`) runs on every host. It reads which services the host
  offers from YAML files, checks their health, and registers them with the servers. It
  also writes config files from templates for the programs on that host.
- **The servers** (`yp server`) hold the catalog: every node, its services and their
  health. Run about three in each datacenter. They keep it in memory only.
- **Readers** are the agents' templates, `yp query` and `yp watch`, the web page,
  and anything that uses the HTTP API.

Some words used throughout:

- A **node** is a host with an agent. It has a name, a datacenter and an address.
- A **service** is a name such as `web`. An **instance** is one copy of it on one node.
- An instance is **passing**, **warning** or **critical**, or **drained** if it was taken
  out of use on purpose.

## Registering

The agent sends its node, whole, to **every** server of its datacenter. It does so
when something changes, and otherwise every 10 seconds as a heartbeat.

The servers of a datacenter do not talk to each other. There is no leader and no
quorum, and any one server is enough. This works because each node has exactly one
writer, its own agent, so there is never a conflict to settle. Each push carries a
number that only goes up, so a late one cannot undo a newer one.

The files in the services directory are watched, so adding, changing or deleting one
takes effect at once. A file with a mistake keeps its last good content, and the agent
logs why.

## Leases

Each push renews the node's **lease**, 30 seconds unless set otherwise. If the servers
hear nothing for that long, they drop the node and everything on it.

- An agent that is stopped has its node kept for 10 seconds more. If it was only
  restarted, nobody notices; if not, the node goes then. `restart_grace` sets the time.
- `yp leave` takes a host out at once. Use it before a planned reboot or before removing
  a host, since its services may stop sooner than those 10 seconds.
- `yp drain` takes a host's services out of use but leaves them in the catalog, for
  work on a host that stays up, or on one service. See [Draining](#draining).
- A host that loses power is gone when its lease runs out.
- A heartbeat that changes nothing wakes no readers.

## Health

The agent runs the checks itself, on the host: a TCP connection, an HTTP request or a
command. Only a *change* in health is sent to the servers.

- A service without a check is passing for as long as its agent runs.
- A new service is critical until its first check has finished.
- `failures` sets how many checks in a row must fail before a passing service stops
  being so. Recovery takes one good check.

Since the check is local, it says that the service works, not that others can reach
it. Load balancers should still do their own.

## Draining

`yp drain` marks a host's services, or some of them, as **drained**. Readers that ask
for passing services, as templates and `yp query` do unless told otherwise, stop seeing
them within a second, so traffic moves elsewhere while the host keeps running. Unlike
`yp leave`, the services stay in the catalog: the web pages show them, Prometheus still
scrapes them, and their checks go on.

A drain lasts until `yp drain -undo`, even when the agent is restarted or the host
rebooted in between, as the agent keeps it in its `state_dir`. The alert
`YPDrainedLong` points out one that has lasted more than a day.

## Finding services

Readers ask for a service by name, and can narrow it by tag, node, datacenter and
health. Unless told otherwise they get **passing** instances in the **local**
datacenter.

To follow a service, a reader repeats its request with the number of the answer it
has. The server holds the request until there is something new. It then sends only what
changed, so one change among 8000 instances costs each reader a few hundred bytes and
not the whole list. Bursts are combined: the first change goes out at once, and later
ones at most once a second.

Any server will do. If one fails, the reader moves to another and is told only if
something is really different.

## Writing config files

This is how most programs find services. The agent renders a Jinja2 template with the
current instances. If the result differs from the file, it can check the new one, puts
it in place in one step, and runs a reload command. If anything goes wrong, the old
file stays. See [templates](templates.md).

Prometheus can ask the servers directly what to scrape. See
[Prometheus](prometheus.md).

## Several datacenters

Agents only ever talk to their own datacenter. Each server also follows one server in
each other datacenter, copies its nodes, and hears of changes as they happen.

- Asking for `dc=any` shows all of them. A template can prefer local instances and fall
  back to others.
- Heartbeats do not cross. A host's own datacenter decides when it is dead.
- If a datacenter cannot be reached, its last known instances stay for `peer_ttl`, an
  hour by default. After that it is taken to be dead and dropped whole, until one of
  its servers answers again.

See [replication](replication.md).

## When things fail

| What | What happens |
|---|---|
| A service fails its check | Readers hear of it, usually within a second of the check. |
| A host dies | It is dropped when its lease runs out, 30s by default. |
| An agent is restarted or upgraded | Nobody notices, if it is back within `restart_grace`, 10s by default. |
| An agent is stopped | Its node is dropped after `restart_grace`, though its services may still run. |
| An agent crashes and is restarted within its lease | Nobody notices. |
| One server dies | Its readers move to another, and agents keep the others up to date. |
| A server restarts | It starts empty, and refuses reads for 30s while agents register again. Readers use the others meanwhile. |
| All servers are down | No changes are seen. Config files and watches keep what they have. |
| All servers restart together | As above, for as long as that takes and 30s more. |
| The link to another datacenter breaks | Each side works on. The other's instances stay, perhaps out of date, until `peer_ttl`. |
| A template has a mistake | The old file stays, and the agent logs the error. |

The common idea is that a reader keeps the last good answer rather than acting on a
missing one. A short outage of `yp` is therefore not an outage of what uses it. The
cost is that an answer can be out of date, so clients must still cope with an instance
that does not respond.

## Security

- Agents and servers use TLS, and each checks the other's certificate. An agent can
  register only the node that its certificate names, in the server's own datacenter.
- **Reading needs no certificate or login.** Anyone who can reach a server can see the
  whole catalog, which includes addresses, labels and the output of failing checks.
  Limit who can reach the servers, and keep secrets out of labels and check output.
- `public_listen` offers the same reading over plain HTTP. It cannot register anything.
- Without `tls` in the config, anyone can register anything. That is for development.
- The agent normally runs as root, to write config files and reload programs. Whoever
  can write its config, services directory or templates can act as root.

## What it does not do

- **It stores nothing but the catalog.** There is no key-value store, locking or leader
  election.
- **It does not answer DNS queries.**
- **It does not start, stop or place services.**
- **It does not promise that all servers agree at every moment.** Two may differ for a
  second or so after a change.
- **It does not authenticate readers**, as above.

## How far it has been tested

With simulated agents that use the real protocol, on servers with 4 threads and 4 GB:

| | |
|---|---|
| Largest fleet | 8000 agents on three servers, all following one service |
| Health change to the last reader | 0.2 to 0.3s |
| Constant changes, 10 a second | each seen within 1.4s |
| One server killed | all readers settled within 1.9s |
| Two datacenters of 3500 agents | changes seen across within 1.4s |

Agents that each follow many services have not been tested at that size. The details
are in the results for the [fleet](results/2026-12-18.md) and for
[two datacenters](results/2026-12-19-sites.md). A [trial](results/2026-12-20-trial.md)
with real agents covers faults, upgrades and a day of running.
