package main

import (
	"testing"
	"time"
)

const ms = int64(time.Millisecond)

func TestSettledNeedsTheFinalCountToHold(t *testing.T) {
	if _, ok := settled(nil, 9); ok {
		t.Fatal("no events cannot be settled")
	}
	if _, ok := settled([]event{{1, 10}, {2, 9}, {3, 10}}, 9); ok {
		t.Fatal("a count that was lost again is not settled")
	}
	at, ok := settled([]event{{1, 10}, {2, 9}, {3, 4}, {4, 9}, {5, 9}}, 9)
	if !ok || at != 4 {
		t.Fatalf("want the start of the last run of 9s: %d %v", at, ok)
	}
}

func TestSettleTimes(t *testing.T) {
	lat, missing := settleTimes([][]event{
		{{0, 10}, {150 * ms, 9}},
		{{0, 9}},
		{{0, 10}},
	}, 9, 100*ms)
	if missing != 1 || len(lat) != 2 || lat[0] != 50*time.Millisecond || lat[1] != 0 {
		t.Fatalf("%v missing=%d", lat, missing)
	}
}

func TestChurnTimesCoalescedAndMissed(t *testing.T) {
	step := 100 * time.Millisecond
	evs := [][]event{
		// Sees change 0 at 10ms, then 1 and 2 together at 250ms. The result
		// after end (undoing the changes) must not count.
		{{-5, 10}, {10 * ms, 9}, {250 * ms, 7}, {400 * ms, 10}},
		// Sees only change 0.
		{{20 * ms, 9}, {310 * ms, 7}},
	}
	lat, missing := churnTimes(evs, 10, 3, 0, step, 300*ms)
	want := []time.Duration{10, 150, 50, 20}
	if missing != 2 || len(lat) != len(want) {
		t.Fatalf("%v missing=%d", lat, missing)
	}
	for i := range want {
		if lat[i] != want[i]*time.Millisecond {
			t.Fatalf("%v", lat)
		}
	}
}

func TestSmallestIgnoresSetup(t *testing.T) {
	evs := [][]event{{{1, 3}, {10, 10}, {12, 8}}, {{11, 9}}}
	if got := smallest(evs, 5); got != 8 {
		t.Fatal(got)
	}
	if got := smallest(evs, 50); got != -1 {
		t.Fatal(got)
	}
}
