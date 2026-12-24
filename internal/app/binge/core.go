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

	"github.com/pjunod/monarr/internal/domain/downloadpriority"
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
	MemberDeclined MemberState = "declined" // a join the owner refused, or a member they removed
)

// Member is one plan member with their watches of this show. Only identified
// watches (issuer, user_id) ever reach here: legacy username rows never count
// for a plan.
type Member struct {
	UserID  string
	From    Ep
	State   MemberState
	Watches map[Ep]Watch
	// LeftAt is when they left or the owner removed them; zero otherwise.
	LeftAt time.Time
	// GoneAt is when they last left in Cinema, whether or not the owner had
	// removed them by then; zero while Cinema still has them in the plan.
	GoneAt time.Time
}

// Policy is the part of a plan's frozen policy the core reads.
type Policy struct {
	Lookahead int
	KeepAfter int
	// SkipDays: an unwatched episode behind a member's most recent watch stops
	// waiting for them this long after their earliest watch past it.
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
	// Active counts active members. Behind names the active members the
	// episode after the trail still waits for: who is holding the group
	// (`waiting: group`). Spread is how many episodes lie between the trail
	// and the lead.
	Active int
	Behind []string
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
	skipDue  []bool // skip_days past: skipped by time alone, explicit or not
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
	// The lead first, then the others furthest behind first: admitting the
	// members holding the trail clears `waiting: group` soonest. Ties by id
	// so the order is stable.
	slices.SortFunc(active, func(a, b *memberCalc) int {
		if c := cmp.Compare(b.nextIdx, a.nextIdx); c != 0 {
			return c
		}
		return cmp.Compare(a.m.UserID, b.m.UserID)
	})
	lead := active[0]
	slices.SortFunc(active[1:], func(a, b *memberCalc) int {
		if c := cmp.Compare(a.nextIdx, b.nextIdx); c != 0 {
			return c
		}
		return cmp.Compare(a.m.UserID, b.m.UserID)
	})
	if lead.nextIdx < len(eps) {
		p.Lead = eps[lead.nextIdx].Ep
	}
	p.trailIdx = p.trail(active)
	if p.trailIdx >= 0 {
		p.Trail = eps[p.trailIdx].Ep
	}
	if after := p.trailIdx + 1; after < len(eps) {
		p.Behind = p.Required(eps[after].Ep)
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
	c := &memberCalc{m: m, watched: make([]bool, n), skipped: make([]bool, n), skipDue: make([]bool, n), skipWait: make([]bool, n)}
	c.fromIdx, _ = slices.BinarySearchFunc(p.eps, m.From, func(e Episode, t Ep) int { return e.Compare(t) })
	for i, e := range p.eps {
		c.watched[i] = m.Watches[e.Ep].Counts()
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
	// Skips (§3): an unwatched episode at or after `from` stops waiting for
	// the member at once on an explicit `skipped`. skip_days applies only to
	// an episode BEHIND their most recent watch, counted from their EARLIEST
	// watch of a later episode, the first sign they had moved past it; their
	// next episode and everything after it are never skipped by time. So a
	// member who sampled E6 early and then went back to E2 and E3 still holds
	// E4 and E5, and a member who missed E4 on the way to E15 stops holding
	// it skip_days after they watched E5. Taking a skip or a watch back
	// starts those days again: they mean to watch it now.
	skipAfter := time.Duration(p.in.Policy.SkipDays) * 24 * time.Hour
	past := make([]time.Time, n+1) // past[i]: earliest watch of an episode after i-1
	for i := n - 1; i >= c.fromIdx; i-- {
		past[i] = past[i+1]
		if w := m.Watches[p.eps[i].Ep]; c.watched[i] && (past[i].IsZero() || w.Watched.Before(past[i])) {
			past[i] = w.Watched
		}
	}
	for i := c.fromIdx; i < n; i++ {
		if c.watched[i] {
			continue
		}
		w := m.Watches[p.eps[i].Ep]
		since := past[i+1]
		if w.Unwatched.After(since) {
			since = w.Unwatched
		}
		// At or after their position an episode is never skipped by time.
		behind := i < start-1
		c.skipDue[i] = behind && !p.in.Now.Before(since.Add(skipAfter))
		c.skipped[i] = w.skippedNow() || c.skipDue[i]
		c.skipWait[i] = behind && !c.skipped[i]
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
// longer needs its last episode. Noted, not changed: a member who watches
// the finale first counts as done with it, as §7 is written.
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
	// KeepSync: the watch rules let it go, but no fresh binge_sync
	// snapshot of every required member backs it yet (§5, §10).
	KeepSync = "sync"
	// KeepUnavailable: an offload would make Cinema drop the title's watch
	// history (a Cinema without the offload feature).
	KeepUnavailable = "offload_unavailable"
)

// Verdict is the watch rules' answer for one ready episode (ADR 0033 §5).
type Verdict struct {
	// Started: an active member has watched it. An episode nobody has
	// watched yet is simply ready, ahead of the group, never a candidate.
	Started bool
	// Offloadable: every watch rule lets it go. Reason is "" exactly then.
	Offloadable bool
	Reason      string
	WaitingFor  []string
}

// Keep answers whether the watch rules of §5 let a ready episode go. The
// rules that need the file's origin (the plan acquired it) and the
// binge_sync snapshot are Offloads'.
func (p Plan) Keep(e Ep, holds []Hold) Verdict {
	i, ok := p.index[e]
	if !ok || p.Active == 0 {
		// A dormant plan offloads nothing: an empty member set must not
		// read as "everyone has watched".
		return Verdict{}
	}
	var v Verdict
	allSkipWait := true
	waitUntil := time.Time{}
	for _, c := range p.sortedMembers() {
		if c.m.State != MemberActive {
			continue
		}
		if c.watched[i] {
			v.Started = true
			if !c.required(i) {
				continue
			}
			// Each required watcher's own wait (§5): a mark waits an hour
			// even when someone else's playback came later. An unknown
			// source waits like a mark, the safe side.
			w := c.m.Watches[e]
			wait := p.in.Policy.WaitMark
			if w.Source == "playback" {
				wait = p.in.Policy.WaitPlayback
			}
			if until := w.Watched.Add(wait); until.After(waitUntil) {
				waitUntil = until
			}
			continue
		}
		if c.required(i) {
			v.WaitingFor = append(v.WaitingFor, c.m.UserID)
			allSkipWait = allSkipWait && c.skipWait[i]
		}
	}
	switch {
	case !v.Started:
		v.WaitingFor = nil
		return v
	case len(v.WaitingFor) > 0 && allSkipWait:
		v.Reason = KeepSkipWait
	case len(v.WaitingFor) > 0:
		v.Reason = KeepWaitingFor
	case p.trailIdx < 0 || i > p.trailIdx-p.in.Policy.KeepAfter:
		v.Reason = KeepAfter
	case p.inProgress(e):
		v.Reason = KeepInProgress
	case held(e, holds, p.in.Now) || p.departedHolds(e):
		v.Reason = KeepHeld
	case p.in.Now.Before(waitUntil):
		v.Reason = KeepWait
	default:
		v.Offloadable = true
	}
	return v
}

func (p Plan) inProgress(e Ep) bool {
	for _, c := range p.members {
		if c.m.Watches[e].InProgress() {
			return true
		}
	}
	return false
}

// LeaveGrace is how long an episode someone was part-way through when they
// left stays held for them (§5). Curator hears nothing more about them by
// name; Cinema's anonymous `holder` takes over from this. A current Cinema
// sends it just ahead of the leave, an older one on its next pass (every 5
// minutes).
const LeaveGrace = time.Hour

// departedHolds reports whether someone no longer in the plan is part-way
// through e by the last events Curator had for them. A person who left is
// covered for LeaveGrace, until their holder arrives. A person the owner
// removed stays a member in Cinema, which sends no holder for them and
// still names their events here, so those events hold and release the
// episode, as long as any non-member's hold would last, or until they leave
// there too.
func (p Plan) departedHolds(e Ep) bool {
	for _, m := range p.in.Members {
		w := m.Watches[e]
		if m.State == MemberActive || m.State == MemberPaused || !w.InProgress() {
			continue
		}
		var until time.Time
		switch {
		case !m.GoneAt.IsZero():
			until = m.GoneAt.Add(LeaveGrace)
		case !m.LeftAt.IsZero():
			until = w.Started.Add(HoldFor)
		}
		if p.in.Now.Before(until) {
			return true
		}
	}
	return false
}

func held(e Ep, holds []Hold, now time.Time) bool {
	for _, h := range holds {
		if h.Ep == e && !h.Finished && now.Before(h.LastAt.Add(HoldFor)) {
			return true
		}
	}
	return false
}

// Snapshot is one member's latest binge_sync entry (§10).
type Snapshot struct {
	ReceivedAt time.Time
	Watched    map[Ep]bool
	// Skipped is what they skipped and have not taken back or watched.
	Skipped map[Ep]bool
	// InProgress is what they are part-way through, a rewatch included.
	InProgress map[Ep]bool
}

// SnapshotFresh is how old a member's snapshot entry may be for an offload
// to rely on it (§5).
const SnapshotFresh = time.Hour

// SnapshotAgrees reports whether the snapshot backs the event state for e.
// Every active member whose `from` covers it must have a snapshot entry
// under an hour old that says the same as the applied events:
//
//   - it lists the episode watched, for a member who watched it;
//   - for one the episode no longer waits for, it lists the episode skipped,
//     or watched, or (a skip by time, §3) a watch of a later episode.
//     Without this a skip taken back would still let the episode go.
//
// And no member may be rewatching it (rewatched). A missing or stale entry,
// or any disagreement, means no (§5, §10). Offloads requires it together with
// Keep's Offloadable.
func (p Plan) SnapshotAgrees(e Ep, snaps map[string]Snapshot) bool {
	i, ok := p.index[e]
	if !ok || p.Active == 0 || p.rewatched(e, snaps) {
		return false
	}
	for _, c := range p.members {
		s, ok := snaps[c.m.UserID]
		if c.m.State != MemberActive || i < c.fromIdx {
			continue
		}
		if !ok || !p.in.Now.Before(s.ReceivedAt.Add(SnapshotFresh)) {
			return false
		}
		switch {
		case s.Watched[e] && (c.watched[i] || c.skipped[i]):
		case !c.watched[i] && c.skipped[i] && (s.Skipped[e] || c.skipDue[i] && p.watchedPast(i, s)):
		default:
			return false
		}
	}
	return true
}

// rewatched reports whether a member's entry, paused members included, lists
// e both watched and in progress: a rewatch whose `started` can still be on
// its way when the snapshot arrives. In progress alone is not enough: Cinema
// keeps that for an episode someone once began and never finished, with no
// age, which would keep a file nobody is waiting for.
func (p Plan) rewatched(e Ep, snaps map[string]Snapshot) bool {
	for _, c := range p.members {
		if s := snaps[c.m.UserID]; s.InProgress[e] && s.Watched[e] {
			return true
		}
	}
	return false
}

// watchedPast reports whether the snapshot lists a watch of an episode after
// index i, which is what lets a skip by time apply (§3).
func (p Plan) watchedPast(i int, s Snapshot) bool {
	return slices.ContainsFunc(p.eps[i+1:], func(e Episode) bool { return s.Watched[e.Ep] })
}

// PlanFile is one file of the show on disk: whether it carries this plan's
// id (§8) and the episodes it covers. An episode outside the plan's regular
// episodes (a special, or one Curator cannot place) is the zero Ep.
type PlanFile struct {
	ID       int64
	Plan     bool
	Episodes []Ep
}

// OffloadGroup is one plan offload: episodes sharing files, every one of
// them let go, and the files that cover them.
type OffloadGroup struct {
	Episodes []Ep
	Files    []int64
}

// Offloads is §5's answer for the plan's files on disk.
type Offloads struct {
	// Groups go now, in air order of their first episode.
	Groups []OffloadGroup
	// Sync names the episodes the watch rules let go that Curator's
	// binge_sync snapshot does not back yet (missing, an hour old, or
	// disagreeing): kept, with reason `sync`, until one does.
	Sync map[Ep]bool
	// Pending: a plan file that cannot go yet will once something bounded
	// passes — a wait, a skip not yet due, a non-member's hold or a snapshot
	// — so a complete plan does not end yet (§7).
	Pending bool
	// Unavailable says why no plan offload can run at all (a Cinema that
	// would drop the watch history); "" when they can. The service fills it.
	Unavailable string
}

// Goes reports whether e is in one of the groups that go now.
func (o Offloads) Goes(e Ep) bool {
	for _, g := range o.Groups {
		if slices.Contains(g.Episodes, e) {
			return true
		}
	}
	return false
}

// Offloads decides which of the plan's files go behind the trail (§5). An
// episode is offloaded only when:
//
//   - every file of it on disk carries this plan's id: a file that was in the
//     library already, came from another grab, or replaced the plan's by an
//     upgrade or a Re-acquire is never the plan's to delete;
//   - Keep lets it go (watched by everyone required, behind the trail by
//     keep_after, the wait passed, nobody holding it);
//   - SnapshotAgrees: a fresh binge_sync entry of every required member
//     backs the event state;
//   - every other episode on each of its files qualifies too (a
//     multi-episode file goes whole or not at all).
//
// A plan with no active member offloads nothing (Keep).
func (p Plan) Offloads(files []PlanFile, holds []Hold, snaps map[string]Snapshot) Offloads {
	out := Offloads{Sync: map[Ep]bool{}}
	byEp := map[Ep][]int{}
	for i, f := range files {
		for _, e := range f.Episodes {
			byEp[e] = append(byEp[e], i)
		}
	}
	goes, eventual := map[Ep]bool{}, map[Ep]bool{}
	for _, e := range p.eps {
		if !e.Ready || len(byEp[e.Ep]) == 0 {
			continue
		}
		owned := true
		for _, i := range byEp[e.Ep] {
			owned = owned && files[i].Plan
		}
		if !owned {
			continue
		}
		v := p.Keep(e.Ep, holds)
		switch {
		case v.Offloadable && p.SnapshotAgrees(e.Ep, snaps):
			goes[e.Ep], eventual[e.Ep] = true, true
		case v.Offloadable:
			// A rewatch has no end Curator can count on, so, as with
			// KeepInProgress, a complete plan does not wait for it.
			out.Sync[e.Ep] = true
			if !p.rewatched(e.Ep, snaps) {
				eventual[e.Ep] = true
			}
		case v.Reason == KeepWait || v.Reason == KeepSkipWait || v.Reason == KeepHeld:
			eventual[e.Ep] = true
		}
	}
	wholeFiles(files, eventual)
	for e := range goes {
		if !eventual[e] {
			delete(goes, e)
		}
	}
	wholeFiles(files, goes)
	for e := range eventual {
		if !goes[e] {
			out.Pending = true
		}
	}
	done := map[Ep]bool{}
	for _, e := range p.eps {
		if !goes[e.Ep] || done[e.Ep] {
			continue
		}
		var g OffloadGroup
		seen := map[int]bool{}
		queue := []Ep{e.Ep}
		done[e.Ep] = true
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			g.Episodes = append(g.Episodes, cur)
			for _, i := range byEp[cur] {
				if seen[i] {
					continue
				}
				seen[i] = true
				g.Files = append(g.Files, files[i].ID)
				for _, o := range files[i].Episodes {
					if goes[o] && !done[o] {
						done[o] = true
						queue = append(queue, o)
					}
				}
			}
		}
		slices.SortFunc(g.Episodes, Ep.Compare)
		slices.Sort(g.Files)
		out.Groups = append(out.Groups, g)
	}
	return out
}

// wholeFiles drops from set every episode on a file that also covers an
// episode outside it, until no file is split: a multi-episode file goes only
// when every episode on it qualifies.
func wholeFiles(files []PlanFile, set map[Ep]bool) {
	for changed := true; changed; {
		changed = false
		for _, f := range files {
			in, split := false, false
			for _, e := range f.Episodes {
				if set[e] {
					in = true
				} else {
					split = true
				}
			}
			if !in || !split {
				continue
			}
			for _, e := range f.Episodes {
				if set[e] {
					delete(set, e)
					changed = true
				}
			}
		}
	}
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

// MustAdmit is the next episode, when aired and in the window, of each
// member the trail waits for (Behind: those the episode after the trail
// still waits for), in admission order. Only these are admitted even when
// the plan is at its budget, so a budget filled by the trail-to-lead span
// can never deadlock: the members holding the trail can always move it
// (decided during build, amending ADR 0033 §6). The lead gets no such
// exemption, so at the budget it stalls (§3) instead of creeping one
// episode at a time past it. Never admitted at the store's floor. The rest
// of Window is admitted only within the budget.
func (p Plan) MustAdmit() []Ep {
	waited := map[Ep]bool{}
	for _, id := range p.Behind {
		c, ok := p.members[id]
		if ok && c.m.State == MemberActive && c.nextIdx < len(p.eps) {
			waited[p.eps[c.nextIdx].Ep] = true
		}
	}
	var out []Ep
	for _, e := range p.Window {
		if waited[e] {
			out = append(out, e)
		}
	}
	return out
}

// Priority is the Runner priority the plan wants for an episode's grab
// (§9): 100 when it is an active member's next episode, 50 for the rest of
// the window and backfill. Never 900. Only window episodes are admitted, so
// only they are asked about.
func (p Plan) Priority(e Ep) int {
	for _, c := range p.members {
		if c.m.State == MemberActive && c.nextIdx < len(p.eps) && p.eps[c.nextIdx].Ep == e {
			return downloadpriority.VeryHigh
		}
	}
	return downloadpriority.High
}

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
	// WaitingJoin: an owner-opened plan nobody is in yet, or any more,
	// waits for a user of its Cinema to join.
	WaitingJoin = "join"
)

// Waiting answers the budget's waiting reason (§3, §6). At the budget, when
// the members are spread further apart than one member's window plus what
// is kept behind it, the span from trail to lead is what fills the budget:
// the plan waits for the group, naming the members the episode after the
// trail still waits for, rather than for space.
func (p Plan) Waiting(u Usage) (reason string, waitingFor []string) {
	if u.Budget <= 0 || p.Active == 0 || u.Used+u.Next <= u.Budget {
		return WaitingNone, nil
	}
	if p.Active > 1 && p.Spread > p.in.Policy.Lookahead+p.in.Policy.KeepAfter && len(p.Behind) > 0 {
		return WaitingGroup, p.Behind
	}
	return WaitingSpace, nil
}

// Clock is one member's pause clock (§4): time accumulated while an episode
// they need was ready, since their last activity. Ticked is when it last
// counted while running (zero when stopped).
type Clock struct {
	Accumulated  time.Duration
	Ticked       time.Time
	LastActivity time.Time
}

// Advance moves the clock to now. Newer activity resets it; it runs only
// while running is true. One step counts at most maxStep (0 = no cap), so a
// stretch while Curator was down, and so not looking, never counts toward a
// pause.
func (c Clock) Advance(activity time.Time, running bool, now time.Time, maxStep time.Duration) Clock {
	if activity.After(c.LastActivity) {
		c = Clock{LastActivity: activity}
	}
	if !c.Ticked.IsZero() {
		c.Accumulated += step(now.Sub(c.Ticked), maxStep)
	}
	c.Ticked = time.Time{}
	if running {
		c.Ticked = now
	}
	return c
}

func step(d, maxStep time.Duration) time.Duration {
	if d < 0 {
		return 0
	}
	if maxStep > 0 && d > maxStep {
		return maxStep
	}
	return d
}

// Due reports whether the member has reached the pause.
func (c Clock) Due(pauseDays int) bool {
	return c.Accumulated >= time.Duration(pauseDays)*24*time.Hour
}

// PausesAt is when the member will be paused if the clock keeps running;
// false while it is stopped, since then it may never happen.
func (c Clock) PausesAt(pauseDays int) (time.Time, bool) {
	if c.Ticked.IsZero() {
		return time.Time{}, false
	}
	return c.Ticked.Add(time.Duration(pauseDays)*24*time.Hour - c.Accumulated), true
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
	// EndOffloadUnavailable: complete, and ended without offloading because
	// Cinema, read at that moment, would drop offloaded titles' watch
	// history (§7).
	EndOffloadUnavailable = "offload_unavailable"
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
	// Open: the owner turned binge on for the show (OpenJoin). Only the owner
	// ends it, by turning binge off, or completion does: it is never ended
	// for having no members or for dormancy (§2, §7).
	Open bool
	// Accepted: some member has been active at least once. Until then the
	// dormancy clocks do not run.
	Accepted     bool
	Complete     bool
	CaughtUp     bool
	DormantSince time.Time
	// Settled: no plan offload is still due. Complete becomes ended once it
	// holds (§7).
	Settled bool
	// OffloadUnavailable: Settled only because Cinema, read fresh, cannot
	// keep offloaded titles' watch history; the plan ends saying so.
	OffloadUnavailable bool
	Now                time.Time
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
	case l.Active+l.Paused == 0 && !l.Open:
		return Transition{State: StateEnded, EndReason: EndNoMembers}
	case l.State == StatePending:
		return t
	case l.Active == 0 && (!l.Accepted || l.Paused == 0):
		return Transition{State: StateDormant}
	case l.Active == 0:
		since := l.DormantSince
		if since.IsZero() {
			since = l.Now
		}
		dormant := l.Now.Sub(since)
		if dormant >= DormantEnd && !l.Open {
			return Transition{State: StateEnded, EndReason: EndDormant}
		}
		return Transition{State: StateDormant, DormantSince: since, Prompt: dormant >= DormantPrompt}
	case l.Complete:
		if l.State == StateComplete && l.Settled {
			if l.OffloadUnavailable {
				return Transition{State: StateEnded, EndReason: EndOffloadUnavailable}
			}
			return Transition{State: StateEnded, EndReason: EndComplete}
		}
		return Transition{State: StateComplete}
	case l.CaughtUp:
		return Transition{State: StateCaughtUp}
	default:
		return Transition{State: StateActive}
	}
}
