# Prometheus

Prometheus can ask the svc servers what to scrape. New services and hosts are then
scraped without touching its config, each service as its own job.

`GET /v1/prometheus` gives the targets, in the form of Prometheus'
[HTTP service discovery](https://prometheus.io/docs/prometheus/latest/http_sd/).

## 1. Mark what to scrape

Not every service has metrics, so give a tag to those that do. `metrics` is only a
convention, which the config below asks for:

```yaml
# /etc/svc/services.d/web.yaml
name: web
port: 8080
tags: [metrics]
```

If the metrics are not at `http://ADDRESS:PORT/metrics`, say where with labels. All
are optional, and the values must be in quotes if they are numbers:

```yaml
name: db
port: 5432
tags: [metrics]
labels:
  metrics_port: "9187"
  metrics_path: /stats/metrics
  metrics_scheme: https
```

## 2. One job for each service, automatically

```yaml
scrape_configs:
- job_name: svc
  http_sd_configs:
  # Every server of the datacenter, so that any of them can be down.
  - url: https://svc1.dc1.example.net:8500/v1/prometheus?tag=metrics
    refresh_interval: 30s
    tls_config: {ca_file: /etc/prometheus/svc-ca.pem}
  - url: https://svc2.dc1.example.net:8500/v1/prometheus?tag=metrics
    refresh_interval: 30s
    tls_config: {ca_file: /etc/prometheus/svc-ca.pem}
  relabel_configs:
  # The service's name becomes the job.
  - source_labels: [__meta_svc_service]
    target_label: job
  - source_labels: [__meta_svc_node]
    target_label: node
  - source_labels: [__meta_svc_dc]
    target_label: dc
  # Where the metrics are, if the service has labels that say so.
  - source_labels: [__address__, __meta_svc_label_metrics_port]
    regex: (.+):\d+;(\d+)
    replacement: $1:$2
    target_label: __address__
  - source_labels: [__meta_svc_label_metrics_path]
    regex: (.+)
    target_label: __metrics_path__
  - source_labels: [__meta_svc_label_metrics_scheme]
    regex: (.+)
    target_label: __scheme__
```

Every metric now has `job="web"`, `job="db"` and so on, as if each service had a job of
its own, and a new service gets one within `refresh_interval`. Targets that several
servers name are scraped once.

What the services still share is the rest of the scrape config: the interval, the
timeout, any credentials, and the CA for services with `metrics_scheme: https`, which
is a `tls_config` beside `job_name`. Prometheus' own *Targets* page also lists them all under
`svc`, the `job_name`.

## 3. A scrape config of its own

A service that needs other settings gets its own entry, which asks for it by name:

```yaml
scrape_configs:
- job_name: db
  scrape_interval: 1m
  basic_auth: {username: prometheus, password_file: /etc/prometheus/db-password}
  http_sd_configs:
  - url: https://svc1.dc1.example.net:8500/v1/prometheus?service=db
    tls_config: {ca_file: /etc/prometheus/svc-ca.pem}
  - url: https://svc2.dc1.example.net:8500/v1/prometheus?service=db
    tls_config: {ca_file: /etc/prometheus/svc-ca.pem}
  relabel_configs:
  - source_labels: [__meta_svc_node]
    target_label: node
  - source_labels: [__meta_svc_dc]
    target_label: dc
  # Where the metrics are, if the service has labels that say so.
  - source_labels: [__address__, __meta_svc_label_metrics_port]
    regex: (.+):\d+;(\d+)
    replacement: $1:$2
    target_label: __address__
  - source_labels: [__meta_svc_label_metrics_path]
    regex: (.+)
    target_label: __metrics_path__
  - source_labels: [__meta_svc_label_metrics_scheme]
    regex: (.+)
    target_label: __scheme__
```

The job's name is `job_name`, so no rule is needed for it. Then keep the automatic job
from scraping the service too, with a rule at the top of its `relabel_configs`:

```yaml
  - source_labels: [__meta_svc_service]
    regex: db|other
    action: drop
```

To have only separate entries, leave out the automatic job and write one entry for each
service. A new service is then not scraped until you add it.

## svc itself

List the servers by hand. There are few of them, and discovery should not depend on
what it watches:

```yaml
scrape_configs:
- job_name: svc-server
  scheme: https
  tls_config: {ca_file: /etc/prometheus/svc-ca.pem}
  static_configs:
  - targets: [svc1.dc1.example.net:8500, svc2.dc1.example.net:8500]
```

Agents can be found like any other service. With `metrics_listen: ":8502"` in the
agent's config, put this on each host:

```yaml
# /etc/svc/services.d/svc-agent.yaml
name: svc-agent
port: 8502
tags: [metrics]
```

Those are the job names that the alerts in `packaging/prometheus/alerts.yaml` expect.

## Reference

The filters are those of `GET /v1/services`: `service`, `tag`, `node`, `dc` and
`health`. `dc` is the server's own unless given, and `dc=any` gives all. Unlike there,
`health` is `any` unless given, so that failing services are still scraped.

| Label | |
|---|---|
| `__meta_svc_service` | The service's name. |
| `__meta_svc_id` | Its id on the host. |
| `__meta_svc_node`, `__meta_svc_dc` | Where it runs. |
| `__meta_svc_health` | `passing`, `warning` or `critical`. |
| `__meta_svc_tags` | All tags, with a comma before and after each: `,metrics,prod,`. |
| `__meta_svc_label_NAME` | Each label. Characters other than letters, digits and `_` become `_`. |

Prometheus drops these after relabelling, so copy the ones you want to keep. A service
with neither a `port` nor a `metrics_port` label is left out. If the host has no
`address`, its node name is used.

## Good to know

- **A dead host disappears.** Once its lease runs out it is no longer a target, so
  `up == 0` holds only until then, 30s or so. The same goes for an agent that is
  stopped, so `SvcAgentDown` fires only if the agent runs but cannot be scraped.
  To notice missing hosts, compare with a number that you know:
  `count(up{job="web"}) < 3 or absent(up{job="web"})`.
- **If the servers are down,** or have just started, Prometheus keeps the targets it
  has.
- **If one server is down,** Prometheus keeps the targets it last had from that one.
  Hosts that go away meanwhile stay as targets that are down.
