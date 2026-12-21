package control

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
)

func TestParseUnix(t *testing.T) {
	in := `Num       RefCount Protocol Flags    Type St Inode Path
0000000000000000: 00000002 00000000 00010000 0001 01 101 @yp-agent/dc1/web1
0000000000000000: 00000003 00000000 00000000 0001 03 102 @yp-agent/dc1/web1
0000000000000000: 00000002 00000000 00010000 0001 01 103 @yp-agent/eu/west/db1
0000000000000000: 00000002 00000000 00010000 0001 01 104 /run/systemd/notify
0000000000000000: 00000002 00000000 00010000 0001 01 105 @yp-agent/nonode/
0000000000000000: 00000003 00000000 00000000 0001 03 106
0000000000000000: 00000002 00000000 00010000 0001 01 107 @yp-agent/dc2/app1
`
	got, err := parseUnix(strings.NewReader(in))
	if err != nil {
		t.Fatal(err)
	}
	want := []Agent{{"dc2", "app1"}, {"eu/west", "db1"}, {"dc1", "web1"}}
	if !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestChoose(t *testing.T) {
	two := []Agent{{"dc1", "a"}, {"dc2", "a"}, {"dc1", "b"}}
	for _, c := range []struct {
		running  []Agent
		dc, node string
		want     Agent
		err      string
	}{
		{nil, "", "", Agent{}, "no agent is running here"},
		{[]Agent{{"dc1", "a"}}, "", "", Agent{"dc1", "a"}, ""},
		{two, "", "", Agent{}, "3 agents are running here (a of dc1, a of dc2, b of dc1): pick one with -node"},
		{two, "", "b", Agent{"dc1", "b"}, ""},
		{two, "", "a", Agent{}, "2 agents"},
		{two, "dc2", "a", Agent{"dc2", "a"}, ""},
		{two, "dc2", "", Agent{"dc2", "a"}, ""},
		{two, "", "c", Agent{}, "no agent is running here for c of any dc, only for a of dc1, a of dc2, b of dc1"},
	} {
		got, err := Choose(c.running, c.dc, c.node)
		if c.err == "" && (err != nil || got != c.want) {
			t.Errorf("%v %q %q: got %v, %v", c.running, c.dc, c.node, got, err)
		}
		if c.err != "" && (err == nil || !strings.Contains(err.Error(), c.err)) {
			t.Errorf("%v %q %q: got %v, want an error with %q", c.running, c.dc, c.node, err, c.err)
		}
	}
}

func TestRunning(t *testing.T) {
	a := Agent{"dc1", fmt.Sprint("find-", os.Getpid())}
	l, err := Listen(a.DC, a.Node)
	if err != nil {
		t.Fatal(err)
	}
	got, err := Running()
	if err != nil || !slices.Contains(got, a) {
		t.Errorf("listening: %v, %v", got, err)
	}
	l.Close()
	got, err = Running()
	if err != nil || slices.Contains(got, a) {
		t.Errorf("closed: %v, %v", got, err)
	}
}
