# go NAME run.py-args...: one run, ended early if Nomad is disturbed.
ups(){ bash nomad.sh | sort; }
bad(){ [ $(grep -c '"ok":true' $1) = 12 ] || return 0
  awk '{split($NF,a,"="); if ($1!="node12" && a[2]+0 < 600) exit 1}' $1 || return 0; return 1; }
go(){ local d=../res/$1 T=../nomad.$$; [ -s $d/summary.json ] && return; echo "== $d"
  python3 run.py $2 $3 $4 $d "${@:5}" & local P=$!
  while kill -0 $P 2>/dev/null; do
    ups > $T; { date; cat $T; } >> ../res/nomad-c.log
    if bad $T; then echo "NOMAD DISTURBED during $d"; cat $T; kill -TERM $P; wait $P; exit 1; fi
    sleep 10
  done
  wait $P || { echo "FAILED $d"; [ -s $d/summary.json ] || exit 1; }; }
