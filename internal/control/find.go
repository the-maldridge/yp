package control

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
)

// Agent names an agent that is running on this host.
type Agent struct{ DC, Node string }

func (a Agent) String() string { return a.Node + " of " + a.DC }

// listening is __SO_ACCEPTCON, the flag of a socket that accepts connections.
const listening = 0x10000

// Running lists the agents running on this host, from the sockets that
// /proc/net/unix shows. It sees those of this network namespace, the same that
// Send reaches.
func Running() ([]Agent, error) {
	f, err := os.Open("/proc/net/unix")
	if err != nil {
		return nil, fmt.Errorf("cannot look for agents: %w", err)
	}
	defer f.Close()
	return parseUnix(f)
}

// parseUnix reads lines such as
//
//	0000000000000000: 00000002 00000000 00010000 0001 01 12345 @yp-agent/dc1/node1
//
// and keeps the listening sockets of agents.
func parseUnix(r io.Reader) ([]Agent, error) {
	seen := map[Agent]bool{}
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) != 8 {
			continue // the heading, or a socket without a name
		}
		flags, err := strconv.ParseUint(f[3], 16, 32)
		if err != nil || flags&listening == 0 {
			continue
		}
		rest, ok := strings.CutPrefix(f[7], "@"+prefix)
		if !ok {
			continue
		}
		// A node is a host name, so the last slash ends the DC.
		i := strings.LastIndex(rest, "/")
		if i <= 0 || i == len(rest)-1 {
			continue
		}
		seen[Agent{DC: rest[:i], Node: rest[i+1:]}] = true
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("cannot look for agents: %w", err)
	}
	out := make([]Agent, 0, len(seen))
	for a := range seen {
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Node != out[j].Node {
			return out[i].Node < out[j].Node
		}
		return out[i].DC < out[j].DC
	})
	return out, nil
}

// Choose picks the one agent of running with this node and DC; empty ones
// match any.
func Choose(running []Agent, dc, node string) (Agent, error) {
	var match []Agent
	for _, a := range running {
		if (dc == "" || a.DC == dc) && (node == "" || a.Node == node) {
			match = append(match, a)
		}
	}
	switch {
	case len(match) == 1:
		return match[0], nil
	case len(match) > 1:
		return Agent{}, fmt.Errorf("%d agents are running here (%s): pick one with -node, and -dc if two share a node name", len(match), list(match))
	case len(running) == 0:
		return Agent{}, fmt.Errorf("no agent is running here")
	default:
		want := Agent{DC: dc, Node: node}
		if dc == "" {
			want.DC = "any dc"
		}
		if node == "" {
			want.Node = "any node"
		}
		return Agent{}, fmt.Errorf("no agent is running here for %s, only for %s", want, list(running))
	}
}

func list(as []Agent) string {
	s := make([]string, len(as))
	for i, a := range as {
		s[i] = a.String()
	}
	return strings.Join(s, ", ")
}
