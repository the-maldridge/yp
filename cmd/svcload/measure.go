package main

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"time"
)

// event is one result a watcher received: how many instances it held, and when.
type event struct {
	at    int64 // unix nanos
	count int   // or lost
}

// lost is the count of a watcher whose server stopped answering. It has the
// stale result it last held, and is not settled until it is answered again.
const lost = -1

// sample is a timed operation and when it began.
type sample struct {
	at   int64 // unix nanos
	took time.Duration
}

// split separates durations from start times, which become offsets from t0.
func split(s []sample, t0 int64) (took, at []time.Duration) {
	for _, v := range s {
		took = append(took, v.took)
		at = append(at, time.Duration(v.at-t0))
	}
	return took, at
}

// settled returns when a watcher reached want for the last time, provided it
// still held want at the end. A watcher that briefly saw the right count and
// then lost it (a server that restarted empty, say) is not settled until it
// recovers for good.
func settled(ev []event, want int) (int64, bool) {
	if len(ev) == 0 || ev[len(ev)-1].count != want {
		return 0, false
	}
	i := len(ev) - 1
	for i > 0 && ev[i-1].count == want {
		i--
	}
	return ev[i].at, true
}

// settleTimes returns each settled watcher's delay after t0. A watcher that
// held want throughout counts as zero.
func settleTimes(evs [][]event, want int, t0 int64) (lat []time.Duration, missing int) {
	for _, ev := range evs {
		at, ok := settled(ev, want)
		if !ok {
			missing++
			continue
		}
		lat = append(lat, time.Duration(max(0, at-t0)))
	}
	return lat, missing
}

// churnTimes measures every change of a churn run in which change k (from 0)
// is made at t0 + k*step and removes one more instance. The count a watcher
// holds therefore says which changes it has seen, so every process can time
// every change without hearing from the one that made it.
//
// Results that arrive at or after end, when the changes are undone, are
// ignored: a change not seen by then is counted in missing.
func churnTimes(evs [][]event, total, changes int, t0 int64, step time.Duration, end int64) (lat []time.Duration, missing int) {
	for _, ev := range evs {
		k := 0
		for _, e := range ev {
			if e.at < t0 || e.at >= end || e.count == lost {
				continue
			}
			for ; k < changes && e.count <= total-(k+1); k++ {
				lat = append(lat, time.Duration(max(0, e.at-(t0+int64(k)*int64(step)))))
			}
		}
		missing += changes - k
	}
	return lat, missing
}

// smallest returns the lowest count any watcher received at or after t0, or
// -1 if none received anything.
func smallest(evs [][]event, t0 int64) int {
	low := -1
	for _, ev := range evs {
		for _, e := range ev {
			if e.at >= t0 && e.count != lost && (low < 0 || e.count < low) {
				low = e.count
			}
		}
	}
	return low
}

// stragglers returns what each watcher that settled later than limit after t0,
// or never, received from t0 on, as [milliseconds after t0, count] pairs.
func stragglers(evs [][]event, want int, t0 int64, limit time.Duration) [][][2]int64 {
	var out [][][2]int64
	for _, ev := range evs {
		if at, ok := settled(ev, want); ok && at-t0 <= int64(limit) {
			continue
		}
		var h [][2]int64
		for _, e := range ev {
			if e.at >= t0 {
				h = append(h, [2]int64{(e.at - t0) / int64(time.Millisecond), int64(e.count)})
			}
		}
		out = append(out, h)
	}
	return out
}

// result is what one process measured. Latencies are kept raw, in
// milliseconds, so that runs spread over several processes can be merged.
type result struct {
	Prefix   string `json:"prefix"`
	Scenario string `json:"scenario"`
	Agents   int    `json:"agents"`
	Total    int    `json:"total"`
	T0       int64  `json:"t0"`

	Settle        []float64 `json:"settle_ms"`
	SettleMissing int       `json:"settle_missing"`
	Decode        []float64 `json:"settle_decode_ms"`
	DecodeMissing int       `json:"settle_decode_missing"`
	Churn         []float64 `json:"churn_ms,omitempty"`
	ChurnMissing  int       `json:"churn_missing"`
	Smallest      int       `json:"smallest_result"`
	WrongLists    int       `json:"wrong_lists"` // decoded lists unlike a server's at the end

	// Stragglers explains the tail: the history of each watcher that took
	// over 3s, where a count of -1 is the loss of its server.
	Stragglers [][][2]int64 `json:"stragglers"`

	BeatOK      uint64    `json:"heartbeat_ok"`
	BeatErr     uint64    `json:"heartbeat_errors"`
	Beat        []float64 `json:"heartbeat_ms"`
	BeatAt      []float64 `json:"heartbeat_start_ms"` // after t0, one per Beat
	Handshake   []float64 `json:"handshake_ms"`
	HandshakeAt []float64 `json:"handshake_start_ms"`
	WatchErr    uint64    `json:"watch_errors"`
	ExpiredFrom []int64   `json:"expirations_before"`
	ExpiredTo   []int64   `json:"expirations_after"`
}

func (r *result) write(path string) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o644)
}

func millis(d []time.Duration) []float64 {
	out := make([]float64, len(d))
	for i, v := range d {
		out[i] = float64(v.Microseconds()) / 1000
	}
	return out
}

func printDist(label string, d []time.Duration) {
	if len(d) == 0 {
		fmt.Printf("%s: no samples\n", label)
		return
	}
	sort.Slice(d, func(i, j int) bool { return d[i] < d[j] })
	p := func(q float64) time.Duration { return d[min(len(d)-1, int(q*float64(len(d))))].Round(time.Millisecond) }
	fmt.Printf("%s: n=%d p50=%v p90=%v p99=%v max=%v\n", label, len(d), p(0.5), p(0.9), p(0.99), d[len(d)-1].Round(time.Millisecond))
}
