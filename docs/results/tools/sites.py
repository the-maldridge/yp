#!/usr/bin/env python3
"""Two datacenters of three servers and 3500 agents each, with a slow link
between them that can be cut. The servers stay up from one run to the next.

usage: sites.py OUTDIR PEER_TTL RUN...      (RUN names are the keys of RUNS)

dc1: servers node1-3, agents on node7, node8, node11.
dc2: servers node4-6, agents on node9, node10, node12. The link is on node12.
Changes are made in dc2 unless a run says otherwise.
"""
import gzip, json, math, os, re, signal, subprocess, sys, threading, time, urllib.request

SSH = ["ssh", "-o", "BatchMode=yes", "-o", "LogLevel=ERROR", "-o", "VisualHostKey=no", "-o", "ServerAliveInterval=5"]
DIR, N = "svc-loadtest", 3500
ip = lambda n: f"192.168.32.{n+9}"
SERVERS = [("dc1", 1), ("dc1", 2), ("dc1", 3), ("dc2", 4), ("dc2", 5), ("dc2", 6)]
GENS = {"dc1": {7: 900, 8: 900, 11: 1700}, "dc2": {9: 900, 10: 900, 12: 1700}}
ANY = ["-watch-dc", "any", "-watch-total", str(2*N), "-decode-every", "10"]
LOCAL = ["-decode-every", "10"]
# scenario, hold, watch flags, extra flags, [(seconds after the failure, action)], site that injects
RUNS = {
 "steady":   ("steady", 2, ANY, ["-duration", "60s"], [], "dc2"),
 "health-1": ("health", 35, ANY, [], [], "dc2"),
 "health-2": ("health", 35, ANY, [], [], "dc2"),
 "health-3": ("health", 35, ANY, [], [], "dc1"),
 "death":    ("death", 50, ANY, [], [], "dc2"),
 "churn-1":  ("churn", 35, ANY, ["-duration", "30s", "-rate", "1"], [], "dc2"),
 "churn-5":  ("churn", 35, ANY, ["-duration", "30s", "-rate", "5"], [], "dc2"),
 "churn-10": ("churn", 35, ANY, ["-duration", "30s", "-rate", "10"], [], "dc2"),
 # The change is made while the link is down.
 "cut":      ("health", 60, ANY, [], [(-5, "cut"), (40, "up")], "dc2"),
 # A site's own results and heartbeats while the link is down and after.
 "cut-local": ("steady", 5, LOCAL, ["-duration", "60s"], [(0, "cut"), (45, "up")], "dc2"),
 "kill":     ("health", 70, ANY, [], [(0, "kill 3"), (20, "start 3")], "dc2"),
 # An upgrade of dc1 while the link is down.
 "rolling":  ("steady", 10, ANY, ["-duration", "150s"], [(0, "cut"), (5, "restart 0"), (45, "restart 1"), (85, "restart 2"), (130, "up")], "dc2"),
 # With a short ttl: the other site is dropped, and comes back.
 "ttl":      ("steady", 10, ANY, ["-duration", "120s"], [(0, "cut"), (80, "up")], "dc2"),
 "ttl-local": ("steady", 10, LOCAL, ["-duration", "110s"], [(0, "cut"), (80, "up")], "dc2"),
}

def sh(n, cmd): return subprocess.run(SSH + [f"node{n}", cmd], stdin=subprocess.DEVNULL, capture_output=True, text=True)
def par(fs):
    ts = [threading.Thread(target=f) for f in fs]; [t.start() for t in ts]; [t.join() for t in ts]

class Proc:
    """A remote process whose pid is known, so that exactly it can be signalled."""
    def __init__(s, node, cmd, path):
        s.node, s.lines, s.f = node, [], open(path, "a")
        s.p = subprocess.Popen(SSH + [f"node{node}", f"cd {DIR} && echo PID $$ && exec {cmd} 2>&1"], stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True)
        s.pid = int(s.p.stdout.readline().split()[1])
        s.t = threading.Thread(target=s.read, daemon=True); s.t.start()
    def read(s):
        for l in s.p.stdout: s.lines.append(l); s.f.write(l); s.f.flush()
    def has(s, w): return any(w in l for l in s.lines)
    def say(s, l): s.p.stdin.write(l + "\n"); s.p.stdin.flush()
    def kill(s, sig="TERM"):
        if s.p.poll() is None:
            sh(s.node, f"kill -{sig} {s.pid}")
            try: s.p.wait(10)
            except subprocess.TimeoutExpired: sh(s.node, f"kill -KILL {s.pid}"); s.p.wait(10)

def pct(v, q): return round(v[min(len(v)-1, int(q*len(v)))], 1)
def dist(v): v = sorted(v); return dict(n=len(v), p50=pct(v, .5), p99=pct(v, .99), max=round(v[-1], 1)) if v else None
def get(i, path, t=10): return urllib.request.urlopen(f"http://{ip(SERVERS[i][1])}:18501{path}", timeout=t).read().decode()

def main():
    out, ttl, runs = sys.argv[1], sys.argv[2], sys.argv[3:]
    os.makedirs(out, exist_ok=True)
    procs, sv = [], [None]*6
    say = lambda *a: print(time.strftime("%H:%M:%S"), *a, flush=True)
    def start(i):
        dc, n = SERVERS[i]; other, first = ("dc2", 4) if dc == "dc1" else ("dc1", 1)
        peers = ", ".join(f'"https://{ip(12)}:{29100+j}"' for j in range(first, first+3))
        cfg = (f"dc: {dc}\nlisten: {ip(n)}:18500\npublic_listen: {ip(n)}:18501\nstate_dir: {HOME}/{DIR}/state\npeer_ttl: {ttl}\n"
               f"tls: {{cert: ca/server.crt, key: ca/server.key, ca: ca/ca.pem}}\nidentity: {{strip_suffixes: [\"-mgmt\"]}}\n"
               f"peers: [{{dc: {other}, servers: [{peers}]}}]\n")
        subprocess.run(SSH + [f"node{n}", f"cat > {DIR}/s.yaml"], input=cfg, text=True, check=True)
        sv[i] = Proc(n, "./svc server -config s.yaml", f"{out}/server{i}.log"); procs.append(sv[i])
    HOME = sh(1, "echo $HOME").stdout.strip()
    try:
        par([lambda n=n: sh(n, f"rm -rf {DIR}/state") for _, n in SERVERS])
        wan = Proc(12, "./wan 40ms " + " ".join(f"{ip(12)}:{29100+n}={ip(n)}:18500" for _, n in SERVERS), f"{out}/wan.log"); procs.append(wan)
        hostp = {n: Proc(n, "python3 -I sample.py", f"{out}/host-node{n}.csv") for n in range(1, 13)}; procs += hostp.values()
        par([lambda i=i: start(i) for i in range(6)])
        time.sleep(2); assert all(s.p.poll() is None for s in sv), "a server failed to start"
        say("servers up, peer_ttl", ttl)
        tl = open(f"{out}/timeline.csv", "a"); alive = True
        def poll(i):
            while alive:
                t = time.time()
                try:
                    m = get(i, "/metrics", 3); d = dict(re.findall(r'svc_dc_nodes\{dc="(\w+)"\} (\d+)', m))
                    row = [d.get("dc1", 0), d.get("dc2", 0), re.search(r"svc_peer_up\{.*\} (\d)", m)[1], re.search(r"svc_ready (\d)", m)[1]]
                except Exception: row = ["", "", "", "down"]
                tl.write(f"{t:.2f},{i}," + ",".join(map(str, row)) + "\n"); tl.flush(); time.sleep(max(0, 1-(time.time()-t)))
        for i in range(6): threading.Thread(target=poll, args=(i,), daemon=True).start()
        def act(a):
            w, *r = a.split()
            if w in ("cut", "up"): wan.say(w)
            elif w == "kill": sv[int(r[0])].kill("KILL")
            elif w == "start": start(int(r[0]))
            elif w == "restart": sv[int(r[0])].kill(); start(int(r[0]))
        bad = 0
        for name in runs:
            try: ok = one(name, out, procs, wan, act, say)
            except Exception as e: say(name, "ERROR", repr(e)); ok = False; wan.say("up")
            bad += not ok
        alive = False
        say("DONE, failed runs:", bad)
        return bad
    finally:
        par([lambda p=p: p.kill() for p in procs])

def one(name, out, procs, wan, act, say):
    scen, hold, watch, extra, acts, site = RUNS[name]
    d = f"{out}/{name}"; os.makedirs(d, exist_ok=True)
    gens = []
    for dc, share in GENS.items():
        urls = ",".join(f"https://{ip(n)}:18500" for x, n in SERVERS if x == dc); first = dc == site
        for n, cnt in share.items():
            parts = math.ceil(cnt*3/3000)
            for j in range(parts):
                c = cnt//parts + (j < cnt % parts); px = f"{dc}n{n}p{j}x"
                g = Proc(n, f"./svcload -dc {dc} -urls {urls} -ca-cert ca/ca.pem -ca-key ca/ca.key -prefix {px} -agents {c} -total {N} -inject={'true' if first else 'false'} "
                    f"-at stdin -scenario {scen} -hold {hold}s -out {px}.json {' '.join(watch+extra)}", f"{d}/gen-{px}.out")
                g.name, g.dc = px, dc; gens.append(g); procs.append(g); first = False
    end = time.time() + 170
    while not all(g.has("READY") for g in gens):
        if any(g.p.poll() is not None for g in gens) or time.time() > end:
            par([g.kill for g in gens])
            raise RuntimeError("not ready: " + " | ".join(g.lines[-1].strip() for g in gens if g.lines and not g.has("READY")))
        time.sleep(.1)
    t0 = time.time() + 8
    for g in gens: g.say(str(int(t0*1e9)))
    say(name, "ready; failure at", time.strftime("%H:%M:%S", time.localtime(t0)))
    dur = float(extra[1][:-1]) if "-duration" in extra else 0
    todo = sorted(acts + [(0.0, "bytes"), (dur+hold-4, "compare")], key=lambda a: a[0])
    same, done = None, []
    for at, a in todo:
        time.sleep(max(0, t0+at-time.time()))
        done.append((round(time.time()-t0, 2), a))
        if a == "bytes": wan.say("bytes")
        elif a == "compare":
            cat = {}
            def grab(i):
                ns = json.loads(get(i, "/v1/nodes?dc=any", 20))["nodes"]
                for x in ns: x.pop("generation")
                cat[i] = ns
            par([lambda i=i: grab(i) for i in range(6)]); wan.say("bytes")
            same = len(cat) == 6 and all(cat[i] == cat[0] for i in cat) and len(cat[0])
        else: say("  ", a); act(a)
    for g in gens: g.p.wait(200); g.t.join(5)
    R = {}
    def fetch(g):
        r = sh(g.node, f"cat {DIR}/{g.name}.json && rm {DIR}/{g.name}.json")
        if r.returncode == 0: R[g.name] = json.loads(r.stdout); gzip.open(f"{d}/raw-{g.name}.json.gz", "wt").write(r.stdout)
    par([lambda g=g: fetch(g) for g in gens])
    S = dict(run=name, injected_in=site, t0=t0, actions=done, exit_codes=[g.p.returncode for g in gens], identical_catalogs=same)
    for dc in GENS:
        rs = [r for k, r in R.items() if k.startswith(dc)]
        cat = lambda k: [x for r in rs for x in (r.get(k) or [])]; low = [r["smallest_result"] for r in rs if r["smallest_result"] >= 0]
        s = cat("settle_ms") + cat("settle_decode_ms")
        S[dc] = dict(settle_ms=dist(s), not_settled=sum(r["settle_missing"]+r["settle_decode_missing"] for r in rs), wrong_lists=sum(r["wrong_lists"] for r in rs),
            churn_ms=dist(cat("churn_ms")), churn_unseen=sum(r["churn_missing"] for r in rs), smallest_result=min(low) if low else None,
            heartbeat_ms=dist(cat("heartbeat_ms")), heartbeat_errors=sum(r["heartbeat_errors"] for r in rs), watch_errors=sum(r["watch_errors"] for r in rs),
            expired=[rs[0]["expirations_before"], rs[0]["expirations_after"]] if rs else None)
    b = [int(l.split()[2]) for l in wan.lines if l.startswith("bytes")][-2:]
    S["link_bytes"] = b[1]-b[0]; S["link_seconds"] = dur+hold-4
    json.dump(S, open(f"{d}/summary.json", "w"), indent=1)
    say(name, "exit", S["exit_codes"], "catalogs identical:", same, "link bytes", S["link_bytes"])
    for dc in GENS: print("   ", dc, json.dumps(S[dc]), flush=True)
    return not any(S["exit_codes"]) and same == (2*N - (scen == "death"))

def stop(*_): raise KeyboardInterrupt
signal.signal(signal.SIGTERM, stop)  # still cleans up the nodes
if __name__ == "__main__": sys.exit(main())
