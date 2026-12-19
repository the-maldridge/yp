#!/bin/bash
# The nodes start with the old client deployed; ping.sh replaces it part way.
cd "$(dirname "$0")"; . ./guarded.sh
K="--kill 1 --down 10 --lead 1"
for i in 1 2; do go ping-before-kill1-$i b3 health 8000 $K; done
cp ../new/svc ../new/svcload ../stage/ && bash deploy.sh
for i in 1 2 3; do go ping-after-kill1-$i b3 health 8000 $K; done
go ping-after-health b3 health 8000
go ping-after-steady b3 steady 8000 -duration 175s -hold 5s
go ping-after-kill3 b3 steady 8000 --kill 3 --down 5 -duration 90s -hold 40s
go ping-after-churn-0.5 b3 churn 8000 -rate 0.5 -duration 120s
go ping-after-churn-1 b3 churn 8000 -rate 1 -duration 120s
echo ALL DONE
