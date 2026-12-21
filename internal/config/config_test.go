package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestServerWarmup(t *testing.T) {
	for _, tc := range []struct {
		yaml string
		want time.Duration
		bad  bool
	}{
		{"dc: dc1", 30 * time.Second, false},
		{"dc: dc1\ndefault_lease: 45s", 45 * time.Second, false},
		{"dc: dc1\nwarmup: 2m", 2 * time.Minute, false},
		{"dc: dc1\nwarmup: 0s", 0, false},
		{"dc: dc1\nwarmup: -1s", 0, true},
	} {
		p := filepath.Join(t.TempDir(), "s.yaml")
		if err := os.WriteFile(p, []byte(tc.yaml), 0o600); err != nil {
			t.Fatal(err)
		}
		c, err := LoadServer(p)
		if tc.bad {
			if err == nil {
				t.Errorf("%q: want an error", tc.yaml)
			}
			continue
		}
		if err != nil || time.Duration(*c.Warmup) != tc.want {
			t.Errorf("%q: %+v %v", tc.yaml, c, err)
		}
	}
}

func TestTemplateRules(t *testing.T) {
	for body, ok := range map[string]bool{
		"{source: /a, dest: /b}": true,
		`{source: /a, dest: /b, mode: "0640", check: [x, "-f{file}"], reload: [y], min_interval: 1m}`: true,
		"{source: a, dest: /b}": false,
		"{source: /a}":          false,
		"{source: /a, dest: /b}, {source: /c, dest: /x/../b}": false,
		`{source: /a, dest: /b, mode: rw}`:                    false,
		`{source: /a, dest: /b, mode: "7777"}`:                false,
		"{source: /a, dest: /b, check: [x]}":                  false,
		"{source: /a, dest: /b, min_interval: -1s}":           false,
	} {
		path := filepath.Join(t.TempDir(), "agent.yaml")
		os.WriteFile(path, []byte("dc: dc1\nservices_dir: /s\nservers: [http://x]\ntemplates: ["+body+"]\n"), 0o600)
		c, err := LoadAgent(path)
		if (err == nil) != ok {
			t.Errorf("%s: %v", body, err)
		}
		if err == nil && c.Templates[0].MinInterval == 0 {
			t.Errorf("%s: no default interval", body)
		}
	}
}

func TestPeerRules(t *testing.T) {
	const dc2 = "{dc: dc2, servers: [http://x:1]}"
	for body, ok := range map[string]bool{
		"dc: dc1": true,
		"dc: any": false,
		"dc: dc1\nstate_dir: /s\npeer_ttl: 10m\npeers: [" + dc2 + "]":                  true,
		"dc: dc1\nstate_dir: /s\npeers: [{dc: dc2, ca: /ca, servers: [https://x:1/]}]": true,
		"dc: dc1\nstate_dir: /s\npeer_ttl: -1s\npeers: [" + dc2 + "]":                  false,
		"dc: dc1\npeers: [" + dc2 + "]":                                                false,
		"dc: dc2\nstate_dir: /s\npeers: [" + dc2 + "]":                                 false,
		"dc: dc1\nstate_dir: /s\npeers: [" + dc2 + ", " + dc2 + "]":                    false,
		"dc: dc1\nstate_dir: /s\npeers: [{dc: any, servers: [http://x]}]":              false,
		"dc: dc1\nstate_dir: /s\npeers: [{dc: dc2}]":                                   false,
		"dc: dc1\nstate_dir: /s\npeers: [{dc: dc2, servers: [x:1]}]":                   false,
		"dc: dc1\nstate_dir: /s\npeers: [{dc: dc2, servers: [https://x:1]}]":           false,
	} {
		path := filepath.Join(t.TempDir(), "server.yaml")
		os.WriteFile(path, []byte(body+"\n"), 0o600)
		c, err := LoadServer(path)
		if (err == nil) != ok {
			t.Errorf("%s: %v", body, err)
		}
		if err == nil && c.PeerTTL == 0 {
			t.Errorf("%s: no default ttl", body)
		}
	}
}

func TestAgentServerListedTwice(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent.yaml")
	if err := os.WriteFile(path, []byte("dc: dc1\nservices_dir: /s\nservers: [\"http://a\", \"http://b\", \"http://a\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadAgent(path); err == nil || !strings.Contains(err.Error(), "listed twice") {
		t.Fatalf("got %v", err)
	}
}

func TestRestartGrace(t *testing.T) {
	for _, c := range []struct {
		yaml string
		want time.Duration // negative for an error
	}{
		{"", 10 * time.Second},
		{"lease: 4s\n", 4 * time.Second},
		{"restart_grace: 0s\n", 0},
		{"restart_grace: 20s\n", 20 * time.Second},
		{"restart_grace: 31s\n", -1},
		{"restart_grace: -1s\n", -1},
	} {
		path := filepath.Join(t.TempDir(), "agent.yaml")
		if err := os.WriteFile(path, []byte("dc: dc1\nservices_dir: /s\nservers: [\"http://a\"]\n"+c.yaml), 0o600); err != nil {
			t.Fatal(err)
		}
		a, err := LoadAgent(path)
		if (err != nil) != (c.want < 0) {
			t.Errorf("%q: %v", c.yaml, err)
		} else if err == nil && time.Duration(*a.RestartGrace) != c.want {
			t.Errorf("%q: got %v", c.yaml, time.Duration(*a.RestartGrace))
		}
	}
}

func TestAgentStateDir(t *testing.T) {
	for yaml, want := range map[string]string{
		"":                      "/var/lib/yp-agent",
		"state_dir: /srv/yp\n":  "/srv/yp",
		"state_dir: relative\n": "",
		"state_dir: ./srv/yp\n": "",
	} {
		path := filepath.Join(t.TempDir(), "agent.yaml")
		os.WriteFile(path, []byte("dc: dc1\nservices_dir: /s\nservers: [http://x]\n"+yaml), 0o600)
		c, err := LoadAgent(path)
		if (err == nil) != (want != "") || (err == nil && c.StateDir != want) {
			t.Errorf("%q: %v %+v", yaml, err, c)
		}
	}
}
