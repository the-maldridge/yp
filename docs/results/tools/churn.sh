#!/bin/bash
# churn.sh LAYOUT: churn at rising rates, stopping if Nomad is disturbed.
cd "$(dirname "$0")"; L=$1
ups(){ bash nomad.sh | sort; }
bad(){ # unhealthy client, unreachable node, or a vector that restarted
  [ $(grep -c '"ok":true' $1) = 12 ] || return 0
  awk '{split($NF,a,"="); if ($1!="node12" && a[2]+0 < 600) exit 1}' $1 || return 0
  return 1; }
for r in 0.2 0.5 1 2; do
  d=../res/$L-8000-churn-$r; [ -s $d/summary.json ] && continue; echo "== $d"
  python3 run.py $L churn 8000 $d -rate $r -duration 120s & P=$!
  while kill -0 $P 2>/dev/null; do
    ups > /tmp/claude-1000/-home-maldridge-src-svc/eb942888-6a85-43d9-9a0b-d430b6fba37d/scratchpad/nomad.$$; { date; cat /tmp/claude-1000/-home-maldridge-src-svc/eb942888-6a85-43d9-9a0b-d430b6fba37d/scratchpad/nomad.$$; } >> ../res/nomad-$L.log
    if bad /tmp/claude-1000/-home-maldridge-src-svc/eb942888-6a85-43d9-9a0b-d430b6fba37d/scratchpad/nomad.$$; then echo "NOMAD DISTURBED during $d"; cat /tmp/claude-1000/-home-maldridge-src-svc/eb942888-6a85-43d9-9a0b-d430b6fba37d/scratchpad/nomad.$$; kill -TERM $P; wait $P; exit 1; fi
    sleep 10
  done
  wait $P || { echo "FAILED $d (continuing: failing to settle is a finding)"; [ -s $d/summary.json ] || exit 1; }
done
echo CHURN DONE
