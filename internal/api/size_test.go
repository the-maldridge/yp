package api

import (
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/the-maldridge/yp/internal/model"
)

// TestResponseSizeAtScale reports the size of the response a watcher of a
// service that runs on every node of a large DC receives for each change.
// It is informational: the number drives the wire-cost estimate for
// fleet-wide fan-out.
func TestResponseSizeAtScale(t *testing.T) {
	const n = 8000
	inst := make([]model.Instance, n)
	for i := range inst {
		inst[i] = model.Instance{
			Node: fmt.Sprintf("host%05d.dc1.example.net", i), DC: "dc1", Address: fmt.Sprintf("10.1.%d.%d", i/250, i%250),
			Service: model.Service{Name: "web", ID: "web", Port: 8080, Tags: []string{"prod"}, Health: model.Passing},
		}
	}
	start := time.Now()
	b, _ := json.Marshal(servicesResponse{Index: 1, Instances: inst})
	enc := time.Since(start)
	gz := gzip.NewWriter(io.Discard)
	cw := &countWriter{}
	gz = gzip.NewWriter(cw)
	gz.Write(b)
	gz.Close()
	t.Logf("%d instances: %d bytes JSON (%v to encode), %d bytes gzipped", n, len(b), enc, cw.n)
	t.Logf("fan-out to %d watchers: %.1f GB raw, %.2f GB gzipped per change", n,
		float64(len(b))*n/1e9, float64(cw.n)*n/1e9)
}

type countWriter struct{ n int }

func (c *countWriter) Write(p []byte) (int, error) { c.n += len(p); return len(p), nil }
