package binge

import (
	"slices"
	"testing"
	"time"
)

var now = time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

func ep(s, e int) Ep { return Ep{Season: s, Episode: e} }

// season builds n aired, not-ready episodes of season s.
func season(s, n int) []Episode {
	out := make([]Episode, 0, n)
	for e := 1; e <= n; e++ {
		out = append(out, Episode{Ep: ep(s, e), Aired: true})
	}
	return out
}

func ago(d time.Duration) time.Time { return now.Add(-d) }

const day = 24 * time.Hour

// watched returns watches of the given episodes in order, an hour apart and
// ending `last` ago, by playback.
func watched(last time.Duration, eps ...Ep) map[Ep]Watch {
	out := map[Ep]Watch{}
	for i, e := range eps {
		out[e] = Watch{Watched: ago(last + time.Duration(len(eps)-1-i)*time.Hour), Source: "playback"}
	}
	return out
}

func through(s, n int) []Ep {
	out := []Ep{}
	for e := 1; e <= n; e++ {
		out = append(out, ep(s, e))
	}
	return out
}

func member(id string, w map[Ep]Watch) Member {
	return Member{UserID: id, From: ep(1, 1), State: MemberActive, Watches: w}
}

func input(eps []Episode, ms ...Member) Input {
	return Input{Now: now, Policy: DefaultPolicy(), Episodes: eps, Members: ms}
}

func TestPosition(t *testing.T) {
	eps := season(1, 10)
	rewatch := watched(2*day, through(1, 6)...)
	rewatch[ep(1, 2)] = Watch{Watched: ago(time.Hour), Source: "playback"}
	unwatchedLast := watched(day, through(1, 3)...)
	unwatchedLast[ep(1, 3)] = Watch{Watched: ago(day), Unwatched: ago(time.Hour)}
	skippedNext := watched(day, through(1, 3)...)
	skippedNext[ep(1, 4)] = Watch{Skipped: ago(time.Hour)}
	outOfOrder := watched(2*day, through(1, 3)...)
	outOfOrder[ep(1, 9)] = Watch{Watched: ago(time.Hour)}

	tests := []struct {
		name string
		m    Member
		eps  []Episode
		want Ep
	}{
		{"nothing watched starts at from", member("a", nil), eps, ep(1, 1)},
		{"after the latest watch", member("a", watched(day, through(1, 3)...)), eps, ep(1, 4)},
		{"started never moves it", member("a", map[Ep]Watch{ep(1, 10): {Started: ago(time.Hour)}}), eps, ep(1, 1)},
		{"a rewatch of an earlier episode skips what is already watched", member("a", rewatch), eps, ep(1, 7)},
		{"unwatched stops a watch counting", member("a", unwatchedLast), eps, ep(1, 3)},
		{"an explicit skip is passed over", member("a", skippedNext), eps, ep(1, 5)},
		{"the most recent watch places them, even out of order", member("a", outOfOrder), eps, ep(1, 10)},
		{"from in season 2", Member{UserID: "a", From: ep(2, 1), State: MemberActive}, append(season(1, 3), season(2, 3)...), ep(2, 1)},
		{"watches before from do not place them", Member{UserID: "a", From: ep(2, 1), State: MemberActive,
			Watches: map[Ep]Watch{ep(1, 2): {Watched: ago(time.Hour)}}}, append(season(1, 3), season(2, 3)...), ep(2, 1)},
		{"everything watched has no next", member("a", watched(day, through(1, 10)...)), eps, Ep{}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := Compute(input(tc.eps, tc.m))
			if got := p.Positions["a"].Next; got != tc.want {
				t.Fatalf("next = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestLeadTrailAndWindow(t *testing.T) {
	eps := season(1, 12)
	skipWait := watched(2*day, ep(1, 1), ep(1, 2), ep(1, 4), ep(1, 5))
	skipPast := watched(8*day, ep(1, 1), ep(1, 2), ep(1, 4), ep(1, 5))
	skipExplicit := watched(2*day, ep(1, 1), ep(1, 2), ep(1, 4), ep(1, 5))
	skipExplicit[ep(1, 3)] = Watch{Skipped: ago(time.Hour)}
	paused := member("b", watched(day, ep(1, 1)))
	paused.State = MemberPaused
	left := member("a", watched(day, through(1, 7)...))
	left.State = MemberLeft
	from2 := Member{UserID: "b", From: ep(2, 1), State: MemberActive}

	tests := []struct {
		name         string
		eps          []Episode
		members      []Member
		lead, trail  Ep
		window       []Ep
		caughtUp     bool
		behind       []string
		spread       int
		positionless []string
	}{
		{
			name:    "one member at the start",
			eps:     eps,
			members: []Member{member("a", nil)},
			lead:    ep(1, 1), trail: Ep{},
			window: []Ep{ep(1, 1), ep(1, 2), ep(1, 3)}, behind: []string{"a"},
		},
		{
			name:    "the trail is the slowest member's run, the lead the fastest",
			eps:     eps,
			members: []Member{member("a", watched(day, through(1, 7)...)), member("b", watched(day, through(1, 2)...))},
			lead:    ep(1, 8), trail: ep(1, 2),
			// each next (lead first), the rest of the lead's, the rest of b's
			window: []Ep{ep(1, 8), ep(1, 3), ep(1, 9), ep(1, 10), ep(1, 4), ep(1, 5)},
			behind: []string{"b"}, spread: 5,
		},
		{
			name: "after the lead, the member furthest behind is admitted first",
			eps:  eps,
			members: []Member{member("a", watched(day, through(1, 7)...)), member("c", watched(day, through(1, 4)...)),
				member("b", watched(day, through(1, 2)...))},
			lead: ep(1, 8), trail: ep(1, 2),
			window: []Ep{ep(1, 8), ep(1, 3), ep(1, 5), ep(1, 9), ep(1, 10), ep(1, 4), ep(1, 6), ep(1, 7)},
			behind: []string{"b"}, spread: 5,
		},
		{
			name:    "overlapping windows are not admitted twice",
			eps:     eps,
			members: []Member{member("a", watched(day, through(1, 3)...)), member("b", watched(day, through(1, 1)...))},
			lead:    ep(1, 4), trail: ep(1, 1),
			window: []Ep{ep(1, 4), ep(1, 2), ep(1, 5), ep(1, 6), ep(1, 3)},
			behind: []string{"b"}, spread: 2,
		},
		{
			name:    "a skipped episode holds the trail until skip_days pass",
			eps:     eps,
			members: []Member{member("a", skipWait)},
			lead:    ep(1, 6), trail: ep(1, 2),
			window: []Ep{ep(1, 6), ep(1, 7), ep(1, 8)}, behind: []string{"a"}, spread: 3,
		},
		{
			name:    "after skip_days the skipped episode stops waiting",
			eps:     eps,
			members: []Member{member("a", skipPast)},
			lead:    ep(1, 6), trail: ep(1, 5),
			window: []Ep{ep(1, 6), ep(1, 7), ep(1, 8)}, behind: []string{"a"},
		},
		{
			name:    "an explicit skipped stops waiting at once",
			eps:     eps,
			members: []Member{member("a", skipExplicit)},
			lead:    ep(1, 6), trail: ep(1, 5),
			window: []Ep{ep(1, 6), ep(1, 7), ep(1, 8)}, behind: []string{"a"},
		},
		{
			name:    "a paused member holds neither trail nor window",
			eps:     eps,
			members: []Member{member("a", watched(day, through(1, 5)...)), paused},
			lead:    ep(1, 6), trail: ep(1, 5),
			window: []Ep{ep(1, 6), ep(1, 7), ep(1, 8)}, behind: []string{"a"},
		},
		{
			name:    "a member who left shrinks the window to who remains",
			eps:     eps,
			members: []Member{left, member("b", watched(day, through(1, 2)...))},
			lead:    ep(1, 3), trail: ep(1, 2),
			window: []Ep{ep(1, 3), ep(1, 4), ep(1, 5)}, behind: []string{"b"}, positionless: []string{"a"},
		},
		{
			name: "rejoining from a pause brings backfill into the window",
			eps:  eps,
			members: []Member{member("a", watched(day, through(1, 7)...)),
				member("b", watched(30*day, through(1, 2)...))},
			lead: ep(1, 8), trail: ep(1, 2),
			window: []Ep{ep(1, 8), ep(1, 3), ep(1, 9), ep(1, 10), ep(1, 4), ep(1, 5)},
			behind: []string{"b"}, spread: 5,
		},
		{
			name:    "a member starting in season 2 never holds season 1",
			eps:     append(season(1, 3), season(2, 4)...),
			members: []Member{member("a", watched(day, through(1, 3)...)), from2},
			lead:    ep(2, 1), trail: ep(1, 3),
			window: []Ep{ep(2, 1), ep(2, 2), ep(2, 3)}, behind: []string{"a", "b"},
		},
		{
			name: "specials are ignored",
			eps: append([]Episode{{Ep: ep(0, 1), Aired: true}, {Ep: ep(0, 2), Aired: true}},
				season(1, 5)...),
			members: []Member{member("a", map[Ep]Watch{ep(0, 1): {Watched: ago(time.Hour)}, ep(1, 1): {Watched: ago(2 * time.Hour)}})},
			lead:    ep(1, 2), trail: ep(1, 1),
			window: []Ep{ep(1, 2), ep(1, 3), ep(1, 4)}, behind: []string{"a"},
		},
		{
			name:    "the window is cut at the last aired episode: caught up",
			eps:     append(season(1, 5), Episode{Ep: ep(1, 6), AirDate: "2027-01-08"}),
			members: []Member{member("a", watched(day, through(1, 3)...))},
			lead:    ep(1, 4), trail: ep(1, 3),
			window: []Ep{ep(1, 4), ep(1, 5)}, caughtUp: true, behind: []string{"a"},
		},
		{
			name:    "a show that has not aired yet admits nothing and is caught up",
			eps:     []Episode{{Ep: ep(1, 1), AirDate: "2027-02-01"}, {Ep: ep(1, 2), AirDate: "2027-02-08"}},
			members: []Member{member("a", nil)},
			lead:    ep(1, 1), trail: Ep{},
			window: nil, caughtUp: true, behind: []string{"a"},
		},
		{
			name:    "a member who watched everything known is caught up",
			eps:     season(1, 3),
			members: []Member{member("a", watched(day, through(1, 3)...))},
			lead:    Ep{}, trail: ep(1, 3),
			window: nil, caughtUp: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := Compute(input(tc.eps, tc.members...))
			if p.Lead != tc.lead || p.Trail != tc.trail {
				t.Fatalf("lead %v trail %v, want %v %v", p.Lead, p.Trail, tc.lead, tc.trail)
			}
			if !slices.Equal(p.Window, tc.window) {
				t.Fatalf("window = %v, want %v", p.Window, tc.window)
			}
			if p.CaughtUp != tc.caughtUp || !slices.Equal(p.Behind, tc.behind) || p.Spread != tc.spread {
				t.Fatalf("caughtUp %v behind %v spread %d, want %v %v %d", p.CaughtUp, p.Behind, p.Spread, tc.caughtUp, tc.behind, tc.spread)
			}
			for _, id := range tc.positionless {
				if _, ok := p.Positions[id]; ok {
					t.Fatalf("%s left and still has a position", id)
				}
			}
		})
	}
}

func TestComplete(t *testing.T) {
	eps := season(1, 4)
	done := member("a", watched(day, through(1, 4)...))
	behind := member("b", watched(day, through(1, 2)...))
	for _, tc := range []struct {
		name     string
		ended    bool
		ms       []Member
		complete bool
		caughtUp bool
	}{
		{"ended and everyone watched the last episode", true, []Member{done}, true, false},
		{"ended but one member is behind: the lead has nothing left", true, []Member{done, behind}, false, true},
		{"still airing", false, []Member{done}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := input(eps, tc.ms...)
			in.ShowEnded = tc.ended
			p := Compute(in)
			if p.Complete != tc.complete || p.CaughtUp != tc.caughtUp {
				t.Fatalf("complete %v caughtUp %v, want %v %v", p.Complete, p.CaughtUp, tc.complete, tc.caughtUp)
			}
		})
	}
}

func TestWaiting(t *testing.T) {
	eps := season(1, 20)
	spread := []Member{member("a", watched(day, through(1, 10)...)), member("b", watched(day, through(1, 1)...))}
	close := []Member{member("a", watched(day, through(1, 3)...)), member("b", watched(day, through(1, 2)...))}
	// c is far ahead but b and d both still owe the episode after the trail.
	twoBehind := []Member{member("c", watched(day, through(1, 12)...)), member("b", watched(day, through(1, 1)...)),
		member("d", watched(day, ep(1, 1), ep(1, 3), ep(1, 4), ep(1, 5)))}
	for _, tc := range []struct {
		name   string
		ms     []Member
		u      Usage
		reason string
		who    []string
	}{
		{"under budget", spread, Usage{Budget: 10, Used: 5, Next: 2}, WaitingNone, nil},
		{"no budget set", spread, Usage{Used: 50, Next: 2}, WaitingNone, nil},
		{"spread apart at the budget waits for the member behind", spread, Usage{Budget: 10, Used: 9, Next: 2}, WaitingGroup, []string{"b"}},
		{"it names everyone the episode after the trail waits for", twoBehind, Usage{Budget: 10, Used: 9, Next: 2}, WaitingGroup, []string{"b", "d"}},
		{"close together at the budget waits for space", close, Usage{Budget: 10, Used: 9, Next: 2}, WaitingSpace, nil},
		{"one member at the budget waits for space", spread[:1], Usage{Budget: 10, Used: 10, Next: 1}, WaitingSpace, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reason, who := Compute(input(eps, tc.ms...)).Waiting(tc.u)
			if reason != tc.reason || !slices.Equal(who, tc.who) {
				t.Fatalf("waiting = %q %v, want %q %v", reason, who, tc.reason, tc.who)
			}
		})
	}
}

// Review finding: skip_days applies only behind the member's most recent
// watch and counts from it, never to their next episode or later.
func TestSkipRule(t *testing.T) {
	d0 := now.Add(-21*day - time.Hour)
	on := func(n int) Watch { return Watch{Watched: d0.Add(time.Duration(n) * day), Source: "playback"} }
	eps := season(1, 8)
	for i := range eps {
		eps[i].Ready = true
	}
	a := member("a", map[Ep]Watch{})
	for i := 1; i <= 7; i++ {
		a.Watches[ep(1, i)] = on(i)
	}
	// b sampled E6 on day 1, then went back: E1 day 0, E2 day 20, E3 day 21.
	sampler := member("b", map[Ep]Watch{ep(1, 1): on(0), ep(1, 6): on(1), ep(1, 2): on(20), ep(1, 3): on(21)})
	// c missed E3: E1, E2 then E4 (latest), 8 days ago in total.
	missed := member("c", map[Ep]Watch{ep(1, 1): {Watched: now.Add(-10 * day)}, ep(1, 2): {Watched: now.Add(-9 * day)},
		ep(1, 4): {Watched: now.Add(-8 * day), Source: "playback"}})
	// d missed E3 too: E4 was 2 days ago, but E5 (after it) long ago.
	recent := member("d", map[Ep]Watch{ep(1, 1): {Watched: now.Add(-30 * day)}, ep(1, 2): {Watched: now.Add(-29 * day)},
		ep(1, 5): {Watched: now.Add(-28 * day)}, ep(1, 4): {Watched: now.Add(-2 * day), Source: "playback"}})
	// e missed E3 and watched E4 (the first past it) only 2 days ago.
	fresh := member("e", map[Ep]Watch{ep(1, 1): {Watched: now.Add(-30 * day)}, ep(1, 2): {Watched: now.Add(-29 * day)},
		ep(1, 4): {Watched: now.Add(-2 * day), Source: "playback"}})
	for _, tc := range []struct {
		name    string
		m       Member
		e       Ep
		next    Ep
		reason  string
		waiting []string
	}{
		{"the episode after an early sample still waits", sampler, ep(1, 4), ep(1, 4), KeepWaitingFor, []string{"b"}},
		{"and so does the one after it", sampler, ep(1, 5), ep(1, 4), KeepWaitingFor, []string{"b"}},
		{"behind the latest watch, skip_days past: no longer waits", missed, ep(1, 3), ep(1, 5), "", nil},
		{"counted from the earliest watch past it, not the latest", recent, ep(1, 3), ep(1, 6), "", nil},
		{"behind the latest watch, the earliest past it recent: still waits", fresh, ep(1, 3), ep(1, 5), KeepSkipWait, []string{"e"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := Compute(input(eps, a, tc.m))
			if got := p.Positions[tc.m.UserID].Next; got != tc.next {
				t.Fatalf("next = %v, want %v", got, tc.next)
			}
			v := p.Keep(tc.e, nil)
			if v.Reason != tc.reason || !slices.Equal(v.WaitingFor, tc.waiting) || v.Offloadable != (tc.reason == "") {
				t.Fatalf("keep = %+v, want %q %v", v, tc.reason, tc.waiting)
			}
		})
	}
}

// TestSkipRuleMissedEpisode ports the z_test review repro: b watches E1..E15
// a day apart, missing E4. E4 holds the trail until skip_days after E5, the
// first watch past it, then the trail moves on.
func TestSkipRuleMissedEpisode(t *testing.T) {
	eps := season(1, 20)
	for i := range eps {
		eps[i].Ready = true
	}
	d0 := now.Add(-100 * day)
	b := member("b", map[Ep]Watch{})
	for i := 1; i <= 15; i++ {
		if i != 4 {
			b.Watches[ep(1, i)] = Watch{Watched: d0.Add(time.Duration(i) * day), Source: "playback"}
		}
	}
	for _, tc := range []struct {
		name   string
		at     time.Time
		trail  Ep
		behind []string
		next   Ep
	}{
		{"on day 11, six days after E5, the missed E4 holds the trail", d0.Add(11*day + time.Hour), ep(1, 3), []string{"b"}, ep(1, 12)},
		{"on day 15, ten days after E5, it no longer does", d0.Add(15*day + time.Hour), ep(1, 15), []string{"b"}, ep(1, 16)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Only the watches made by tc.at.
			m := member("b", map[Ep]Watch{})
			for e, w := range b.Watches {
				if w.Watched.Before(tc.at) {
					m.Watches[e] = w
				}
			}
			in := input(eps, m)
			in.Now = tc.at
			p := Compute(in)
			if p.Trail != tc.trail || !slices.Equal(p.Behind, tc.behind) {
				t.Fatalf("trail = %v behind %v, want %v %v", p.Trail, p.Behind, tc.trail, tc.behind)
			}
			if got := p.Positions["b"].Next; got != tc.next {
				t.Fatalf("next = %v, want %v", got, tc.next)
			}
		})
	}
}

func TestKeep(t *testing.T) {
	eps := season(1, 10)
	a := watched(2*day, through(1, 6)...)
	b := watched(2*day, through(1, 4)...)
	markRecent := watched(2*day, through(1, 6)...)
	markRecent[ep(1, 2)] = Watch{Watched: ago(10 * time.Minute), Source: "mark"}
	unknownRecent := watched(2*day, through(1, 6)...)
	unknownRecent[ep(1, 2)] = Watch{Watched: ago(10 * time.Minute)}
	playbackRecent := watched(2*day, through(1, 6)...)
	playbackRecent[ep(1, 2)] = Watch{Watched: ago(10 * time.Minute), Source: "playback"}
	rewatch := watched(2*day, through(1, 6)...)
	rewatch[ep(1, 2)] = Watch{Watched: ago(2 * day), Started: ago(time.Hour)}
	skip := watched(2*day, ep(1, 1), ep(1, 3), ep(1, 4), ep(1, 5), ep(1, 6))
	other := watched(2*day, through(1, 6)...)
	// Review finding: one member's mark 10 minutes ago, another's playback a
	// minute ago. The newest watch is a playback, but the mark still waits.
	markEarlier, playbackLater := map[Ep]Watch{}, map[Ep]Watch{}
	for i := 1; i <= 4; i++ {
		markEarlier[ep(1, i)] = Watch{Watched: ago(10 * time.Minute), Source: "mark"}
		playbackLater[ep(1, i)] = Watch{Watched: ago(time.Minute), Source: "playback"}
	}
	for _, tc := range []struct {
		name    string
		ms      []Member
		e       Ep
		holds   []Hold
		reason  string
		waiting []string
		started bool
	}{
		{"ahead of everyone it is just ready", []Member{member("a", a)}, ep(1, 8), nil, "", nil, false},
		{"watched by one, required by another", []Member{member("a", a), member("b", b)}, ep(1, 5), nil, KeepWaitingFor, []string{"b"}, true},
		{"the trail episode is kept", []Member{member("a", a), member("b", b)}, ep(1, 4), nil, KeepAfter, nil, true},
		{"behind the trail it may go", []Member{member("a", a), member("b", b)}, ep(1, 2), nil, "", nil, true},
		{"a mark-watched waits an hour", []Member{member("a", markRecent)}, ep(1, 2), nil, KeepWait, nil, true},
		{"an unknown source waits like a mark", []Member{member("a", unknownRecent)}, ep(1, 2), nil, KeepWait, nil, true},
		{"a playback watch has no wait", []Member{member("a", playbackRecent)}, ep(1, 2), nil, "", nil, true},
		{"any required watcher's wait holds it, not only the newest's", []Member{member("a", markEarlier), member("b", playbackLater)}, ep(1, 2), nil, KeepWait, nil, true},
		{"a member's rewatch holds it", []Member{member("a", rewatch)}, ep(1, 2), nil, KeepInProgress, nil, true},
		{"a non-member's unfinished hold holds it", []Member{member("a", other)}, ep(1, 2),
			[]Hold{{Ref: "h1", Ep: ep(1, 2), LastAt: ago(20 * day)}}, KeepHeld, nil, true},
		{"a finished hold releases it", []Member{member("a", other)}, ep(1, 2),
			[]Hold{{Ref: "h1", Ep: ep(1, 2), Finished: true, LastAt: ago(time.Hour)}}, "", nil, true},
		{"a hold without progress for 21 days lapses", []Member{member("a", other)}, ep(1, 2),
			[]Hold{{Ref: "h1", Ep: ep(1, 2), LastAt: ago(22 * day)}}, "", nil, true},
		{"a skipped episode waits skip_days", []Member{member("a", other), member("b", skip)}, ep(1, 2), nil, KeepSkipWait, []string{"b"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := Compute(input(eps, tc.ms...)).Keep(tc.e, tc.holds)
			if v.Reason != tc.reason || !slices.Equal(v.WaitingFor, tc.waiting) || v.Started != tc.started ||
				v.Offloadable != (tc.started && tc.reason == "") {
				t.Fatalf("keep = %+v, want %q %v started %v", v, tc.reason, tc.waiting, tc.started)
			}
		})
	}
}

func TestSnapshotAgrees(t *testing.T) {
	eps := season(1, 6)
	ms := []Member{member("a", watched(2*day, through(1, 4)...)), member("b", watched(2*day, through(1, 3)...))}
	p := Compute(input(eps, ms...))
	fresh := func(eps ...Ep) Snapshot {
		s := Snapshot{ReceivedAt: ago(10 * time.Minute), Watched: map[Ep]bool{}}
		for _, e := range eps {
			s.Watched[e] = true
		}
		return s
	}
	stale := fresh(through(1, 4)...)
	stale.ReceivedAt = ago(2 * time.Hour)
	for _, tc := range []struct {
		name  string
		e     Ep
		snaps map[string]Snapshot
		want  bool
	}{
		{"both say every required member watched", ep(1, 2), map[string]Snapshot{"a": fresh(through(1, 4)...), "b": fresh(through(1, 3)...)}, true},
		{"one member's entry is missing", ep(1, 2), map[string]Snapshot{"a": fresh(through(1, 4)...)}, false},
		{"one member's entry is stale", ep(1, 2), map[string]Snapshot{"a": stale, "b": fresh(through(1, 3)...)}, false},
		{"the snapshot disagrees", ep(1, 2), map[string]Snapshot{"a": fresh(through(1, 4)...), "b": fresh(ep(1, 1))}, false},
		{"the events disagree", ep(1, 4), map[string]Snapshot{"a": fresh(through(1, 4)...), "b": fresh(through(1, 4)...)}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := p.SnapshotAgrees(tc.e, tc.snaps); got != tc.want {
				t.Fatalf("agrees = %v, want %v", got, tc.want)
			}
		})
	}
}

// Decided during build: only the next episode of the members the trail
// waits for is admissible at the budget, so a full span can never deadlock
// and the lead still stalls (§3).
func TestMustAdmit(t *testing.T) {
	eps := season(1, 12)
	p := Compute(input(eps, member("a", watched(day, through(1, 7)...)), member("b", watched(day, through(1, 2)...))))
	if got := p.MustAdmit(); !slices.Equal(got, []Ep{ep(1, 3)}) {
		t.Fatalf("must admit = %v, want only the trailing member's next", got)
	}
	// Two members level at the trail are both waited for.
	p = Compute(input(eps, member("a", watched(day, through(1, 2)...)), member("b", watched(day, through(1, 2)...))))
	if got := p.MustAdmit(); !slices.Equal(got, []Ep{ep(1, 3)}) {
		t.Fatalf("level members: %v", got)
	}
	// One member: their own next episode.
	p = Compute(input(eps, member("a", watched(day, through(1, 4)...))))
	if got := p.MustAdmit(); !slices.Equal(got, []Ep{ep(1, 5)}) {
		t.Fatalf("one member: %v", got)
	}
}

func TestDormantPlanKeepsEverythingAndOffloadsNothing(t *testing.T) {
	m := member("a", watched(2*day, through(1, 6)...))
	m.State = MemberPaused
	p := Compute(input(season(1, 10), m))
	if v := p.Keep(ep(1, 1), nil); v.Started || v.Offloadable || p.Active != 0 || len(p.Window) != 0 {
		t.Fatalf("a dormant plan must not read as everyone has watched: %+v", p)
	}
}

func TestPauseClock(t *testing.T) {
	const pause = 21
	t0 := now.Add(-60 * day)
	activity := t0
	tick := func(c Clock, running bool, from time.Time, d time.Duration, step time.Duration) (Clock, time.Time) {
		at := from
		for end := from.Add(d); at.Before(end); {
			at = at.Add(step)
			c = c.Advance(activity, running, at, 0)
		}
		return c, at
	}
	var c Clock
	c = c.Advance(activity, false, t0, 0)
	if !c.Ticked.IsZero() || c.Accumulated != 0 {
		t.Fatalf("nothing ready: the clock must not run: %+v", c)
	}
	// Ready for 10 days, then a slow download for 30 days: only 10 count.
	c = c.Advance(activity, true, t0, 0)
	c, at := tick(c, true, t0, 10*day, time.Hour)
	c = c.Advance(activity, false, at, 0)
	c, at = tick(c, false, at, 30*day, time.Hour)
	if c.Accumulated != 10*day {
		t.Fatalf("accumulated = %v, want 10 days", c.Accumulated)
	}
	if _, ok := c.PausesAt(pause); ok {
		t.Fatal("a stopped clock has no pause date")
	}
	c = c.Advance(activity, true, at, 0)
	if when, ok := c.PausesAt(pause); !ok || !when.Equal(at.Add(11*day)) {
		t.Fatalf("pauses at %v %v, want %v", when, ok, at.Add(11*day))
	}
	c, at = tick(c, true, at, 11*day-time.Hour, time.Hour)
	if c.Due(pause) {
		t.Fatal("not due an hour early")
	}
	c, at = tick(c, true, at, time.Hour, time.Hour)
	if !c.Due(pause) {
		t.Fatal("due at 21 days on the clock")
	}
	// Activity resets it.
	c = c.Advance(at, true, at, 0)
	if c.Accumulated != 0 || c.Due(pause) {
		t.Fatalf("activity must reset the clock: %+v", c)
	}
}

// Review finding: time Curator was down does not count toward a pause.
func TestPauseClockIgnoresDowntime(t *testing.T) {
	var c Clock
	c = c.Advance(time.Time{}, true, now, 2*time.Minute)
	c = c.Advance(time.Time{}, true, now.Add(30*day), 2*time.Minute)
	if c.Accumulated != 2*time.Minute || c.Due(21) {
		t.Fatalf("a 30-day gap counted %v", c.Accumulated)
	}
}

func TestNeedsReady(t *testing.T) {
	eps := season(1, 4)
	eps[2].Ready = true // E3
	p := Compute(input(eps, member("a", watched(day, through(1, 2)...)), member("b", nil)))
	if !p.NeedsReady("a") || p.NeedsReady("b") || p.NeedsReady("nobody") {
		t.Fatal("the clock runs only while the member's next episode is ready")
	}
}

func TestLifecycle(t *testing.T) {
	for _, tc := range []struct {
		name string
		l    Lifecycle
		want Transition
	}{
		{"terminal states stay", Lifecycle{State: StateEnded}, Transition{State: StateEnded}},
		{"declined stays", Lifecycle{State: StateDeclined, Active: 1}, Transition{State: StateDeclined}},
		{"no member left ends it", Lifecycle{State: StateActive}, Transition{State: StateEnded, EndReason: EndNoMembers}},
		{"a pending plan whose requester left ends", Lifecycle{State: StatePending}, Transition{State: StateEnded, EndReason: EndNoMembers}},
		{"pending stays pending", Lifecycle{State: StatePending, Active: 1}, Transition{State: StatePending}},
		{"no active member: dormant from now", Lifecycle{State: StateActive, Paused: 1, Accepted: true, Now: now},
			Transition{State: StateDormant, DormantSince: now}},
		{"30 days dormant prompts the owner", Lifecycle{State: StateDormant, Paused: 1, Accepted: true, Now: now, DormantSince: now.Add(-31 * day)},
			Transition{State: StateDormant, DormantSince: now.Add(-31 * day), Prompt: true}},
		{"90 days dormant ends", Lifecycle{State: StateDormant, Paused: 1, Accepted: true, Now: now, DormantSince: now.Add(-90 * day)},
			Transition{State: StateEnded, EndReason: EndDormant}},
		{"an owner-opened plan nobody joined: dormant with no clock", Lifecycle{State: StateActive, Open: true, Now: now},
			Transition{State: StateDormant}},
		{"an owner-opened plan waits clockless however long", Lifecycle{State: StateDormant, Open: true, Now: now.Add(200 * day)},
			Transition{State: StateDormant}},
		{"an owner-opened plan everyone left: dormant with no clock, not ended", Lifecycle{State: StateActive, Open: true, Accepted: true, Now: now},
			Transition{State: StateDormant}},
		{"an owner-opened plan with only paused members prompts but never ends", Lifecycle{State: StateDormant, Open: true, Paused: 1, Accepted: true, Now: now, DormantSince: now.Add(-120 * day)},
			Transition{State: StateDormant, DormantSince: now.Add(-120 * day), Prompt: true}},
		{"a member back wakes it", Lifecycle{State: StateDormant, Active: 1, Now: now, DormantSince: now.Add(-40 * day)},
			Transition{State: StateActive}},
		{"complete", Lifecycle{State: StateActive, Active: 1, Complete: true, Settled: true}, Transition{State: StateComplete}},
		{"complete ends once offloads settle", Lifecycle{State: StateComplete, Active: 1, Complete: true, Settled: true},
			Transition{State: StateEnded, EndReason: EndComplete}},
		{"complete waits for offloads", Lifecycle{State: StateComplete, Active: 1, Complete: true}, Transition{State: StateComplete}},
		{"caught up", Lifecycle{State: StateActive, Active: 1, CaughtUp: true}, Transition{State: StateCaughtUp}},
		{"back to active when a new episode airs", Lifecycle{State: StateCaughtUp, Active: 1}, Transition{State: StateActive}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.l.Advance(); got != tc.want {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}
