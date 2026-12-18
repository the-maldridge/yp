package tlsid

import "testing"

func TestMatchStripsConfiguredSuffix(t *testing.T) {
	mgmt := Matcher{StripSuffixes: []string{"-mgmt"}}
	cases := []struct {
		name  string
		m     Matcher
		node  string
		names []string
		want  bool
	}{
		{"plain fqdn", Matcher{}, "host1.dc1.example.net", []string{"host1.dc1.example.net"}, true},
		{"short name from fqdn", Matcher{}, "host1", []string{"host1.dc1.example.net"}, true},
		{"mgmt stripped to short", mgmt, "host1", []string{"host1-mgmt.dc1.example.net"}, true},
		{"mgmt stripped to fqdn", mgmt, "host1.dc1.example.net", []string{"host1-mgmt.dc1.example.net"}, true},
		{"mgmt cert still names itself", mgmt, "host1-mgmt", []string{"host1-mgmt.dc1.example.net"}, true},
		{"case insensitive", mgmt, "Host1", []string{"HOST1-MGMT.dc1.example.net"}, true},
		{"trailing dot", mgmt, "host1", []string{"host1-mgmt.dc1.example.net."}, true},
		{"another host", mgmt, "host2", []string{"host1-mgmt.dc1.example.net"}, false},
		{"suffix not configured means no stripping", Matcher{}, "host1", []string{"host1-mgmt.dc1.example.net"}, false},
		{"only the host-atom is stripped", mgmt, "host1.dc1", []string{"host1.dc1-mgmt.example.net"}, false},
		{"suffix in the middle is kept", mgmt, "host1", []string{"host1-mgmt-old.dc1.example.net"}, false},
		{"suffix alone strips to nothing", mgmt, "", []string{"-mgmt.dc1.example.net"}, false},
		{"only one suffix removed", mgmt, "host1-mgmt", []string{"host1-mgmt-mgmt.example.net"}, true},
		{"any matching name suffices", mgmt, "host1", []string{"other.example.net", "host1-mgmt.example.net"}, true},
		{"wildcard never identifies a host", Matcher{}, "host1", []string{"*.example.net"}, false},
		{"empty node", Matcher{}, "", []string{"host1.example.net"}, false},
		{"no names", mgmt, "host1", nil, false},
		{"domain allowed", Matcher{AllowedDomains: []string{"dc1.example.net"}}, "host1", []string{"host1.dc1.example.net"}, true},
		{"subdomain allowed", Matcher{AllowedDomains: []string{"example.net"}}, "host1", []string{"host1.dc1.example.net"}, true},
		{"domain refused", Matcher{AllowedDomains: []string{"dc1.example.net"}}, "host1", []string{"host1.evil.net"}, false},
		{"lookalike domain refused", Matcher{AllowedDomains: []string{"example.net"}}, "host1", []string{"host1.notexample.net"}, false},
		{"several suffixes", Matcher{StripSuffixes: []string{"-ilo", "-mgmt"}}, "host1", []string{"host1-ilo.example.net"}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := c.m.Match(c.node, c.names); got != c.want {
				t.Fatalf("Match(%q, %v) = %v, want %v", c.node, c.names, got, c.want)
			}
		})
	}
}
