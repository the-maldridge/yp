#!/bin/bash
cd "$(dirname "$0")"; . ./guarded.sh
for i in 1 2 3; do go c-kill1-health-$i b3 health 8000 --kill 1 --down 5; done
for i in 1 2 3; do go c-kill3-steady-$i b3 steady 8000 --kill 3 --down 5 -duration 90s -hold 40s; done
for L in b3 b5; do go $L-8000-health-4 $L health 8000; go $L-8000-death-4 $L death 8000
  for r in 0.2 0.5 1 2; do go $L-8000-churn-$r-again $L churn 8000 -rate $r -duration 120s; done; done
echo ALL DONE
