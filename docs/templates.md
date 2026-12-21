# Writing config files from templates

Programs find services by reading files in their own format. The agent keeps such
files up to date: it renders Jinja2 templates with
[gonja](https://github.com/NikolaLohinski/gonja) v2, follows the services each one
uses, and runs a command when a file changes.

## Configuration

In the agent's config. Changes to this list need the agent to be restarted; edits
to a template itself are noticed within `rescan` (1m by default).

```yaml
templates:
- source: /etc/yp/templates/haproxy.cfg.j2
  dest: /etc/haproxy/haproxy.cfg
  mode: "0644"                          # default: as it is, or 0644 if new
  check: [haproxy, -c, -f, "{file}"]    # optional; run on the new file first
  reload: [systemctl, reload, haproxy]  # optional; run after a change
  min_interval: 5s                      # default
```

The agent needs permission to write in the destination's directory and to run the
commands. They are run directly, not by a shell.

`yp render -config /etc/yp/agent.yaml FILE` prints what a template would produce
now, without writing anything. Use it to try a template before deploying it.

## What a template can use

```jinja
backend web
{% for s in service("web", tag="prod") %}
    server {{ s.node }} {{ s.address }}:{{ s.service.port }} check
{% endfor %}
```

- `service(name, tag=, dc=, node=, health="passing")`: a list of instances in a
  stable order, in the form `yp query -json` prints. Fields that JSON leaves out
  when empty are always there: `tags` is `[]` and `labels` is `{}`.
  Without `dc` these are the instances of the agent's own datacenter;
  `dc="any"` gives those of all. To use other sites only when there is nothing
  here: `{% for s in service("web") or service("web", dc="any") %}`.
  `health` is the worst to include, so drained instances are left out unless it is
  `"any"`.
- `node`: this host's `name`, `dc` and `address`.
- `env`: the agent's environment.
- `fail(message)`: gives up and keeps the old file, for instance when a list is
  empty and an empty file would be worse than an old one.

Using an undefined value is an error, so a mistyped field cannot produce a file
that loads and does the wrong thing. Whitespace follows Ansible's defaults:
`trim_blocks` on, `lstrip_blocks` off, and the final newline is kept.

### Not allowed

- `include`, `import`, `from`, `extends` and `block`: a template is one file.
- Loops marked `recursive`.
- `{% call %}`: gonja loses `caller()` inside loops.
- `"..." % x`: gonja quietly gives `0`. Use `"..." | format(x)`.

### Other differences from Jinja2

- `tojson` puts no spaces after `,` and `:`.
- `2 ** 3` is `8.0`. Pipe it through `int`.
- `1 // 0` gives a meaningless number and not an error.
- `"..." % x` is refused only where the text is written out. If it is in a
  variable, the result is still `0`.

`internal/template/testdata/jinja2` has templates rendered by Python's Jinja2. A
test compares gonja with them, so that an upgrade shows what it changed.

## What happens on a change

1. Render. If the template uses a service not yet known, start following it and
   render again when it arrives. Names need no declaration and can be computed.
2. If the result is the same as the file, stop.
3. Write it to a hidden file beside the destination and run `check` on that. If it
   fails, the old file stays.
4. Rename it into place, then run `reload`. If that fails, it is tried again with
   pauses growing from 5s to 5m, and by the next agent if this one stops first.

The first change is acted on at once. Later ones wait until `min_interval` after
the last write, so that a burst causes few reloads.

If the servers cannot be reached, or a template fails, the files stay as they are
and the agent logs why.

## Protecting the agent

The agent's heartbeats keep the host in the catalog, and Go cannot recover from a
stack overflow or from running out of memory. So a mistake in a template must not
get that far:

- Nesting, including macros that call themselves, stops at 100 deep.
- A render stops after 10s, or 16 MiB of output. `range()` stops at 100,000.
- Templates are rendered one at a time, away from heartbeats and health checks.

Some templates can still kill the process: a namespace that contains itself, or
text doubled until memory runs out. So the agent notes which template it is about
to render. After one has killed the agent three times in a row it is set aside
until it is edited, and the host comes back without it. This relies on something
restarting the agent.

## Limits

- The destination cannot be a single file mounted into a container, since it is
  replaced by a rename.
- Hosts do not coordinate, so one change reloads a program on every host within
  about a second. A random delay can be added if that hurts.
- Every host follows each service its templates use. 8000 hosts following one
  service has been load-tested; following many each has not.
