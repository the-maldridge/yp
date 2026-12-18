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
  It injects a failure (`-scenario health|death`) and prints p50, p90, p99 and
  max time for all watchers to observe it. `-scenario steady` measures
  heartbeat latency alone. `-decode` makes watchers parse each result.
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
  about 26ms. A service on 8000 nodes is a 1.2 MB JSON response, 48 KB gzipped,
  encoded once per change and shared.

## Lab hardware and what it implies

- Every host has a 1 Gbit/s copper interface. About 117 MB/s is usable.
- Two large hosts (about 80 GB, dual Xeon) and several small ones (4 cores,
  4 GB).
- Wire cost of one change to the 8000-instance service, estimate: 8000 watchers
  times about 48 KB is about 384 MB.
  - Split over three servers that is about 128 MB each, so about 1.1s of pure
    wire time per server at line rate.
  - Received by a single generator host it is about 3.3s, so one generator on
    1 GbE measures its own NIC, not the servers.
- Sustained change rate: a server on 1 GbE can fan out the full result about 0.9
  times per second. Faster churn saturates the link. Long polls coalesce, since
  a watcher that is still downloading just fetches the latest result next, so
  staleness should stay near two transfer times, but the saturated link may
  starve heartbeats and cause false lease expiries. This is the main risk.

## Tool changes needed first

1. Multi-process generation, so receive bandwidth is spread over several hosts
   and no single NIC is the measurement:
   - `-prefix` for node names, so generators do not collide.
   - `-total` for the fleet-wide instance count that means "ready" and
     "converged", since each process owns only part of the fleet.
   - `-inject` to say which one process owns the failure (agent 0), and `-at`
     as an agreed wall-clock instant: all processes wait until ready, the
     injector acts at that instant, and observers measure from it.
   - `-ready-timeout` long enough for staggered starts.
   - Clocks must agree: run chrony, record each host's offset, and treat any
     offset over a few milliseconds as noise on the result.
2. A churn scenario: flip the health of random agents at a fixed rate for a set
   time, then restore them and time how long until every watcher is back to the
   full set. Report heartbeat errors and latency throughout.
3. Per-run capture of each server's `/metrics`, CPU, and NIC throughput.

## Phases

### A: software limits over loopback (one large host)

Separates the code from the wire.

- Run three `svc server` processes and `svcload` on one large host, loopback
  only, with the servers and the generator on different CPU sockets.
- Ladder: 1000, 4000, 8000 agents. Scenarios: steady, health, death (lease 30s),
  health with `-decode`.
- Expect convergence in well under a second and no heartbeat errors. If this
  phase is slow, the problem is in the code, not the network, and Phase B is
  pointless until it is fixed.

### B: the real network

- Servers on three small hosts. Generators spread over both large hosts and as
  many small hosts as needed, so each generator's share of 384 MB is small.
- Same ladder and scenarios, plus churn at rates of 0.2, 0.5, 1 and 2 changes
  per second against the 8000-instance service.
- Repeat with three servers and then six, to see whether per-server egress is
  the limiter.
- Record `ping` round trip times and the NIC speed negotiated on each host.

### C: server restart and reconnect storm

- During a health flip, kill one server and restart it.
- Kill all three and restart them together, so all 8000 agents reconnect at
  once. Measure time until every watcher holds the full result and until
  `/ready` would be true, and the p99 of handshakes.

## Pass criteria

- Death: max under 60s at 8000 agents.
- Health: max under 10s at 8000 agents, including with churn up to the highest
  rate tested, and including the restart scenarios.
- Zero heartbeat errors and zero false lease expiries
  (`svc_lease_expirations_total` equals the number of injected deaths).
- Heartbeat PUT p99 under 1s during a fan-out.

## Decisions the results drive

- Wire-bound (health max close to 128 MB divided by link speed, or heartbeat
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
