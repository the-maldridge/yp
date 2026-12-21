# Installing yp

`yp` is one static binary that is both the server and the agent. Run three or so
servers in each datacenter, and an agent on every host.

## From an archive

On every machine:

```sh
install -m 0755 yp /usr/local/bin/yp
install -d /etc/yp /etc/yp/services.d
install -d -m 0750 /etc/yp/tls
```

Then copy `config/server.yaml` or `config/agent.yaml` to `/etc/yp/` and edit it.

Servers run as the user `yp`, which must be able to read the key:

```sh
useradd --system --no-create-home --shell /usr/sbin/nologin yp
chgrp -R yp /etc/yp/tls && chmod 0640 /etc/yp/tls/server.key
```

Agents run as root, so that they can write config files from templates and reload
programs.

**systemd:** copy the unit from `systemd/` to `/etc/systemd/system/`, then
`systemctl enable --now yp-server` (or `yp-agent`). Instead of `useradd`, the user
can be made with
`install -D -m 0644 systemd/yp.sysusers.conf /etc/sysusers.d/yp.conf && systemd-sysusers`.

**runit:** copy the directory from `runit/` to `/etc/sv/`, then link it into
`/var/service/`. Logging uses `vlogger`, as on Void Linux.

Check a server with `curl --cacert ca.crt https://HOST:8500/ready`. It answers 503
for the first 30s, until every agent has had time to register. Its web pages are at
`/ui/`.

## Monitoring

Servers have `/metrics` on both their ports, and agents on `metrics_listen`.
`prometheus/alerts.yaml` has alert rules to start from. They expect the scrape jobs to
be called `yp-server` and `yp-agent`. `docs/prometheus.md` shows how to set those up,
and how to have Prometheus find everything else through `yp`.

## Certificates

Both sides need a certificate, and issuing and renewing them is up to you. Files are
read again within 30s of changing.

- A server's must be valid for the names that agents and peers use to reach it.
- An agent's must have the node's name as a DNS name, alone or with a domain. It is
  used as a client certificate.

## In a container

The image is `FROM scratch`: it holds the binary and nothing else, and runs as user
65532, which must be able to read the key.

```sh
docker run -d --name yp --restart always --stop-timeout 10 \
  --ulimit nofile=65536 -p 8500:8500 \
  -v /etc/yp:/etc/yp:ro -v yp-state:/var/lib/yp \
  ghcr.io/the-maldridge/yp:VERSION
```

It suits servers. An agent works in it only for `tcp` and `http` checks and for
templates without `check` or `reload`, because there is no other program in the image
to run. It also needs `--network host`, and `node` set or `--uts host`.

## File limit

A server holds one connection for each agent in its datacenter. The service files
raise the limit to 65536; elsewhere, set it above the number of agents.

## Upgrading

Replace the binary and restart. Restart servers one at a time, each once the last one
answers `/ready`. Agents can be restarted in any order, or all together: servers keep a
host for 10s after its agent stops (`restart_grace`).

## Rebooting a host

```sh
yp leave
```

This takes the host out of the catalog at once. Give programs a few seconds to hear of it
before stopping anything. The host is back once its agent has started again, which also
means that `yp leave` can be undone by restarting the agent.

## Working on a host that stays up

```sh
yp drain -reason "disk swap"
yp drain -undo
```

This takes the host's services out of use but keeps them in the catalog. Name services
to drain only those. A drain lasts until it is undone, also across reboots: the agent
keeps it in `/var/lib/yp-agent`.
