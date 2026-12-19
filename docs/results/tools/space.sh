#!/bin/bash
# The delta runs again, with bursts of changes combined.
cd "$(dirname "$0")"; . ./guarded.sh
D="-decode-every 50"
go space-churn-2-1 b3 churn 8000 -rate 2 -duration 120s $D
go space-churn-10 b3 churn 8000 -rate 10 -duration 60s $D
go space-health-1 b3 health 8000 $D
go space-churn-5 b3 churn 8000 -rate 5 -duration 90s $D
go space-churn-1 b3 churn 8000 -rate 1 -duration 120s $D
go space-churn-0.5 b3 churn 8000 -rate 0.5 -duration 120s $D
for i in 1 2; do go space-kill1-$i b3 health 8000 --kill 1 --down 10 $D; done
go space-kill3 b3 steady 8000 --kill 3 --down 5 -duration 90s -hold 40s $D
go space-death b3 death 8000 $D
go space-churn-2-2 b3 churn 8000 -rate 2 -duration 120s $D
go space-churn-10-2 b3 churn 8000 -rate 10 -duration 60s $D
go space-health-2 b3 health 8000 $D
go space5-churn-5 b5 churn 8000 -rate 5 -duration 90s $D
echo ALL DONE
