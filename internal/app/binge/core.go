// Package binge keeps binge plans (ADR 0033): a small window of a show
// acquired ahead of a named group of Cinema people, and offloaded behind them.
//
// This file is the pure core. Given the members, their watches, the show's
// episodes and what is on disk, it answers every question the plan asks —
// each member's next episode, the lead, the trail, the window and its
// admission order, whether the plan is caught up or complete, whether an
// episode must be kept, when a member pauses and what state the plan is in.
// It reads no clock and no database: the service gathers the facts and
// applies the answers, so every rule here is a table-driven test.
package binge

import (
	"cmp"
	"slices"
	"time"
)

// Ep names a regular episode by season and number. Plans cover seasons above
// 0 only (ADR 0033 §3); specials never enter one.
type Ep struct {
	Season  int `json:"season"`
	Episode int `json:"episode"`
}

// IsZero reports whether e names no episode. Season 0 is never in a plan, so
// the zero value is free to mean "none".
func (e Ep) IsZero() bool { return e.Season == 0 }

// Compare orders episodes in air order (season, then number).
func (e Ep) Compare(o Ep) int {
	if c := cmp.Compare(e.Season, o.Season); c != 0 {
		return c
	}
	return cmp.Compare(e.Episode, o.Episode)
}

// Episode is one regular episode of the show as Curator knows it.
type Episode struct {
	Ep
	AirDate string // ISO date, "" when unknown
	// Aired: on or before today, or on disk (a file proves it aired).
	Aired bool
	// Ready: a file is on disk and the episode is not offloaded.
	Ready     bool
	Offloaded bool
}

// Watch is one member's facts about one episode, as plurx_watched holds them
// (phase 1). Zero times mean "never".
type Watch struct {
	Started, Watched, Unwatched, Skipped time.Time
	// Source of the latest watched: playback | mark | "".
	Source string
}

// Counts reports whether the member's watch holds: their latest watched not
// followed by unwatched (ADR 0033 §3). Within a plan it holds regardless of
// file age.
func (w Watch) Counts() bool {
	return !w.Watched.IsZero() && w.Unwatched.Before(w.Watched)
}

// InProgress reports a watch-through newer than the last watched, for example
// a rewatch (ADR 0033 §5): it holds the episode.
func (w Watch) InProgress() bool {
	return !w.Started.IsZero() && w.Started.After(w.Watched)
}

// skippedNow reports an explicit Cinema skip that a later watch has not
// overtaken.
func (w Watch) skippedNow() bool {
	return !w.Skipped.IsZero() && !w.Counts()
}

// MemberState is where a member stands (ADR 0033 §2). Only active members
// count for the lead, trail and window.
type MemberState string

const (
	MemberPending  MemberState = "pending" // a join awaiting the owner
	MemberActive   MemberState = "active"
	MemberPaused   MemberState = "paused"
	MemberLeft     MemberState = "left"
	MemberDeclined MemberState = "declined" // a join the owner refused
)

// Member is one plan member with their watches of this show. Only identified
// watches (issuer, user_id) ever reach here: legacy username rows never count
// for a plan.
type Member struct {
	UserID  string
	From    Ep
	State   MemberState
	Watches map[Ep]Watch
}

// Policy is the part of a plan's frozen policy the core reads.
type Policy struct {
	Lookahead int
	KeepAfter int
	// SkipDays: an unwatched episode behind a member's watches stops waiting
	// for them this long after their first watch past it.
	SkipDays     int
	WaitPlayback time.Duration
	WaitMark     time.Duration
	PauseDays    int
}

// DefaultPolicy is ADR 0033's defaults.
func DefaultPolicy() Policy {
	return Policy{Lookahead: 3, KeepAfter: 1, SkipDays: 7, WaitMark: time.Hour, PauseDays: 21}
}

// Input is everything one evaluation reads.
type Input struct {
	Now      time.Time
	Policy   Policy
	Episodes []Episode // regular episodes in any order; specials are dropped
	// ShowEnded: the provider says no more episodes will air.
	ShowEnded bool
	Members   []Member
}

// Position is one member's place in the show.
type Position struct {
	UserID string
	// Next is the member's next episode. Zero when they have watched (or
	// skipped) every episode Curator knows of from their position on.
	Next Ep
	// LastActivity is their latest started, watched or unwatched on the
	// show: what the pause clock resets on (§4).
	LastActivity time.Time
}

// Plan is the core's answer for one evaluation.
type Plan struct {
	Positions map[string]Position // active and paused members
	// Lead is the furthest next of any active member; Trail the last episode
	// of the unbroken run every required active member has watched. Either
	// is zero when there is none.
	Lead, Trail Ep
	// Window is the episodes to keep ahead, in admission order (§3).
	Window []Ep
	// CaughtUp: the lead's window is cut at the last aired episode.
	CaughtUp bool
	// Complete: the show has ended and every active member has watched (or
	// skipped) its last episode.
	Complete bool
	// Active counts active members; Behind names the active member furthest
	// behind, and Spread is how many episodes the trail-to-lead span covers.
	Active int
	Behind string
	Spread int

	in       Input
	eps      []Episode
	index    map[Ep]int
	members  map[string]*memberCalc
	trailIdx int // -1 when there is no trail
}

// memberCalc caches the per-member facts the rules share.
type memberCalc struct {
	m        Member
	fromIdx  int
	nextIdx  int // len(eps) when finished
	watched  []bool
	skipped  []bool // stops waiting: explicit skip, or skip_days past
	skipWait []bool // behind a watch, unwatched, skip_days not yet passed
}

func (c *memberCalc) required(i int) bool {
	return c.m.State == MemberActive && i >= c.fromIdx && !c.skipped[i]
}

// Compute evaluates the plan.
func Compute(in Input) Plan {
	eps := make([]Episode, 0, len(in.Episodes))
	for _, e := range in.Episodes {
		if e.Season > 0 {
			eps = append(eps, e)
		}
	}
	slices.SortFunc(eps, func(a, b Episode) int { return a.Compare(b.Ep) })
	eps = slices.CompactFunc(eps, func(a, b Episode) bool { return a.Ep == b.Ep })
	p := Plan{
		Positions: map[string]Position{},
		in:        in,
		eps:       eps,
		index:     make(map[Ep]int, len(eps)),
		members:   map[string]*memberCalc{},
		trailIdx:  -1,
	}
	for i, e := range eps {
		p.index[e.Ep] = i
	}
	var active []*memberCalc
	for _, m := range in.Members {
		if m.State != MemberActive && m.State != MemberPaused {
			continue
		}
		c := p.calc(m)
		p.members[m.UserID] = c
		pos := Position{UserID: m.UserID, LastActivity: lastActivity(m)}
		if c.nextIdx < len(eps) {
			pos.Next = eps[c.nextIdx].Ep
		}
		p.Positions[m.UserID] = pos
		if m.State == MemberActive {
			active = append(active, c)
		}
	}
	p.Active = len(active)
	if len(active) == 0 {
		return p
	}
	// Furthest ahead first, ties by id so the order is stable.
	slices.SortFunc(active, func(a, b *memberCalc) int {
		if c := cmp.Compare(b.nextIdx, a.nextIdx); c != 0 {
			return c
		}
		return cmp.Compare(a.m.UserID, b.m.UserID)
	})
	lead, behind := active[0], active[len(active)-1]
	p.Behind = behind.m.UserID
	if lead.nextIdx < len(eps) {
		p.Lead = eps[lead.nextIdx].Ep
	}
	p.trailIdx = p.trail(active)
	if p.trailIdx >= 0 {
		p.Trail = eps[p.trailIdx].Ep
	}
	if lead.nextIdx < len(eps) {
		p.Spread = lead.nextIdx - p.trailIdx - 1
	}
	p.Complete = p.complete(active)
	leadCut := p.window(active)
	p.CaughtUp = !p.Complete && leadCut
	return p
}

func (p *Plan) calc(m Member) *memberCalc {
	n := len(p.eps)
	c := &memberCalc{m: m, watched: make([]bool, n), skipped: make([]bool, n), skipWait: make([]bool, n)}
	c.fromIdx, _ = slices.BinarySearchFunc(p.eps, m.From, func(e Episode, t Ep) int { return e.Compare(t) })
	for i, e := range p.eps {
		c.watched[i] = m.Watches[e.Ep].Counts()
	}
	// Skips (§3): an unwatched episode at or after `from` stops waiting for
	// the member at once on an explicit `skipped`, or skip_days after their
	// first watch past it. Walking backwards carries that first watch.
	skipAfter := time.Duration(p.in.Policy.SkipDays) * 24 * time.Hour
	var firstPast time.Time
	for i := n - 1; i >= 0; i-- {
		w := m.Watches[p.eps[i].Ep]
		if c.watched[i] {
			if firstPast.IsZero() || w.Watched.Before(firstPast) {
				firstPast = w.Watched
			}
			continue
		}
		if i < c.fromIdx {
			continue
		}
		switch {
		case w.skippedNow():
			c.skipped[i] = true
		case !firstPast.IsZero() && !p.in.Now.Before(firstPast.Add(skipAfter)):
			c.skipped[i] = true
		case !firstPast.IsZero():
			c.skipWait[i] = true
		}
	}
	// Position (§3): the first episode after their most recently watched one
	// (by time, ties to the later episode) that they have neither watched
	// nor skipped; their `from` when they have watched nothing from it on.
	// `started` never moves it, so sampling the finale moves nothing.
	start, latest := c.fromIdx, time.Time{}
	for i := c.fromIdx; i < n; i++ {
		if w := m.Watches[p.eps[i].Ep]; c.watched[i] && !w.Watched.Before(latest) {
			latest, start = w.Watched, i+1
		}
	}
	c.nextIdx = n
	for i := start; i < n; i++ {
		if !c.watched[i] && !m.Watches[p.eps[i].Ep].skippedNow() {
			c.nextIdx = i
			break
		}
	}
	return c
}

func lastActivity(m Member) time.Time {
	var last time.Time
	for _, w := range m.Watches {
		for _, t := range []time.Time{w.Started, w.Watched, w.Unwatched} {
			if t.After(last) {
				last = t
			}
		}
	}
	return last
}

// trail walks from the earliest active member's `from` while every active
// member required for the episode has watched it.
func (p *Plan) trail(active []*memberCalc) int {
	start := len(p.eps)
	for _, c := range active {
		start = min(start, c.fromIdx)
	}
	trail := -1
	for i := start; i < len(p.eps); i++ {
		for _, c := range active {
			if c.required(i) && !c.watched[i] {
				return trail
			}
		}
		trail = i
	}
	return trail
}

// complete: the show has ended and every active member has watched or no
// longer needs its last episode.
func (p *Plan) complete(active []*memberCalc) bool {
	if !p.in.ShowEnded || len(p.eps) == 0 {
		return false
	}
	last := len(p.eps) - 1
	if !p.eps[last].Aired {
		return false
	}
	for _, c := range active {
		if c.required(last) && !c.watched[last] {
			return false
		}
	}
	return true
}

// window fills p.Window in admission order and reports whether the cut at
// the last aired episode is what limits the lead's window (§3):
//
//  1. each member's next episode, the lead's first;
//  2. the rest of the lead's window;
//  3. the rest of the other members' windows.
func (p *Plan) window(active []*memberCalc) bool {
	seen := map[int]bool{}
	add := func(i int) {
		if !seen[i] {
			seen[i] = true
			p.Window = append(p.Window, p.eps[i].Ep)
		}
	}
	look := max(p.in.Policy.Lookahead, 1)
	spans := make([][]int, len(active))
	leadCut := false
	for k, c := range active {
		end := c.nextIdx + look
		cut := end > len(p.eps)
		for i := c.nextIdx; i < min(end, len(p.eps)); i++ {
			if !p.eps[i].Aired {
				cut = true
				break
			}
			spans[k] = append(spans[k], i)
		}
		if k == 0 {
			leadCut = cut
		}
	}
	for _, s := range spans {
		if len(s) > 0 {
			add(s[0])
		}
	}
	for _, s := range spans {
		for _, i := range s {
			add(i)
		}
	}
	return leadCut
}

// Required lists the active members an episode still waits for: required
// for it (at or after their `from`, not skipped) and not yet watched.
func (p Plan) Required(e Ep) []string {
	i, ok := p.index[e]
	if !ok {
		return nil
	}
	var out []string
	for _, c := range p.sortedMembers() {
		if c.required(i) && !c.watched[i] {
			out = append(out, c.m.UserID)
		}
	}
	return out
}

func (p Plan) sortedMembers() []*memberCalc {
	out := make([]*memberCalc, 0, len(p.members))
	for _, c := range p.members {
		out = append(out, c)
	}
	slices.SortFunc(out, func(a, b *memberCalc) int { return cmp.Compare(a.m.UserID, b.m.UserID) })
	return out
}

// Hold is a non-member's playback (§5), counted by an opaque reference.
type Hold struct {
	Ref      string
	Ep       Ep
	Finished bool
	LastAt   time.Time
}

// HoldFor is how long an unfinished non-member hold lasts after its last
// progress (§5).
const HoldFor = 21 * 24 * time.Hour

// Keep reasons (contract §4.8 episode state `kept`).
const (
	KeepAfter      = "keep_after"
	KeepWaitingFor = "waiting_for"
	KeepWait       = "wait"
	KeepSkipWait   = "skip_wait"
	KeepInProgress = "in_progress"
	KeepHeld       = "held"
)

// Keep answers why a ready episode the group has started on must stay, or
// "" when ADR 0033 §5's watch rules would let it go. It returns "" with
// started=false for an episode no active member has watched yet: that is
// simply ready, ahead of the group, and never an offload candidate.
//
// The rules that need the file's origin (the plan acquired it) and the
// snapshot agreement are not here: they are facts about files and
// deliveries, and phase 2c's offload pass adds them around this verdict.
func (p Plan) Keep(e Ep, holds []Hold) (reason string, waitingFor []string, started bool) {
	i, ok := p.index[e]
	if !ok || p.Active == 0 {
		return "", nil, false
	}
	var lastWatch time.Time
	lastSource := ""
	allSkipWait := true
	for _, c := range p.sortedMembers() {
		if c.m.State != MemberActive {
			continue
		}
		if c.watched[i] {
			started = true
			if w := c.m.Watches[e]; w.Watched.After(lastWatch) {
				lastWatch, lastSource = w.Watched, w.Source
			}
			continue
		}
		if c.required(i) {
			waitingFor = append(waitingFor, c.m.UserID)
			allSkipWait = allSkipWait && c.skipWait[i]
		}
	}
	if !started {
		return "", nil, false
	}
	if len(waitingFor) > 0 {
		if allSkipWait {
			return KeepSkipWait, waitingFor, true
		}
		return KeepWaitingFor, waitingFor, true
	}
	if p.trailIdx < 0 || i > p.trailIdx-p.in.Policy.KeepAfter {
		return KeepAfter, nil, true
	}
	for _, c := range p.members {
		if c.m.Watches[e].InProgress() {
			return KeepInProgress, nil, true
		}
	}
	for _, h := range holds {
		if h.Ep == e && !h.Finished && p.in.Now.Before(h.LastAt.Add(HoldFor)) {
			return KeepHeld, nil, true
		}
	}
	wait := p.in.Policy.WaitPlayback
	if lastSource != "playback" {
		// An unknown source waits like a mark: the safe side of §5.
		wait = p.in.Policy.WaitMark
	}
	if p.in.Now.Before(lastWatch.Add(wait)) {
		return KeepWait, nil, true
	}
	return "", nil, true
}

// NeedsReady reports whether an episode the member needs is ready on disk:
// their next episode. Only then does their pause clock run (§4), so a break
// in airing or a slow download never pauses anyone.
func (p Plan) NeedsReady(userID string) bool {
	c, ok := p.members[userID]
	if !ok || c.nextIdx >= len(p.eps) {
		return false
	}
	return p.eps[c.nextIdx].Ready
}

// Episodes returns the plan's regular episodes in air order.
func (p Plan) Episodes() []Episode { return slices.Clone(p.eps) }

// Usage is the budget arithmetic of §6.
type Usage struct {
	Budget int64 // bytes; 0 = none set
	Used   int64 // plan files on disk plus plan grabs in flight
	Next   int64 // the expected size of the next admission
}

// Waiting reasons the core decides (contract §4.8). floor and
// pack_over_budget come from acquisition (phase 2b).
const (
	WaitingNone     = ""
	WaitingApproval = "approval"
	WaitingSpace    = "space"
	WaitingGroup    = "group"
)

// Waiting answers the budget's waiting reason (§3, §6). At the budget, when
// the members are spread further apart than one member's window plus what
// is kept behind it, the span from trail to lead is what fills the budget:
// the plan waits for the group, naming the member furthest behind, rather
// than for space.
func (p Plan) Waiting(u Usage) (reason, waitingFor string) {
	if u.Budget <= 0 || p.Active == 0 || u.Used+u.Next <= u.Budget {
		return WaitingNone, ""
	}
	if p.Active > 1 && p.Spread > p.in.Policy.Lookahead+p.in.Policy.KeepAfter {
		return WaitingGroup, p.Behind
	}
	return WaitingSpace, ""
}

// Clock is one member's pause clock (§4): time accumulated while an episode
// they need was ready, since their last activity.
type Clock struct {
	Accumulated  time.Duration
	RunningSince time.Time // zero when stopped
	LastActivity time.Time
}

// Advance moves the clock to now. Newer activity resets it; it runs only
// while running is true.
func (c Clock) Advance(activity time.Time, running bool, now time.Time) Clock {
	if activity.After(c.LastActivity) {
		c = Clock{LastActivity: activity}
	}
	switch {
	case running && c.RunningSince.IsZero():
		c.RunningSince = now
	case !running && !c.RunningSince.IsZero():
		c.Accumulated += now.Sub(c.RunningSince)
		c.RunningSince = time.Time{}
	}
	return c
}

// Elapsed is the clock's reading at now.
func (c Clock) Elapsed(now time.Time) time.Duration {
	if c.RunningSince.IsZero() {
		return c.Accumulated
	}
	return c.Accumulated + now.Sub(c.RunningSince)
}

// Due reports whether the member has reached the pause.
func (c Clock) Due(now time.Time, pauseDays int) bool {
	return c.Elapsed(now) >= time.Duration(pauseDays)*24*time.Hour
}

// PausesAt is when the member will be paused if nothing changes; false while
// the clock is stopped, since then it may never happen.
func (c Clock) PausesAt(now time.Time, pauseDays int) (time.Time, bool) {
	if c.RunningSince.IsZero() {
		return time.Time{}, false
	}
	return now.Add(time.Duration(pauseDays)*24*time.Hour - c.Elapsed(now)), true
}

// Plan states (ADR 0033 §7).
const (
	StatePending  = "pending_approval"
	StateActive   = "active"
	StateCaughtUp = "caught_up"
	StateDormant  = "dormant"
	StateComplete = "complete"
	StateEnded    = "ended"
	StateDeclined = "declined"
)

// Open reports whether a plan in state s still holds its show.
func Open(s string) bool { return s != StateEnded && s != StateDeclined }

// End reasons.
const (
	EndOwner     = "owner"
	EndRequester = "requester"
	EndAdmin     = "admin" // a Cinema admin ended it
	EndNoMembers = "no_members"
	EndDormant   = "dormant"
	EndComplete  = "complete"
)

// Dormancy thresholds (§4).
const (
	DormantPrompt = 30 * 24 * time.Hour
	DormantEnd    = 90 * 24 * time.Hour
)

// Lifecycle is what decides a plan's next state.
type Lifecycle struct {
	State          string
	Active, Paused int
	Complete       bool
	CaughtUp       bool
	DormantSince   time.Time
	// Settled: no plan offload is still due. Complete becomes ended once it
	// holds (§7).
	Settled bool
	Now     time.Time
}

// Transition is the decided state.
type Transition struct {
	State        string
	EndReason    string
	DormantSince time.Time
	Prompt       bool // 30 days dormant: ask the owner
}

// Advance decides the plan's state (§2, §4, §7).
func (l Lifecycle) Advance() Transition {
	t := Transition{State: l.State}
	switch {
	case !Open(l.State):
		return t
	case l.Active+l.Paused == 0:
		return Transition{State: StateEnded, EndReason: EndNoMembers}
	case l.State == StatePending:
		return t
	case l.Active == 0:
		since := l.DormantSince
		if since.IsZero() {
			since = l.Now
		}
		dormant := l.Now.Sub(since)
		if dormant >= DormantEnd {
			return Transition{State: StateEnded, EndReason: EndDormant}
		}
		return Transition{State: StateDormant, DormantSince: since, Prompt: dormant >= DormantPrompt}
	case l.Complete:
		if l.State == StateComplete && l.Settled {
			return Transition{State: StateEnded, EndReason: EndComplete}
		}
		return Transition{State: StateComplete}
	case l.CaughtUp:
		return Transition{State: StateCaughtUp}
	default:
		return Transition{State: StateActive}
	}
}
