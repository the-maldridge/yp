package agent

import (
	"net/http"
	"sync"
	"time"

	"github.com/the-maldridge/yp/internal/metrics"
)

// pushed is how pushing to one server goes.
type pushed struct {
	mu       sync.Mutex
	up       bool      // the last push worked
	last     time.Time // when one last did, or when the agent started
	failures uint64
}

func (p *pushed) record(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.up = err == nil; p.up {
		p.last = time.Now()
	} else {
		p.failures++
	}
}

// MetricsHandler serves GET /metrics. expiry says until when the agent's
// certificate is valid, and is nil if it has none.
func (a *Agent) MetricsHandler(expiry func() time.Time) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		var up, age, failures []metrics.Sample
		for i, s := range a.cfg.Servers {
			p := a.pushed[i]
			p.mu.Lock()
			up = append(up, metrics.Labeled(metrics.Bool(p.up), "server", s))
			age = append(age, metrics.Labeled(time.Since(p.last).Seconds(), "server", s))
			failures = append(failures, metrics.Labeled(float64(p.failures), "server", s))
			p.mu.Unlock()
		}
		metrics.Gauge(w, "yp_agent_left", metrics.Sample{Value: metrics.Bool(a.hasLeft())})
		metrics.Gauge(w, "yp_agent_server_up", up...)
		metrics.Gauge(w, "yp_agent_server_age_seconds", age...)
		metrics.Counter(w, "yp_agent_push_failures_total", failures...)

		var health, drained, since []metrics.Sample
		defs := a.loader.Definitions()
		when := a.drainedSince(defs)
		for _, d := range defs {
			h, _ := a.checks.health(&d)
			l := []string{"service", d.Service.Name, "id", d.Service.ID}
			health = append(health, metrics.Labeled(float64(h), l...))
			t, ok := when[d.Service.ID]
			drained = append(drained, metrics.Labeled(metrics.Bool(ok), l...))
			if ok {
				since = append(since, metrics.Labeled(float64(t.Unix()), l...))
			}
		}
		metrics.Gauge(w, "yp_agent_service_health", health...)
		metrics.Gauge(w, "yp_agent_drained", drained...)
		metrics.Gauge(w, "yp_agent_drained_since_timestamp_seconds", since...)
		metrics.Gauge(w, "yp_agent_service_file_errors", metrics.Sample{Value: float64(len(a.loader.Errors()))})

		var ok, pending, writes, failed []metrics.Sample
		if a.templates != nil {
			for _, t := range a.templates.Status() {
				ok = append(ok, metrics.Labeled(metrics.Bool(t.OK), "dest", t.Dest))
				pending = append(pending, metrics.Labeled(metrics.Bool(t.ReloadPending), "dest", t.Dest))
				writes = append(writes, metrics.Labeled(float64(t.Writes), "dest", t.Dest))
				failed = append(failed, metrics.Labeled(float64(t.Failures), "dest", t.Dest))
			}
		}
		metrics.Gauge(w, "yp_agent_template_ok", ok...)
		metrics.Gauge(w, "yp_agent_template_reload_pending", pending...)
		metrics.Counter(w, "yp_agent_template_writes_total", writes...)
		metrics.Counter(w, "yp_agent_template_failures_total", failed...)
		metrics.Process(w, expiry)
	})
	return mux
}
