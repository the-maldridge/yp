# Fleet convergence test plan

This is the plan for proving, on real hardware, that a failure is noticed by
every node of an 8000-node datacenter quickly enough. It was written before
any run at that scale, so every figure below marked "estimate" is unmeasured.

## The claim under test

- A host that dies without deregistering leaves every watcher's result within
  60 seconds (lease 30s, sweep 1s, so about 31s expected).
- A reported health change reaches every watcher within 10 seconds.
- Neither depends on the number of watchers, up to 8000 watching one service
  that runs on all 8000 nodes.
- Heartbeats keep succeeding while a large result is being fanned out, so
  healthy hosts are not expired by the system's own traffic.

"Converged" means the last watcher in the whole fleet has received a result
without the failed instance. The number that matters is the maximum, not the
median.

## What exists

- `cmd/svc`: the agent and server. `cmd/svcload`: the load tool.
- `svcload` runs simulated agents, each with its own certificate (issued with a
  `-mgmt` host-atom, so suffix stripping is exercised), its own connections,
  heartbeats at a third of the lease, and a long-poll watch on service `web`.
  It injects a failure (`-scenario health|death|churn`) and prints p50, p90, p99
  and max time for watchers to settle on the right result. `-scenario steady`
  measures heartbeat latency alone. `-decode-every N` makes every Nth watcher
  decompress and parse its results, reported separately.
- Churn fails one more agent at each step, so the count a watcher holds says
  which changes it has seen. After `-duration` all are restored at once.
- One fleet can be split over processes and hosts with `-prefix`, `-total`,
  `-inject=false` and `-at stdin`.
- Embedded mode runs servers inside the tool, which shares CPU with the
  agents. External mode (`-urls`, `-ca-cert`, `-ca-key`) drives separate `svc
  server` processes. `-gen-ca DIR -server-names IP,NAME` writes a test CA and
  server certificate.
- Each simulated agent holds about three connections in external mode (HTTP/2
  multiplexes its pushes and its watch), so 8000 agents is about 24k client
  descriptors and about 8k per server. Raise `ulimit -n` accordingly.
- Measured so far, all in one process in a sandbox limited to 4096 descriptors:
  500 agents health flip max 11ms; 1800 agents with decoding max 970ms; 600
  agents host death with a 6s lease max 4.5s; 300 agents against three separate
  server processes health flip max 9ms and death max 7.4s with a 9s lease.
- In-process, 8000 catalog watchers on 8000 instances all see one change in
  about 26ms. A service on 8000 nodes is a 1.1 MB JSON response, 55 KB as the
  server gzips it (it uses the fastest level), encoded once per change and
  shared.
- Decompressing that result takes 1.4ms of CPU and parsing it 23.5ms (i3-4160T).
  A real host does it once per change; a generator standing in for 8000 would
  spend 11 and 188 CPU-seconds, so by default watchers do neither.
- A watch that times out (55s) is answered with the full result even though
  nothing changed, and watchers woken together time out together, so a quiet
  fleet still sends everything every 55s in bursts.

## Lab hardware and what it implies

- Every host has a 1 Gbit/s copper interface. About 117 MB/s is usable.
- Two large hosts, node11 and node12 (80 GB, two 6-core Xeon E5-2430L v2), and
  ten small ones, node1 to node10 (2 cores, 4 threads, 4 GB; node6 has 8 GB).
- Every agent connects to every server, so each server needs a descriptor per
  agent however many servers there are.
- Wire cost of one change to the 8000-instance service, estimate: 8000 watchers
  times about 55 KB is about 441 MB.
  - Split over three servers that is about 147 MB each, so about 1.3s of pure
    wire time per server at line rate; over five, 88 MB and 0.75s.
  - Received by a single generator host it is about 3.8s, so one generator on
    1 GbE measures its own NIC, not the servers.
- Sustained change rate: a server on 1 GbE can fan out the full result about 0.8
  times per second. Faster churn saturates the link. Long polls coalesce, since
  a watcher that is still downloading just fetches the latest result next, so
  staleness should stay near two transfer times, but the saturated link may
  starve heartbeats and cause false lease expiries. This is the main risk.

## Phases

### A: software limits over loopback (one large host)

Separates the code from the wire.

- Run three `svc server` processes and `svcload` on one large host, loopback
  only, with the servers and the generator on different CPU sockets.
- Ladder: 1000, 4000, 8000 agents. Scenarios: steady (3 minutes, to cover
  several watch timeouts), health, death (lease 30s), health with a sample of
  watchers decoding.
- Expect convergence in well under a second and no heartbeat errors. If this
  phase is slow, the problem is in the code, not the network, and Phase B is
  pointless until it is fixed.

### B: the real network

- Servers on node1 to node3; generators on node4 to node10 (900 agents each)
  and node11 and node12 (850 each).
- Same ladder and scenarios, plus churn at rates of 0.2, 0.5, 1 and 2 changes
  per second against the 8000-instance service.
- Repeat at 8000 with five servers, node1 to node5, and generators on node6 to
  node10 (1140 each), node11 and node12 (1150 each), to see whether per-server
  egress is the limiter. Six servers would leave six generator hosts, and both
  sides would reach line rate together.
- Record `ping` round trip times and the NIC speed negotiated on each host.

### C: server restart and reconnect storm

- During a health flip, kill one server and restart it.
- Kill all three and restart them together, so all 8000 agents reconnect at
  once. Measure time until every watcher holds the full result and until
  `/ready` would be true, and the p99 of handshakes.
- Record the smallest result any watcher was given. A restarted server starts
  empty and answers at once, so watchers may be told most of the fleet is gone.

## Pass criteria

- Death: max under 60s at 8000 agents.
- Health: max under 10s at 8000 agents, including with churn up to the highest
  rate tested, and including the restart scenarios.
- Zero heartbeat errors and zero false lease expiries
  (`svc_lease_expirations_total` equals the number of injected deaths).
- Heartbeat PUT p99 under 1s during a fan-out.

Each health and death case is run three times and the worst is reported. A run
counts only if the expired nodes named in the server logs are the injected ones
and no generator host was saturated. Expiries are read before the generators
stop, since stopping them expires everyone.

## Decisions the results drive

- Wire-bound (health max close to 147 MB divided by link speed, or heartbeat
  starvation under churn): add a delta response to watches, returning only the
  instances that changed since the revision the watcher holds, so a change costs
  kilobytes instead of tens of kilobytes times watchers. Also consider more
  servers and trimming the instance record.
- CPU-bound on servers: profile the handshake, gzip and fan-out paths.
- Reconnect storm too slow: cap concurrent handshakes per server and widen the
  agent backoff jitter.
- Death over budget with a 30s lease: shorten the lease, or add a persistent
  connection so the server can suspect a host within seconds.

## What this does not cover

- Cross-datacenter replication is not implemented yet, so nothing here measures
  it. A replication test plan follows that work.
- Simulated agents use the real protocol and client, not the agent's service
  file loading, health checks or template engine.
- Template re-render and command run time are agent-side and unmeasured.

## Recording results

Commit each run's full output, the servers' `/metrics`, and host observations
(CPU, NIC, offsets) under `docs/results/YYYY-MM-DD-<phase>/`, so the numbers
are checkable.

## Working conventions

- Commit subjects are `<path>: <what changed>` with a prose body wrapped at
  about 72 columns, ending with the attribution trailer. History is linear.
  Commit each discrete unit of work as it is finished.
- Plain HTTP is the path under test until results dispute it; websockets were
  considered and deferred (see the design discussion in the commit history).
