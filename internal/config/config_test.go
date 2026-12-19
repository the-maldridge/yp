package config

import (
	"os"
	"path/filepath"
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
