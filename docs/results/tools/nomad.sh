#!/bin/bash
# Nomad client health and last heartbeat age, as each local agent reports it, plus the vector container's uptime.
for n in $(seq 12); do (ssh -o BatchMode=yes -o LogLevel=ERROR -o VisualHostKey=no node$n 'echo "'node$n' $(python3 -I -c "
import urllib.request as u
try: print(u.urlopen(\"http://127.0.0.1:4646/v1/agent/health\",timeout=5).read().decode())
except Exception as e: print(e)") vector_up_s=$(ps -C vector -o etimes= | xargs)"' </dev/null) & done; wait
