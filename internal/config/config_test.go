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
