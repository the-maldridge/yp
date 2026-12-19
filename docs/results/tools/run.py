#!/usr/bin/env python3
"""Run one svcload scenario over the lab and collect everything it produced.

usage: run.py LAYOUT SCENARIO AGENTS OUTDIR [--kill N --down SECONDS] [svcload flags]
LAYOUT: a  three servers and one generator on node12, one CPU socket each
        b3 servers node1-3, generators node4-12
        b5 servers node1-5, generators node6-12
--kill N kills the first N servers at the instant of the failure and starts
them again --down seconds later; --lead makes that earlier by so many seconds. Stops only processes it started.
"""
import gzip, json, math, os, re, signal, subprocess, sys, threading, time

SSH = ["ssh", "-o", "BatchMode=yes", "-o", "LogLevel=ERROR", "-o", "VisualHostKey=no", "-o", "ServerAliveInterval=5"]
DIR = "svc-loadtest"
ip = lambda n: f"192.168.32.{n+9}"

def sh(n, cmd, **kw):
    return subprocess.run(SSH + [f"node{n}", cmd], stdin=subprocess.DEVNULL, capture_output=True, text=True, **kw)

class Proc:
    """A remote process whose pid is known, so that exactly it can be signalled."""
    def __init__(s, node, cmd, path, env=""):
        s.node, s.lines, s.f = node, [], open(path, "a")
        s.p = subprocess.Popen(SSH + [f"node{node}", f"cd {DIR} && echo PID $$ && exec {env} {cmd} 2>&1"],
                               stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True)
        s.pid = int(s.p.stdout.readline().split()[1])
        s.t = threading.Thread(target=s.read, daemon=True); s.t.start()
    def read(s):
        for l in s.p.stdout:
            s.lines.append(l); s.f.write(l); s.f.flush()
    def has(s, w): return any(w in l for l in s.lines)
    def kill(s, sig="TERM"):
        if s.p.poll() is None:
            sh(s.node, f"kill -{sig} {s.pid}")
            try: s.p.wait(10)
            except subprocess.TimeoutExpired: sh(s.node, f"kill -KILL {s.pid}"); s.p.wait(10)

def expired_in(log): return sorted(re.findall(r"lease expired node=(\S+)", open(log).read()))

def pct(v, q): v = sorted(v); return round(v[min(len(v)-1, int(q*len(v)))], 1) if v else None
def dist(v): return dict(n=len(v), p50=pct(v, .5), p90=pct(v, .9), p99=pct(v, .99), max=round(max(v), 1)) if v else None

def main():
    a = sys.argv[1:]
    def opt(name, d):
        if name in a:
            i = a.index(name); v = a[i+1]; del a[i:i+2]; return float(v)
        return d
    kill, down, lead = int(opt("--kill", 0)), opt("--down", 5), opt("--lead", 0)
    layout, scen, total, out, extra = a[0], a[1], int(a[2]), a[3], a[4:]
    os.makedirs(out, exist_ok=True)
    for f in os.listdir(out): os.remove(os.path.join(out, f))
    if layout == "a":
        servers = [(12, "127.0.0.1", 18500+10*i) for i in range(3)]; share = {12: total}
    else:
        k = int(layout[1]); servers = [(n, ip(n), 18500) for n in range(1, k+1)]
        base = {3: {**{n: 900 for n in range(4, 11)}, 11: 850, 12: 850},
                5: {**{n: 1140 for n in range(6, 11)}, 11: 1150, 12: 1150}}[k]
        share = {n: v*total//8000 for n, v in base.items()}
        share[11] += total - sum(share.values())
    evens, odds = ",".join(map(str, range(0, 24, 2))), ",".join(map(str, range(1, 24, 2)))
    hosts = sorted({s[0] for s in servers} | set(share))
    procs, summary = [], dict(layout=layout, scenario=scen, agents=total, flags=extra, kill=kill)
    def start_server(i):
        n, addr, port = servers[i]
        cfg = (f"dc: dc1\nlisten: {addr}:{port}\npublic_listen: {addr}:{port+1}\n"
               f"tls: {{cert: ca/server.crt, key: ca/server.key, ca: ca/ca.pem}}\nidentity: {{strip_suffixes: [\"-mgmt\"]}}\n")
        subprocess.run(SSH + [f"node{n}", f"cat > {DIR}/s{i}.yaml"], input=cfg, text=True, check=True)
        p = Proc(n, (f"taskset -c {evens} " if layout == "a" else "") + f"./svc server -config s{i}.yaml", f"{out}/server{i}.log")
        procs.append(p); return p
    try:
        for n in hosts: procs.append(Proc(n, "python3 -I sample.py", f"{out}/host-node{n}.csv"))
        sv = [start_server(i) for i in range(len(servers))]
        time.sleep(1)
        assert all(s.p.poll() is None for s in sv), "a server failed to start"
        urls = ",".join(f"https://{ad}:{p}" for _, ad, p in servers)
        gens, first = [], True
        for n, cnt in share.items():
            # 4096 descriptors a process except on node12, with room to spare.
            parts = 1 if layout == "a" else math.ceil(cnt*len(servers)/3000)
            for j in range(parts):
                c = cnt//parts + (j < cnt % parts); name = f"n{n}p{j}x"
                g = Proc(n, (f"taskset -c {odds} " if layout == "a" else "") +
                    f"./svcload -urls {urls} -ca-cert ca/ca.pem -ca-key ca/ca.key -prefix {name} -agents {c} -total {total} "
                    f"-inject={'true' if first else 'false'} -at stdin -scenario {scen} -out {name}.json {' '.join(extra)}", f"{out}/gen-{name}.out")
                g.name = name; gens.append(g); procs.append(g); first = False
        end = time.time() + 200
        while not all(g.has("READY") for g in gens):
            if any(g.p.poll() is not None for g in gens) or time.time() > end:
                raise RuntimeError("generators not ready: " + " | ".join(g.lines[-1].strip() for g in gens if g.lines and not g.has("READY")))
            time.sleep(.1)
        t0 = time.time() + 3; summary["t0"] = t0
        for g in gens: g.p.stdin.write(f"{int(t0*1e9)}\n"); g.p.stdin.flush()
        if kill:
            time.sleep(max(0, t0 - lead - time.time()))
            ts = [threading.Thread(target=s.kill, args=("KILL",)) for s in sv[:kill]]
            [t.start() for t in ts]; [t.join() for t in ts]
            summary["killed_after_s"] = round(time.time()-t0, 2)
            time.sleep(max(0, t0 - lead + down - time.time()))
            ts = [threading.Thread(target=start_server, args=(i,)) for i in range(kill)]
            [t.start() for t in ts]; [t.join() for t in ts]
            summary["restarted_after_s"] = round(time.time()-t0, 2)
        for g in gens: g.p.wait(900); g.t.join(5)
        t1 = time.time(); summary["t1"] = t1
        summary["exit_codes"] = [g.p.returncode for g in gens]
        for i, (n, ad, p) in enumerate(servers):
            open(f"{out}/server{i}.metrics", "w").write(subprocess.run(["curl", "-s", "-m5", f"http://{ad}:{p+1}/metrics"], capture_output=True, text=True).stdout if layout != "a" else sh(n, f"python3 -I -c \"import urllib.request as u;print(u.urlopen('http://{ad}:{p+1}/metrics').read().decode())\"").stdout)
        expired = {}
        for i in range(len(servers)):
            expired[i] = expired_in(f"{out}/server{i}.log")
        summary["only_injected_expired"] = all(v == ([f"dc1/{gens[0].name}00000"] if scen == "death" else []) for v in expired.values())
    finally:
        ts = [threading.Thread(target=p.kill) for p in procs]; [t.start() for t in ts]; [t.join() for t in ts]
    R = []
    for g in gens:
        r = sh(g.node, f"cat {DIR}/{g.name}.json && rm {DIR}/{g.name}.json")
        if r.returncode == 0: R.append(json.loads(r.stdout)); gzip.open(f"{out}/raw-{g.name}.json.gz", "wt").write(r.stdout)
    cat = lambda k: [x for r in R for x in (r.get(k) or [])]
    low = [r["smallest_result"] for r in R if r["smallest_result"] >= 0]
    summary.update(processes=len(R), settle_ms=dist(cat("settle_ms")), settle_missing=sum(r["settle_missing"] for r in R),
        decode_ms=dist(cat("settle_decode_ms")), decode_missing=sum(r["settle_decode_missing"] for r in R), wrong_lists=sum(r.get("wrong_lists", 0) for r in R),
        churn_ms=dist(cat("churn_ms")), churn_missing=sum(r["churn_missing"] for r in R), smallest_result=min(low) if low else None,
        heartbeat_ok=sum(r["heartbeat_ok"] for r in R), heartbeat_errors=sum(r["heartbeat_errors"] for r in R),
        heartbeat_ms=dist(cat("heartbeat_ms")), watch_errors=sum(r["watch_errors"] for r in R),
        expired={i: (v if len(v) <= 5 else v[:5] + [f"... {len(v)} in all"]) for i, v in expired.items()})
    # Heartbeats in flight while results were being fanned out, which the quiet
    # hold that follows would otherwise dilute.
    st = cat("settle_ms") + cat("settle_decode_ms")
    lo, hi = (0, float(extra[extra.index("-duration")+1].rstrip("s"))*1000) if scen == "churn" else (min(st, default=0), max(st, default=0))
    if kill: lo = 0
    summary["fanout_window_ms"] = [round(lo), round(hi)]
    summary["heartbeat_fanout_ms"] = dist([d for d, at in zip(cat("heartbeat_ms"), cat("heartbeat_start_ms")) if at <= hi and at+d >= lo])
    summary["handshake_ms"] = dist(cat("handshake_ms"))
    H = {}
    for n in hosts:
        rows = [list(map(float, l.split(","))) for l in open(f"{out}/host-node{n}.csv") if l[0].isdigit() and l.count(",") == 11]
        rows = [r for r in rows if t0-1 <= r[0] <= t1]
        d = [(y[0]-x[0], *(q-p for p, q in zip(x[1:], y[1:]))) for x, y in zip(rows, rows[1:])]
        cpu = lambda b, t: round(100*max(x[b]/max(1, x[t]) for x in d))
        H[f"node{n}"] = dict(peak_cpu_pct=[cpu(1, 3), cpu(2, 4)], peak_rx_MBps=round(max(x[5]/x[0] for x in d)/1e6, 1),
            peak_tx_MBps=round(max(x[6]/x[0] for x in d)/1e6, 1), tx_MB=round(sum(x[6] for x in d)/1e6), rx_MB=round(sum(x[5] for x in d)/1e6),
            rx_drop=sum(x[7] for x in d), listen_drops=sum(x[8] for x in d), retrans=sum(x[9] for x in d), min_mem_avail_MB=min(r[10] for r in rows))
    summary["hosts"] = H
    json.dump(summary, open(f"{out}/summary.json", "w"), indent=1)
    show = {k: v for k, v in summary.items() if k not in ("hosts", "t0", "t1")}
    print(json.dumps(show)); 
    for h, v in H.items(): print("  ", h, json.dumps(v))
    return 0 if not any(summary["exit_codes"]) else 1
def stop(*_): raise KeyboardInterrupt
signal.signal(signal.SIGTERM, stop)  # still cleans up the nodes
sys.exit(main())
