package metrics

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

func TestFormat(t *testing.T) {
	var b bytes.Buffer
	Gauge(&b, "a", Sample{Value: 1.5})
	Counter(&b, "b", Labeled(2, "x", "q\"\\\n", "y", "é"), Labeled(Bool(true), "x", ""))
	want := "# TYPE a gauge\na 1.5\n# TYPE b counter\nb{x=\"q\\\"\\\\\\n\",y=\"é\"} 2\nb{x=\"\"} 1\n"
	if b.String() != want {
		t.Errorf("got\n%s\nwant\n%s", &b, want)
	}
}

func TestProcess(t *testing.T) {
	var b bytes.Buffer
	Process(&b, func() time.Time { return time.Now().Add(-time.Hour) })
	for _, want := range []string{"\nprocess_open_fds ", "\nprocess_max_fds ", "\nsvc_certificate_valid_seconds -3600\n"} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("no %q in\n%s", want, &b)
		}
	}
	b.Reset()
	Process(&b, nil)
	if strings.Contains(b.String(), "certificate") {
		t.Errorf("an expiry without a certificate:\n%s", &b)
	}
}
