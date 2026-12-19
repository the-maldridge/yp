#!/bin/bash
# batch.sh LAYOUT SIZE...: steady, health x3, death x3 and sampled decoding at each size.
# Skips runs that already have a summary; stops at the first run that fails.
cd "$(dirname "$0")"; L=$1; shift
go(){ d=../res/$L-$1; shift; [ -s $d/summary.json ] && return; echo "== $d"; python3 run.py $L $1 $2 $d "${@:3}" || { echo "FAILED $d"; exit 1; }; sleep 2; }
for n in "$@"; do
  for i in 1 2 3; do go $n-health-$i health $n; done
  for i in 1 2 3; do go $n-death-$i death $n; done
  go $n-decode health $n -decode-every 100
  go $n-steady steady $n -duration 175s -hold 5s
done
echo BATCH DONE
