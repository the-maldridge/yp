#!/bin/bash
cd "$(dirname "$0")"; . ./guarded.sh
for i in 1 2 3; do go fix-kill3-steady-$i b3 steady 8000 --kill 3 --down 5 -duration 90s -hold 40s; done
for i in 1 2 3; do go fix-kill1-health-$i b3 health 8000 --kill 1 --down 5; done
go fix-health b3 health 8000
echo ALL DONE
