# yp

`yp` keeps track of which services run where, and which of them are healthy, and
tells the programs that need to know.

The name is a nod to NIS, whose commands also start with `yp`. It is not NIS and has
nothing in common with it but the idea of looking things up.

An **agent** on every host registers that host's services and checks their health. A
few **servers** in each datacenter hold the resulting catalog in memory. Programs
find services in the form they already understand: the agent writes their config
files from templates and reloads them when something changes. There is also a
command, an HTTP API and a web page.

```
 host                                   servers (three or so)
┌────────────────────────────┐         ┌──────────────┐
│ services.d/web.yaml ─┐     │  push   │   catalog    │◀── yp query, web page, API
│ health checks ───────┴▶ agent ──────▶│  in memory   │
│                          │ │◀────────│              │◀──▶ other datacenters
│ haproxy.cfg ◀─ template ─┘ │ changes └──────────────┘
└────────────────────────────┘
```

In the lab, 8000 agents on three small servers all heard of a health change within
0.3s. A host that dies without a word is gone within about 30s, or whatever lease you
choose.

**Status:** in development. It has been tested with thousands of simulated hosts, but
has not been deployed anywhere yet.

## Try it

This needs Go and runs everything on one machine, without TLS.

```sh
go build ./cmd/yp
mkdir -p /tmp/yp-try/services.d && cp yp /tmp/yp-try && cd /tmp/yp-try

cat > server.yaml <<'EOF'
dc: dc1
listen: "127.0.0.1:8500"
warmup: 0s
EOF

cat > agent.yaml <<'EOF'
dc: dc1
address: 127.0.0.1
servers: ["http://127.0.0.1:8500"]
services_dir: /tmp/yp-try/services.d
templates:
- source: /tmp/yp-try/backends.j2
  dest: /tmp/yp-try/backends.conf
  min_interval: 1s
EOF

cat > services.d/web.yaml <<'EOF'
name: web
port: 18080
tags: [demo]
check: {type: tcp, interval: 1s}
EOF

cat > backends.j2 <<'EOF'
{% for s in service("web") %}
server {{ s.node }} {{ s.address }}:{{ s.service.port }}
{% endfor %}
EOF

./yp server -config server.yaml &
./yp agent -config agent.yaml &
```

Nothing listens on port 18080 yet, so `web` is critical and `backends.conf` is empty:

```sh
./yp query -config agent.yaml -health any web
```

Start something there, and within a few seconds it is passing and in the file:

```sh
python3 -m http.server 18080 --bind 127.0.0.1 &
sleep 3; cat backends.conf
```

The web page is at <http://127.0.0.1:8500/ui/>. `kill %1 %2 %3` stops it all.

## Documentation

- [How it works](docs/how-it-works.md): the parts, what happens when things fail, and
  what it does not do.
- [Installing](packaging/README.md): archives, the container image, certificates and
  upgrades.
- [Reference](docs/reference.md): every setting, command, API call and metric.
- [Templates](docs/templates.md): writing config files.
- [Prometheus](docs/prometheus.md): scraping every service, each as its own job.

Design notes and measurements: [sending only changes](docs/delta-watch.md),
[several datacenters](docs/replication.md), and the results of the
[fleet](docs/results/2026-12-18.md) and [two-site](docs/results/2026-12-19-sites.md)
tests and of a [trial](docs/results/2026-12-20-trial.md) with real agents.

## Building

`go build ./cmd/yp`, and `go test ./...`. Releases are made with goreleaser;
`goreleaser release --snapshot --clean` builds one without publishing it.
`cmd/ypload` is the load generator.

## License

[ISC](LICENSE).
