// Package metrics writes the Prometheus text format.
package metrics

import (
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"
	"time"
)

// Sample is one value of a metric.
type Sample struct {
	// Labels alternates names and values.
	Labels []string
	Value  float64
}

// Labeled returns a sample with labels, given as names and values in turn.
func Labeled(value float64, labels ...string) Sample { return Sample{labels, value} }

// Bool is 1 for true and 0 for false.
func Bool(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

var escape = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)

// Gauge writes a value that can go up and down.
func Gauge(w io.Writer, name string, samples ...Sample) { write(w, name, "gauge", samples) }

// Counter writes a value that only goes up.
func Counter(w io.Writer, name string, samples ...Sample) { write(w, name, "counter", samples) }

func write(w io.Writer, name, kind string, samples []Sample) {
	fmt.Fprintf(w, "# TYPE %s %s\n", name, kind)
	for _, s := range samples {
		io.WriteString(w, name)
		for i := 0; i+1 < len(s.Labels); i += 2 {
			sep := ","
			if i == 0 {
				sep = "{"
			}
			fmt.Fprintf(w, `%s%s="%s"`, sep, s.Labels[i], escape.Replace(s.Labels[i+1]))
		}
		if len(s.Labels) > 1 {
			io.WriteString(w, "}")
		}
		fmt.Fprintf(w, " %g\n", s.Value)
	}
}

// Process writes what is true of any svc process: how near it is to its limit
// of open files and, unless expiry is nil, how long its certificate is valid.
func Process(w io.Writer, expiry func() time.Time) {
	if d, err := os.Open("/proc/self/fd"); err == nil {
		names, err := d.Readdirnames(-1)
		d.Close()
		if err == nil {
			Gauge(w, "process_open_fds", Sample{Value: float64(len(names) - 1)}) // without d
		}
	}
	var l syscall.Rlimit
	if syscall.Getrlimit(syscall.RLIMIT_NOFILE, &l) == nil {
		Gauge(w, "process_max_fds", Sample{Value: float64(l.Cur)})
	}
	if expiry != nil {
		Gauge(w, "svc_certificate_valid_seconds", Sample{Value: time.Until(expiry()).Round(time.Second).Seconds()})
	}
}
