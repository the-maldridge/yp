"""Server CPU, wrong lists and kinds of answer for the runs matching a pattern."""
import json,glob,os,sys
for f in sorted(glob.glob(f'../res/{sys.argv[1]}/summary.json'),key=os.path.getmtime):
    s=json.load(open(f)); d=os.path.dirname(f); t0=s['t0']; ns=range(1,int(s['layout'][1])+1)
    x=s['flags']; dur=float(x[x.index('-duration')+1][:-1]) if '-duration' in x else 5
    cpus=[]; peak=[]
    for n in ns:
        r=[list(map(float,l.split(','))) for l in open(f'{d}/host-node{n}.csv') if l[0].isdigit() and l.count(',')==11]
        u=lambda a,b: round(100*(b[1]+b[2]-a[1]-a[2])/max(1,b[3]+b[4]-a[3]-a[4]))
        w=[a for a in r if t0<=a[0]<=t0+dur]; cpus.append(u(w[0],w[-1]))
        w=[a for a in r if t0+dur<=a[0]<=t0+dur+30]; peak.append(max(u(a,b) for a,b in zip(w,w[5:])))
    m=[]
    for i in range(len(ns)):
        m.append([int(l.split()[-1]) for l in open(f'{d}/server{i}.metrics') if l.startswith('svc_service_answers_total')])
    print(os.path.basename(d),'wrong',s.get('wrong_lists'),'| heartbeat p99 in fan-out',(s.get('heartbeat_fanout_ms')or{}).get('p99'),'| cpu in run',cpus,'in 30s after',peak,'| min free MB',min(s['hosts'][f'node{n}']['min_mem_avail_MB'] for n in ns),'| full,delta,unchanged',[sum(k) for k in zip(*m)])
