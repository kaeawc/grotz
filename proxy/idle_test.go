package main

import (
	"fmt"
	"testing"
	"time"
)

func TestRepoOf(t *testing.T) {
	for client, want := range map[string]string{
		"auto-mobile-oss/simee/ci": "auto-mobile-oss/simee",
		"tinkworks/mek":            "tinkworks/mek",
		"laptop":                   "",
		"":                         "",
	} {
		if got := repoOf(client); got != want {
			t.Errorf("repoOf(%q) = %q, want %q", client, got, want)
		}
	}
}

// build notes a build of 5-second Execute calls, one every 10 s, from start to end (minutes).
func build(b *builds, repo, invocation string, start time.Time, from, to float64) {
	for at := from; at <= to; at += 1.0 / 6 {
		t := start.Add(time.Duration(at * float64(time.Minute)))
		b.start(repo, invocation, t)
		b.end(repo, invocation, t.Add(5*time.Second))
	}
}

func TestIdleLearnsEachRepositorysGaps(t *testing.T) {
	b := newBuilds()
	start := time.Unix(0, 0)
	minute := func(m float64) time.Time { return start.Add(time.Duration(m * float64(time.Minute))) }
	// No history: the default.
	if got := b.idleFor(minute(0)); got != idleDefault {
		t.Fatalf("with nothing known: %v", got)
	}
	// simee: 4-minute builds, each 3 minutes after the last ended.
	for i := range 6 {
		at := float64(i * 7)
		build(b, "o/simee", string(rune('a'+i)), start, at, at+4)
	}
	// The calls are 10 s apart, so the gaps are 3 to 3.2 minutes.
	simee := b.idleFor(minute(39))
	if simee < 4*time.Minute || simee > 4*time.Minute+20*time.Second {
		t.Fatalf("simee, gaps of about 3 minutes: %v, want about 4m", simee)
	}
	// Long after simee's last call, it isn't building: the default.
	if got := b.idleFor(minute(60)); got != idleDefault {
		t.Fatalf("nobody building: %v", got)
	}
	// rare: builds an hour apart. Alone, it waits the least.
	for i := range 4 {
		at := float64(100 + i*60)
		build(b, "o/rare", string(rune('a'+i)), start, at, at+2)
	}
	if got := b.idleFor(minute(282)); got != idleMin {
		t.Fatalf("rare, gaps of an hour: %v, want %v", got, idleMin)
	}
	// Both building: the longer wait wins.
	build(b, "o/simee", "z", start, 281, 282)
	if got := b.idleFor(minute(282)); got != simee {
		t.Fatalf("both building: %v, want simee's %v", got, simee)
	}
}

func TestRepoWaitBounds(t *testing.T) {
	gaps := func(d time.Duration) []time.Duration { return []time.Duration{d, d, d, d} }
	cases := []struct {
		gaps []time.Duration
		want time.Duration
	}{
		{nil, idleDefault},
		{[]time.Duration{time.Second, time.Second}, idleDefault},                             // too few to learn from
		{gaps(5 * time.Second), idleMargin + 5*time.Second},                                  // builds back to back
		{gaps(9 * time.Minute), 10 * time.Minute},                                            // the usual gap and the margin
		{gaps(14 * time.Minute), idleMax},                                                    // at the limit
		{gaps(20 * time.Minute), idleMin},                                                    // too far apart to wait for
		{[]time.Duration{time.Minute, time.Minute, time.Minute, time.Hour}, 2 * time.Minute}, // one outlier
	}
	for _, c := range cases {
		if got := repoWait(c.gaps); got != c.want {
			t.Errorf("repoWait(%v) = %v, want %v", c.gaps, got, c.want)
		}
	}
}

func TestBuildsSideBySideAreNoGap(t *testing.T) {
	b := newBuilds()
	at := func(seconds int) time.Time { return time.Unix(int64(seconds), 0) }
	// Each round, two CI jobs of one repository build side by side, their calls interleaved.
	for round := range 5 {
		base := round * 600
		first, second := fmt.Sprint("a", round), fmt.Sprint("b", round)
		for i := 0; i < 240; i += 20 {
			b.start("o/r", first, at(base+i))
			b.start("o/r", second, at(base+i+5))
			b.end("o/r", first, at(base+i+10))
			b.end("o/r", second, at(base+i+15))
		}
	}
	// A round's last call is at 235 s and the next round starts at 600 s: one gap of 365 s per round,
	// none between the two jobs.
	r := b.repos["o/r"]
	if len(r.gaps) != 4 {
		t.Fatalf("gaps %v, want 4", r.gaps)
	}
	for _, gap := range r.gaps {
		if gap != 365*time.Second {
			t.Fatalf("gaps %v, want 365 s each", r.gaps)
		}
	}
}

func TestALongActionKeepsItsRepositoryBuilding(t *testing.T) {
	b := newBuilds()
	for i := range 4 {
		build(b, "o/r", string(rune('a'+i)), time.Unix(0, 0), float64(i*5), float64(i*5+1))
	}
	// One Execute call open for 10 minutes: the repository is still building, so its wait applies.
	b.start("o/r", "z", time.Unix(1500, 0))
	if got := b.idleFor(time.Unix(2100, 0)); got == idleDefault {
		t.Fatalf("a repository with a call open got the default wait")
	}
}
