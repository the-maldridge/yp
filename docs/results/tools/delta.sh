#!/bin/bash
# The runs that check deltas, most telling first. One watcher in 50 builds and checks its list.
cd "$(dirname "$0")"; . ./guarded.sh
D="-decode-every 50"
go delta-health-1 b3 health 8000 $D
go delta-churn-2-1 b3 churn 8000 -rate 2 -duration 120s $D
go delta-churn-1-1 b3 churn 8000 -rate 1 -duration 120s $D
go delta-churn-5 b3 churn 8000 -rate 5 -duration 90s $D
go delta-churn-10 b3 churn 8000 -rate 10 -duration 60s $D
for i in 1 2; do go delta-kill1-$i b3 health 8000 --kill 1 --down 10 $D; done
go delta-kill3 b3 steady 8000 --kill 3 --down 5 -duration 90s -hold 40s $D
go delta-death b3 death 8000 $D
go delta-steady b3 steady 8000 -duration 120s -hold 5s $D
go delta-churn-2-2 b3 churn 8000 -rate 2 -duration 120s $D
go delta-churn-1-2 b3 churn 8000 -rate 1 -duration 120s $D
go delta-churn-0.5 b3 churn 8000 -rate 0.5 -duration 120s $D
go delta-health-2 b3 health 8000 $D
go delta5-health b5 health 8000 $D
go delta5-churn-2 b5 churn 8000 -rate 2 -duration 120s $D
go delta5-churn-5 b5 churn 8000 -rate 5 -duration 90s $D
echo ALL DONE
