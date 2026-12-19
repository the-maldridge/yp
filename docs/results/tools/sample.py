"""Print one CSV line of host counters a second: cumulative, for differencing."""
import sys, time
def rd(p):
    with open(p) as f: return f.read()
print("t,busy_even,busy_odd,total_even,total_odd,rx,tx,rx_drop,listen_drops,retrans,mem_avail_mb,softirq", flush=True)
while True:
    b=[0,0]; tot=[0,0]; si=0
    for l in rd("/proc/stat").splitlines():
        if l.startswith("cpu") and l[3].isdigit():
            f=l.split(); n=int(f[0][3:])&1; v=list(map(int,f[1:9]))
            b[n]+=sum(v)-v[3]-v[4]; tot[n]+=sum(v); si+=v[6]
    for l in rd("/proc/net/dev").splitlines():
        if l.strip().startswith("eno1:"): nd=l.split(":")[1].split()
    ns=rd("/proc/net/netstat").splitlines(); d=dict(zip(ns[0].split(),ns[1].split()))
    sn=[l.split() for l in rd("/proc/net/snmp").splitlines() if l.startswith("Tcp:")]; tc=dict(zip(*sn))
    mem=[l for l in rd("/proc/meminfo").splitlines() if l.startswith("MemAvail")][0].split()[1]
    print(f"{time.time():.3f},{b[0]},{b[1]},{tot[0]},{tot[1]},{nd[0]},{nd[8]},{nd[3]},{d['ListenDrops']},{tc['RetransSegs']},{int(mem)//1024},{si}", flush=True)
    time.sleep(1 - time.time()%1)
