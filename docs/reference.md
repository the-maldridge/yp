# Reference

Config files are YAML, and an unknown key is an error. Durations are written like `30s`
or `5m`. Changes to a server's or agent's config need a restart; certificates,
service files and templates are read again by themselves.

## Server config

| Key | Default | |
|---|---|---|
| `dc` | required | This server's datacenter. It cannot be `any`. |
| `listen` | `:8500` | Address for agents, peers, readers and the web pages. |
| `public_listen` | none | Address for a second listener over plain HTTP that can only be read. |
| `tls` | none | `cert`, `key` and `ca`: PEM files. The `ca` signs the agents. Without `tls`, `listen` is plain HTTP and anyone can register. |
| `identity` | none | How certificates are matched to nodes, with the next two keys. |
| `identity.strip_suffixes` | none | Endings to remove from the first label of a certificate's name before comparing it with the node: `-mgmt` lets `host1-mgmt.example.net` register `host1`. |
| `identity.allowed_domains` | any | Domains that agents' certificates must be in. |
| `default_lease` | `30s` | Lease of nodes that do not set their own. |
| `sweep_interval` | `1s` | How often leases are checked. |
| `warmup` | `default_lease` | How long after starting to refuse reads, so that every agent can register first. Raise it if agents use a longer lease. |
| `tombstone_ttl` | `10m` | How long deletions are remembered, for other datacenters that are catching up. |
| `state_dir` | required with `peers` | Absolute path for saved copies of other datacenters. |
| `peer_ttl` | `1h` | How long a datacenter may be unreachable before its nodes are dropped. |
| `peers` | none | The other datacenters. Each has a `dc`, a list of `servers`, and a `ca` if theirs is another one. |

## Agent config

| Key | Default | |
|---|---|---|
| `dc` | required | The host's datacenter, the same as its servers'. |
| `servers` | required | URLs of **every** server of the datacenter. |
| `services_dir` | required | Directory of service files. |
| `node` | the hostname | The node's name. The certificate must name it. |
| `address` | none | Where the host's services are reached. |
| `lease` | `30s` | How long servers keep the node without hearing from it. The agent renews at a third of this. |
| `restart_grace` | `10s`, or the lease if less | How long servers keep the node after its agent has stopped, so that a restart goes unnoticed. With `0` it goes at once. |
| `rescan` | `1m` | How often services and templates are read again, in case a change was missed. |
| `tls` | none | `cert`, `key` and `ca`. The `ca` signs the servers. Needed for `https` servers. |
| `metrics_listen` | none | Address to serve `/metrics` on, over plain HTTP. |
| `templates` | none | Files to write; see below. |
| `state_dir` | `/var/lib/yp-agent` | Absolute path where the agent keeps what `yp drain` did, so that it lasts across restarts. |

Each of `templates`:

| Key | Default | |
|---|---|---|
| `source` | required | The template, as an absolute path. |
| `dest` | required | The file to write, as an absolute path. Its directory must exist. |
| `mode` | as it is, or `"0644"` | Permissions, in quotes. |
| `check` | none | Command that must succeed before a new file is used. `{file}` stands for its name. |
| `reload` | none | Command to run after a change. |
| `min_interval` | `5s` | Least time between a write and the next one. |

## Service files

Every `*.yaml` or `*.yml` file in `services_dir` describes one service, or several in a
list under `services`.

```yaml
name: web
port: 8080
tags: [prod]
labels: {version: "1.2"}
check:
  type: http
  target: http://localhost:8080/healthz
```

| Key | Default | |
|---|---|---|
| `name` | required | What readers ask for. |
| `id` | `name` | Must be unique on the host; needed for two of the same service. |
| `address` | the node's | Where this service is reached. |
| `port` | none | |
| `tags` | none | Words that readers can filter by. |
| `labels` | none | Names and values for readers to use. |
| `check` | always passing | See below. |

| Key of `check` | Default | |
|---|---|---|
| `type` | required | `tcp`: a connection is accepted. `http`: a GET answers 2xx; a redirect is a failure. `exec`: a command exits with 0 for passing, 1 for warning, anything else for critical. |
| `target` | the service's address and port | `host:port` for `tcp`, a URL for `http`. |
| `command` | required for `exec` | Program and arguments, as a list. It is not run by a shell. |
| `interval` | `10s` | Pause between checks. |
| `timeout` | `5s` | After this the check is critical. |
| `failures` | `1` | Bad checks in a row before a passing service changes. |

If two files use the same `id`, none of the changes since the last good state are used,
and the agent logs both names.

## Commands

| | |
|---|---|
| `yp server -config FILE` | Run a server. |
| `yp agent -config FILE` | Run an agent. |
| `yp leave` | Take this host out of the catalog now, until its agent is started again. Only for root and the agent's user. |
| `yp drain [-reason TEXT] [SERVICE...]` | Take this host's services out of use while they stay in the catalog: all of them, or those with these names or IDs. They are `drained` until `yp drain -undo [SERVICE...]`, also across restarts. Only for root and the agent's user. |
| `yp query [flags] [SERVICE]` | Print instances of a service, or of all. `-json` is for other programs. |
| `yp watch [flags] SERVICE` | Print them, and then each change. |
| `yp render [flags] TEMPLATE` | Print what a template would give, and write nothing. |
| `yp version` | Print the version. |

`query`, `watch` and `render` take the servers from an agent's config, given by
`-config` or `$YP_CONFIG`, or from `-server` and `-ca`. `-h` lists the other flags.

`leave` and `drain` find the agent running on the host by its socket, so they need no
config. If several agents run there, `-node` and, if two share a node name, `-dc` pick
one; `-config FILE` takes both from that agent's config instead.

`leave` and `drain` return once every server has the change, or say which could not be
told; the agent keeps trying those. A drained service keeps its place in the catalog,
and its checks go on: its health output says why it was drained and what the check
says, such as `drained: kernel update (check: passing)`. With `-undo` and no names,
every drain of the host ends; a service drained by name is undone by the same name.
If the agent cannot read what it kept in `state_dir`, it drains the whole host, as
that is safer than putting back in use what someone took out.

## HTTP API

All answers are JSON. `yp` never changes anything on a GET, and reads need no
certificate.

| | |
|---|---|
| `GET /v1/services` | Instances. Filters: `service`, `tag`, `node`, `dc`, `health`. |
| `GET /v1/prometheus` | Instances as targets for [Prometheus](prometheus.md). Filters as above, but `health` is `any` unless given. |
| `GET /v1/nodes` | Nodes with their services. Filter: `dc`. |
| `GET /v1/nodes/{dc}/{name}` | One node, or 404. |
| `GET /v1/dcs` | Datacenters that have nodes, and how well each peer is followed. |
| `GET /ready` | 200 if the server answers reads, else 503. |
| `GET /metrics` | Metrics, in the Prometheus format. |
| `GET /ui/` | Web pages. |
| `PUT`, `DELETE /v1/agent/node` | Used by agents. |
| `GET /v1/replica` | Used by servers of other datacenters. |

- `dc` is the server's own unless given; `any` means all.
- `health` is the worst to include: `passing` (the default for `services`), `warning`, `critical` or
  `any`. Only `any` (or `drained`) includes drained services.
- Reads get a 503 while a server is starting or stopping. Try another one.

```sh
curl 'https://yp1.dc1.example.net:8500/v1/services?service=web&health=any'
```

```json
{"index":1797714940073591,"instances":[{"node":"host1","dc":"dc1","address":"192.0.2.10",
 "service":{"name":"web","id":"web","port":8080,"tags":["prod"],"health":"passing"}}]}
```

An instance's `address` is the service's own if it has one, else the node's. Empty
fields are left out.

**Waiting for changes.** `services` and `nodes` answer with an `index`. Send it back as
`index=N`, with `wait=55s` (at most 5m), and the answer comes when the result is no
longer that one, or when the time is up. An index means something only on the server
that gave it. After moving to another server, start without one, and compare only for
equality. Adding `delta=1` to `services` allows an answer with just the changes;
[sending only changes](delta-watch.md) describes it.

## Metrics

`packaging/prometheus/alerts.yaml` has alerts to start from.

Servers and agents:

| | |
|---|---|
| `yp_certificate_valid_seconds` | Time until the certificate in use expires. Negative once it has. |
| `process_open_fds`, `process_max_fds` | Open files and their limit. A server needs one for each agent. |

Agents, if `metrics_listen` is set:

| | |
|---|---|
| `yp_agent_left` | 1 after `yp leave`: the agent runs, but its host is not in the catalog. |
| `yp_agent_server_up{server}` | 1 if the last push to this server worked. |
| `yp_agent_server_age_seconds{server}` | Time since one did. At the lease, the server drops the node. |
| `yp_agent_push_failures_total{server}` | Pushes that failed. |
| `yp_agent_service_health{service,id}` | What its check says: 0 for passing, 1 for warning, 2 for critical, also while it is drained. |
| `yp_agent_drained{service,id}` | 1 if `yp drain` took it out of use. |
| `yp_agent_drained_since_timestamp_seconds{service,id}` | When it was drained, for those that are. |
| `yp_agent_service_file_errors` | Service files that cannot be used as they are. |
| `yp_agent_template_ok{dest}` | 1 if the file is as its template now gives it. |
| `yp_agent_template_reload_pending{dest}` | 1 if the file changed and the reload has not worked since. |
| `yp_agent_template_writes_total{dest}` | Times the file was changed. |
| `yp_agent_template_failures_total{dest}` | Failed renders, checks and reloads. |

Servers:

| | |
|---|---|
| `yp_ready` | 1 if reads are answered. |
| `yp_catalog_nodes`, `yp_catalog_services`, `yp_catalog_dcs` | What the catalog holds, with copies of other datacenters. |
| `yp_catalog_index` | Goes up with each change. |
| `yp_dc_nodes{dc}` | Nodes of each datacenter: 0 if it has none. |
| `yp_peer_up{dc}` | 1 if a server there answers. |
| `yp_peer_age_seconds{dc}` | Time since one did. Over about a minute is a fault. |
| `yp_peer_dead{dc}` | 1 if its nodes were dropped after `peer_ttl`. |
| `yp_lease_expirations_total` | Nodes dropped because their agent went quiet. |
| `yp_sweeps_total` | Rounds of checking leases. |
| `yp_service_answers_total{kind}`, `yp_service_answer_bytes_total{kind}` | Answers to service queries: full, only the changes, or unchanged. |
