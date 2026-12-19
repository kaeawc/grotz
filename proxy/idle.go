package main

import (
	"slices"
	"strings"
	"sync"
	"time"
)

// How long a woken executor waits, idle, before it stops, learned for each repository (#45). The
// main machine sees every Execute call with its x-grotz-client and Bazel's invocation id, so it
// knows the gaps between one repository's builds: from the last call of a build to the first of the
// next. A repository whose next build usually comes within a few minutes keeps the executor warm
// that long; one whose builds are far apart lets it stop at once, since waiting costs more than the
// few seconds of a wake. Each wake request carries the wait (scale.go).
const (
	idleDefault = 5 * time.Minute  // the owner's choice, until a repository has enough gaps
	idleMin     = time.Minute      // never less: a build's own pauses are shorter
	idleMax     = 15 * time.Minute // never more: past this, waking again is cheaper than waiting
	idleMargin  = time.Minute      // beyond the usual gap, for a build that starts a little late
	gapsKept    = 20               // each repository's most recent gaps
	gapsNeeded  = 3                // fewer than this and the default applies
	activeFor   = 2 * time.Minute  // a repository with an Execute call open or this recent is building
)

type invocation struct {
	running int // Execute calls open now
	last    time.Time
}

type repoBuilds struct {
	invocations map[string]*invocation
	lastCall    time.Time // the last start or end of any of its Execute calls
	gaps        []time.Duration
}

// builds learns each repository's gaps. Safe for concurrent use.
type builds struct {
	mu    sync.Mutex
	repos map[string]*repoBuilds
}

func newBuilds() *builds { return &builds{repos: map[string]*repoBuilds{}} }

// repoOf is owner/repo from x-grotz-client's owner/repo/kind; calls without it share "".
func repoOf(client string) string {
	parts := strings.SplitN(client, "/", 3)
	if len(parts) < 2 {
		return ""
	}
	return parts[0] + "/" + parts[1]
}

// start notes that an Execute call of a repository's invocation began at now. A new invocation
// while none of the repository's has a call open ends a gap. One that starts while another runs is
// a build beside it (two CI jobs, CI and a laptop), not a gap.
func (b *builds) start(repo, id string, now time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	r := b.repos[repo]
	if r == nil {
		r = &repoBuilds{invocations: map[string]*invocation{}}
		b.repos[repo] = r
	}
	running := false
	for key, inv := range r.invocations {
		if inv.running > 0 {
			running = true
		} else if now.Sub(inv.last) > activeFor {
			delete(r.invocations, key) // ended long ago
		}
	}
	inv := r.invocations[id]
	if inv == nil {
		if !running && !r.lastCall.IsZero() && now.After(r.lastCall) {
			r.gaps = append(r.gaps, now.Sub(r.lastCall))
			if len(r.gaps) > gapsKept {
				r.gaps = r.gaps[len(r.gaps)-gapsKept:]
			}
		}
		inv = &invocation{}
		r.invocations[id] = inv
	}
	inv.running++
	inv.last = now
	if now.After(r.lastCall) {
		r.lastCall = now
	}
}

// end notes that an Execute call that start noted ended at now.
func (b *builds) end(repo, id string, now time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	r := b.repos[repo]
	if r == nil || r.invocations[id] == nil {
		return
	}
	inv := r.invocations[id]
	inv.running = max(inv.running-1, 0)
	inv.last = now
	if now.After(r.lastCall) {
		r.lastCall = now
	}
}

// building says whether a repository has an Execute call open, or had one within activeFor.
func (r *repoBuilds) building(now time.Time) bool {
	for _, inv := range r.invocations {
		if inv.running > 0 {
			return true
		}
	}
	return now.Sub(r.lastCall) <= activeFor
}

// idleFor is how long an executor woken at now should wait: the longest wait of the repositories
// building at now, each the 75th percentile of its gaps plus a margin, or no wait to speak of if
// that passes idleMax.
func (b *builds) idleFor(now time.Time) time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	wait := time.Duration(0)
	for _, r := range b.repos {
		if !r.building(now) {
			continue
		}
		wait = max(wait, repoWait(r.gaps))
	}
	if wait == 0 {
		return idleDefault
	}
	return wait
}

func repoWait(gaps []time.Duration) time.Duration {
	if len(gaps) < gapsNeeded {
		return idleDefault
	}
	sorted := slices.Clone(gaps)
	slices.Sort(sorted)
	usual := sorted[(len(sorted)*3+3)/4-1] + idleMargin // nearest rank
	if usual > idleMax {
		return idleMin // the next build is far off: don't pay to wait for it
	}
	return max(usual, idleMin)
}
