// Package guard limits guessing at a server's password.
//
// A wrong password costs the guesser time, and more each time:
//
//   - From one source (an address), each failure makes the next attempt
//     wait longer before it is even looked at, and after a handful of
//     failures that source is shut out altogether for a while, longer each
//     time it comes back and fails again.
//   - Across all sources together, a burst of failures slows every attempt
//     from a source that has not proved itself, so guessing from many
//     addresses at once gains little. Nobody is shut out by this: an
//     attacker must not be able to lock the owner out of their own PC by
//     failing on purpose. For the same reason a source that has given the
//     right password recently is not slowed by what others do.
//   - Only a few attempts are looked at at once.
//
// Nothing is written to disk: restarting the server starts the count again,
// which costs a guesser more than it gains.
package guard

import (
	"sync"
	"time"
)

const (
	window     = 15 * time.Minute // how long a failure counts against its source
	freeTries  = 4                // failures from one source before it is shut out
	firstBan   = time.Minute
	longestBan = time.Hour
	stepDelay  = time.Second // added wait for each failure from one source
	mostDelay  = 8 * time.Second

	overallWindow = 10 * time.Minute
	overallFree   = 10 // failures from anyone before everyone unproven is slowed
	overallStep   = 500 * time.Millisecond
	overallMost   = 10 * time.Second

	trustFor = 24 * time.Hour // how long a right password excuses a source from the overall slowing

	maxAtOnce    = 16 // attempts being looked at at once, in all
	maxPerSource = 2  // and from one source
	maxSources   = 10000
)

type source struct {
	failures []time.Time // within the window
	bans     int         // how many times it has been shut out
	until    time.Time   // shut out until then
	trusted  time.Time   // gave the right password then
	active   int         // attempts in progress
}

// Guard keeps count for one server. The zero value is ready to use.
type Guard struct {
	mu      sync.Mutex
	sources map[string]*source
	overall []time.Time
	active  int
}

func recent(times []time.Time, now time.Time, span time.Duration) []time.Time {
	i := 0
	for i < len(times) && now.Sub(times[i]) > span {
		i++
	}
	return times[i:]
}

func (g *Guard) get(who string, now time.Time) *source {
	if g.sources == nil {
		g.sources = map[string]*source{}
	}
	s := g.sources[who]
	if s == nil {
		if len(g.sources) >= maxSources { // forget the ones with nothing held against them
			for k, v := range g.sources {
				v.failures = recent(v.failures, now, window)
				if len(v.failures) == 0 && v.active == 0 && now.After(v.until) && now.Sub(v.trusted) > trustFor {
					delete(g.sources, k)
				}
			}
		}
		s = &source{}
		g.sources[who] = s
	}
	s.failures = recent(s.failures, now, window)
	return s
}

// Begin is called when a connection arrives, before anything is read from
// it. If ok is false the connection should be closed at once: the source is
// shut out (for remaining), or too much is going on. Otherwise wait first
// for delay, then look at the attempt, then call Done with how it went.
func (g *Guard) Begin(who string, now time.Time) (ok bool, delay, remaining time.Duration) {
	g.mu.Lock()
	defer g.mu.Unlock()
	s := g.get(who, now)
	if now.Before(s.until) {
		return false, 0, s.until.Sub(now)
	}
	if g.active >= maxAtOnce || s.active >= maxPerSource {
		return false, 0, 0
	}
	delay = min(time.Duration(len(s.failures))*stepDelay, mostDelay)
	if now.Sub(s.trusted) > trustFor || s.trusted.IsZero() {
		g.overall = recent(g.overall, now, overallWindow)
		if extra := len(g.overall) - overallFree; extra > 0 {
			delay = max(delay, min(time.Duration(extra)*overallStep, overallMost))
		}
	}
	s.active++
	g.active++
	return true, delay, 0
}

// Done is called when an attempt that Begin allowed is over. wrong means the
// password was wrong; right means it was right; neither means the
// connection broke off before that was known. If the source is now shut
// out, banned says for how long, and failures how many it took.
func (g *Guard) Done(who string, now time.Time, right, wrong bool) (banned time.Duration, failures int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	s := g.get(who, now)
	if s.active > 0 {
		s.active--
	}
	if g.active > 0 {
		g.active--
	}
	switch {
	case right:
		s.failures, s.trusted = nil, now
		// Its record of being shut out stays, so that guessing in
		// between right answers still costs more each time.
	case wrong:
		s.failures = append(s.failures, now)
		g.overall = append(recent(g.overall, now, overallWindow), now)
		failures = len(s.failures)
		if failures > freeTries {
			banned = min(firstBan<<min(s.bans, 10), longestBan)
			s.bans++
			s.until = now.Add(banned)
		}
	}
	return banned, failures
}
