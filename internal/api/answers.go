package api

import (
	"fmt"
	"io"
	"sync/atomic"
)

const (
	answerFull = iota
	answerDelta
	answerUnchanged
	answerKinds
)

var answerNames = [answerKinds]string{"full", "delta", "unchanged"}

// Answers counts answers to service queries by kind, to show whether watchers
// are being sent differences or whole results.
type Answers struct {
	n, bytes [answerKinds]atomic.Uint64
}

func (a *Answers) count(kind, bytes int) {
	if a == nil {
		return
	}
	a.n[kind].Add(1)
	a.bytes[kind].Add(uint64(bytes))
}

// WriteMetrics writes the counters in the Prometheus text format.
func (a *Answers) WriteMetrics(w io.Writer) {
	fmt.Fprintln(w, "# TYPE svc_service_answers_total counter")
	for k, name := range answerNames {
		fmt.Fprintf(w, "svc_service_answers_total{kind=%q} %d\n", name, a.n[k].Load())
	}
	fmt.Fprintln(w, "# TYPE svc_service_answer_bytes_total counter")
	for k, name := range answerNames {
		fmt.Fprintf(w, "svc_service_answer_bytes_total{kind=%q} %d\n", name, a.bytes[k].Load())
	}
}
