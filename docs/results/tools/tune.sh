#!/bin/bash
# Reply limit of 4s (deployed) against 6s: a server killed during a fan-out, and overload.
cd "$(dirname "$0")"; . ./guarded.sh
for i in 1 2; do go tune4-kill1-$i b3 health 8000 --kill 1 --down 10; done
go tune4-churn-1 b3 churn 8000 -rate 1 -duration 120s
cp ../p6/svc ../p6/svcload ../stage/ && bash deploy.sh
for i in 1 2; do go tune6-kill1-$i b3 health 8000 --kill 1 --down 10; done
for i in 1 2; do go tune6-churn-1-$i b3 churn 8000 -rate 1 -duration 120s; done
echo ALL DONE
