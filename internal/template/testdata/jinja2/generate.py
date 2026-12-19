#!/usr/bin/env python3
"""Renders the templates here with Python's Jinja2, the reference, into expected.json.

Run it in this directory after adding a template. Needs jinja2; last run with 3.1.6.
"""
import glob, json
import jinja2

data = json.load(open("data.json"))
env = jinja2.Environment(loader=jinja2.FileSystemLoader("."), undefined=jinja2.StrictUndefined,
                         trim_blocks=True, keep_trailing_newline=True)

def fail(message):
    raise RuntimeError(message)

out = {}
for name in sorted(glob.glob("*.j2")):
    try:
        out[name] = env.get_template(name).render(
            node=data["node"], env=data["env"], service=lambda s: data.get(s, []), fail=fail)
    except Exception:
        out[name] = None  # must fail
json.dump(out, open("expected.json", "w"), indent=1)
