package acquisition

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/pjunod/monarr/internal/domain"
	"github.com/pjunod/monarr/internal/domain/acquisitionplan"
	"github.com/pjunod/monarr/internal/domain/format"
	"github.com/pjunod/monarr/internal/domain/hdr"
	"github.com/pjunod/monarr/internal/domain/parser"
	"github.com/pjunod/monarr/internal/domain/quality"
	"github.com/pjunod/monarr/internal/infra/sqlite"
	"github.com/pjunod/monarr/internal/ports"
)

const SeasonSearchJobKind = "acquisition.season"

type discoveryScope struct {
	IndexerID int64
	EpisodeID int64
	Queries   []domain.SearchQuery
	Query     int
	Offset    int
	Pages     int
	Complete  bool
	Reasons   []string
	Failures  int
	RetryAt   time.Time
	Degraded  bool
	// ExcludedUntil is set only when the comparison decided without this
	// indexer because it was backing off: when it can be asked again.
	ExcludedUntil time.Time `json:",omitempty"`
}
type seasonCheckpoint struct {
	Fingerprint string `json:"fingerprint"`
	Deep        bool   `json:"deep"`
	Version     int    `json:"version"`
	ItemID      int64  `json:"itemId"`
	CopyID      int64  `json:"copyId"`
	Season      int    `json:"season"`
	Trigger     string `json:"trigger"`
	// Manual records that a person asked for this comparison and is waiting
	// on it. It travels in the job payload because the search runs later, on
	// a worker, long after the request context that knew who asked is gone;
	// it decides which request allowance the comparison is charged to.
	Manual bool `json:"manual,omitempty"`
	// A generation distinguishes a fresh button press from the manual epoch
	// this worker is consuming. It prevents a checkpoint from erasing a request.
	ManualGeneration   int64                           `json:"manualGeneration,omitempty"`
	ReplacementOrigin  *sqlite.SeasonReplacementOrigin `json:"replacementOrigin,omitempty"`
	BackgroundPriority int64                           `json:"backgroundPriority,omitempty"`
	// ReplanGeneration counts failed grabs that asked this season to be
	// compared again. A queued comparison parked for its next discovery
	// epoch is made due at once, and one already running reruns when it
	// finishes, so a failed release is replaced now rather than at the next
	// epoch (field report 2026-11-02: Dexter: Resurrection S01 waited a day).
	ReplanGeneration int64 `json:"replanGeneration,omitempty"`
	// manualSpent is set in memory when this run has ended the manual epoch
	// (see endManualEpoch), so the save that follows does not re-adopt a
	// promotion it has just consumed.
	manualSpent        bool
	OriginalDownloadID int64            `json:"originalDownloadId,omitempty"`
	SearchRetryCount   int              `json:"searchRetryCount,omitempty"`
	Revision           int64            `json:"revision"`
	Started            time.Time        `json:"started"`
	Deadline           time.Time        `json:"deadline"`
	IntrinsicPartial   bool             `json:"intrinsicPartial"`
	SchedulingDeferred bool             `json:"schedulingDeferred"`
	Scopes             []discoveryScope `json:"scopes"`
	Releases           []ports.Release  `json:"releases"`
	Stage              string           `json:"stage"`
	CooldownUntil      time.Time        `json:"cooldownUntil"`
	// DeepSince is when episodes already on disk last had searches of their
	// own (a Deep comparison), or when this want set was first compared.
	DeepSince time.Time `json:"deepSince,omitzero"`
	// SlotReleased marks a started comparison that has waited without
	// progress for longer than slotReleaseAfter. It keeps its evidence
	// (Started, Scopes, Releases) but no longer holds the admission slot;
	// when it runs again it claims the slot before going on.
	SlotReleased bool `json:"slotReleased,omitempty"`
	// SlotWaiting marks a released comparison that is ready to go on and
	// waits only for the slot. It goes before comparisons not yet started.
	SlotWaiting bool `json:"slotWaiting,omitempty"`
	// WaitingSince is when this comparison last deferred after making
	// progress: several short waits in a row count as one long one.
	WaitingSince time.Time `json:"waitingSince,omitzero"`
}

// resetSlot clears the admission slot state of a checkpoint whose evidence
// is being discarded.
func (p *seasonCheckpoint) resetSlot() {
	p.SlotReleased, p.SlotWaiting, p.WaitingSince = false, false, time.Time{}
}

func seasonJobKey(item, copy int64, season int) string {
	return fmt.Sprintf("season:%d:%d:%d", item, copy, season)
}

// A comparison independently queued for this season retains its own
// authority. Never give a failed attempt ownership of that existing job.
func (p seasonCheckpoint) jobKey() string {
	key := seasonJobKey(p.ItemID, p.CopyID, p.Season)
	if p.ReplacementOrigin == nil {
		return key
	}
	return fmt.Sprintf("%s:replacement:%d:%s", key, p.ReplacementOrigin.DownloadID, p.ReplacementOrigin.GenerationKey)
}

// seasonCooldown spaces out unattended repeats of a comparison that completed
// with an unchanged want set. manualSeasonCooldown is the much shorter spacing
// for a person repeating their own request: long enough that a second press
// does not re-spend the allowance on the comparison that just finished, short
// enough that the button is never a no-op for days.
const (
	seasonCooldown       = 7 * 24 * time.Hour
	manualSeasonCooldown = 10 * time.Minute
	// deepComparisonEvery is how often a season's comparison also searches
	// one by one for episodes already on disk. The rest rely on the season
	// query, which returns their releases too.
	deepComparisonEvery = 7 * 24 * time.Hour
)

// What enqueueSeasonStatus did with a request.
const (
	seasonQueued      = "queued"
	seasonNothingToDo = ""
	seasonCompared    = SkipComparedRecently
)

// seasonTriggerFailedAcquisition marks a comparison requested because a grab
// for this season failed and its release was blocklisted.
const seasonTriggerFailedAcquisition = "failed_acquisition"

func (s *Service) enqueueSeason(ctx context.Context, item, copy int64, season int, trigger string, missing bool) error {
	_, err := s.enqueueSeasonStatus(ctx, item, copy, season, trigger, missing)
	return err
}

// enqueueSeasonStatus queues a season comparison and says whether it did, so
// a caller answering a person never reports "queued" for a request it dropped.
func (s *Service) enqueueSeasonStatus(ctx context.Context, item, copy int64, season int, trigger string, missing bool) (string, error) {
	return s.enqueueSeasonComparison(ctx, seasonCheckpoint{
		Version: 1, ItemID: item, CopyID: copy, Season: season, Trigger: trigger, Manual: manualSearch(ctx),
	}, missing)
}

func (s *Service) enqueueSeasonComparison(ctx context.Context, p seasonCheckpoint, missing bool) (string, error) {
	if err := s.db.CheckSeasonReplacementOrigin(ctx, p.ReplacementOrigin); errors.Is(err, sqlite.ErrParentDispositionRequested) {
		return seasonNothingToDo, nil
	} else if err != nil {
		return seasonNothingToDo, err
	}
	key := p.jobKey()
	_, pack, profile, targets, _, e := s.seasonSnapshot(ctx, p)
	if e != nil {
		return seasonNothingToDo, e
	}
	if len(targets) == 0 {
		return seasonNothingToDo, nil
	}
	p.Fingerprint = discoveryFingerprint(pack, profile, targets)
	var previous string
	if e = s.db.R.QueryRowContext(ctx, `SELECT payload FROM jobs WHERE kind=? AND dedupe_key=? AND state='done' ORDER BY id DESC LIMIT 1`, SeasonSearchJobKind, key).Scan(&previous); e == nil {
		var old seasonCheckpoint
		if json.Unmarshal([]byte(previous), &old) == nil && old.Fingerprint == p.Fingerprint {
			// The week-long cooldown stops unattended passes repeating a
			// comparison that just completed. A person pressing the button is
			// asking for it again on purpose, so that cooldown does not apply
			// to them; only their own request, completed minutes ago, does.
			// A failed grab is new evidence, not a repeat: the release the
			// last comparison chose is now blocklisted.
			// The backlog pass is the one that searches everything wanted, twice
			// a day, so the cooldown does not apply to it either.
			if p.Trigger != seasonTriggerBacklog && p.Trigger != "rss_improvement" && p.Trigger != seasonTriggerFailedAcquisition && !old.CooldownUntil.IsZero() {
				until := old.CooldownUntil
				if p.Manual {
					until = time.Time{}
					if old.Manual {
						until = old.CooldownUntil.Add(manualSeasonCooldown - seasonCooldown)
					}
				}
				if time.Now().Before(until) {
					return seasonCompared, nil
				}
			}
			p.DeepSince = old.DeepSince
			if p.DeepSince.IsZero() {
				p.DeepSince = old.Started // written before DeepSince existed
			}
			p.Deep = !p.DeepSince.IsZero() && time.Since(p.DeepSince) >= deepComparisonEvery
		}
	}
	if p.Deep || p.DeepSince.IsZero() {
		p.DeepSince = time.Now()
	}
	priority := int64(110)
	// The backlog queues missing and upgradable seasons in the order their
	// turns come; ranking one above the other would undo that.
	if missing && p.Trigger != seasonTriggerBacklog {
		priority = 50
	}
	p.BackgroundPriority = priority
	if p.Manual {
		priority = domain.JobPriorityInteractive
		p.ManualGeneration = 1
	}
	raw, _ := json.Marshal(p)
	job := domain.Job{Kind: SeasonSearchJobKind, Payload: string(raw), DedupeKey: key, Priority: priority, MaxAttempts: 3}
	_, err := s.db.EnqueueJob(ctx, job)
	// The write-side queue fence can revoke authority after the read above.
	if p.ReplacementOrigin != nil && errors.Is(err, sql.ErrNoRows) {
		return seasonNothingToDo, nil
	}
	if errors.Is(err, sqlite.ErrDuplicateJob) && !p.Manual && p.Trigger == seasonTriggerFailedAcquisition {
		// The season already has a comparison queued or running. Merging
		// into it silently kept a comparison parked for its next discovery
		// epoch (up to a day) parked: the replacement waited behind nothing.
		now := time.Now().UnixMilli()
		res, e := s.db.W.ExecContext(ctx, `UPDATE jobs SET payload=json_set(payload,
                '$.replanGeneration',COALESCE(json_extract(payload,'$.replanGeneration'),0)+1),
                priority=min(priority,?), run_after=min(run_after,?), updated_at=?
                WHERE kind=? AND dedupe_key=? AND state IN ('queued','leased')`,
			priority, now, now, SeasonSearchJobKind, key)
		if e != nil {
			return seasonQueued, e
		}
		if n, e := res.RowsAffected(); e == nil && n == 0 {
			// The comparison finished between the insert and this update:
			// nothing holds the key any more, so queue the request itself.
			_, err = s.db.EnqueueJob(ctx, job)
			if p.ReplacementOrigin != nil && errors.Is(err, sql.ErrNoRows) {
				return seasonNothingToDo, nil
			}
			if errors.Is(err, sqlite.ErrDuplicateJob) {
				err = nil
			}
			return seasonQueued, err
		}
		return seasonQueued, nil
	}
	if err == nil {
		// Only the newest comparison of a season is ever read again. With one
		// every pass, the evidence of the older ones would pile up until the
		// job queue's retention removes them.
		if _, e := s.db.W.ExecContext(ctx, `UPDATE jobs SET payload='{}' WHERE kind=? AND dedupe_key=? AND state='done' AND payload!='{}'`,
			SeasonSearchJobKind, key); e != nil {
			s.log.Warn("season: old evidence not cleared", "err", e)
		}
	}
	if errors.Is(err, sqlite.ErrDuplicateJob) {
		if p.Trigger == seasonTriggerBacklog {
			// A comparison parked for its next epoch has finished this one:
			// the pass is that next epoch. An indexer still backing off is
			// left out again, as it was before.
			now := time.Now()
			_, err = s.db.W.ExecContext(ctx, `UPDATE jobs SET run_after=?, updated_at=?,
				payload=CASE WHEN COALESCE(json_extract(payload,'$.deepSince'),'')<? THEN
					json_set(payload,'$.deep',json('true'),'$.deepSince',?) ELSE payload END
				WHERE kind=? AND dedupe_key=? AND state='queued' AND run_after>? AND substr(last_error,1,length(?))=?`,
				now.UnixMilli(), now.UnixMilli(), now.Add(-deepComparisonEvery).UTC().Format(time.RFC3339Nano), now.UTC().Format(time.RFC3339Nano),
				SeasonSearchJobKind, key, now.UnixMilli(), waitingForEpoch, waitingForEpoch)
			return seasonQueued, err
		}
		if p.Manual {
			// The season is already queued, typically parked until the
			// automatic allowance frees up. Promote that job instead of
			// dropping the request: mark it manual and make it due now. A
			// job a worker holds right now is marked too; the worker adopts
			// the mark at its next checkpoint and reruns at once instead of
			// parking on the automatic allowance (see handleSeasonSearch).
			now := time.Now().UnixMilli()
			_, err = s.db.W.ExecContext(ctx, `UPDATE jobs SET payload=json_set(payload,
                '$.manual',json('true'),
                '$.manualGeneration',COALESCE(json_extract(payload,'$.manualGeneration'),0)+1,
                '$.backgroundPriority',COALESCE(json_extract(payload,'$.backgroundPriority'),?)),
                priority=?, run_after=min(run_after,?), updated_at=?
                WHERE kind=? AND dedupe_key=? AND state IN ('queued','leased')`,
				p.BackgroundPriority, domain.JobPriorityInteractive, now, now, SeasonSearchJobKind, key)
			return seasonQueued, err
		}
		return seasonQueued, nil
	}
	return seasonQueued, err
}
func RegisterSeasonSearchJobs[H ~func(context.Context, domain.Job) error](s *Service, register func(string, H) error) error {
	return register(SeasonSearchJobKind, H(s.handleSeasonSearch))
}
func (s *Service) seasonSnapshot(ctx context.Context, p seasonCheckpoint) (domain.MediaItem, domain.SeasonWantable, quality.Profile, []domain.EpisodeWantable, bool, error) {
	item, err := s.db.GetMediaItemFull(ctx, p.ItemID)
	if err != nil {
		return item, domain.SeasonWantable{}, quality.Profile{}, nil, false, err
	}
	var cp *domain.MediaCopy
	if p.CopyID != 0 {
		for i := range item.Copies {
			if item.Copies[i].ID == p.CopyID {
				cp = &item.Copies[i]
				break
			}
		}
		if cp == nil || !cp.Monitored {
			return item, domain.SeasonWantable{}, quality.Profile{}, nil, false, fmt.Errorf("copy unavailable")
		}
	}
	w, err := s.targetCopy(ctx, item, p.Season, 0, cp)
	if err != nil {
		return item, domain.SeasonWantable{}, quality.Profile{}, nil, false, err
	}
	pack, ok := w.(domain.SeasonWantable)
	if !ok {
		return item, pack, quality.Profile{}, nil, false, fmt.Errorf("not a series season")
	}
	profile, err := s.db.GetProfile(ctx, pack.ProfileID())
	if err != nil {
		return item, pack, profile, nil, false, err
	}
	if item.BingeMode() {
		// A binge-mode show is acquired by its plan's target worker alone,
		// episode by episode and a pack only within the budget (ADR 0033 §8):
		// the season planner has nothing to compare for it.
		return item, pack, profile, nil, false, nil
	}
	eligiblePack := p.Season > 0 && pack.Monitored() && len(pack.Episodes) > 1
	today := time.Now().UTC().Format(time.DateOnly)
	var targets []domain.EpisodeWantable
	aired := map[int64]bool{}
	for _, season := range item.Seasons {
		if season.Number != p.Season {
			continue
		}
		for _, e := range season.Episodes {
			if e.Monitored && !e.Offloaded() && e.AirDate != "" && e.AirDate <= today {
				aired[e.ID] = true
			}
			if !e.Monitored || e.Offloaded() || e.AirDate == "" || e.AirDate > today {
				eligiblePack = false
			}
		}
	}
	for _, e := range pack.Episodes {
		if aired[e.EpisodeID] && e.Monitored() && wants(profile, e) && len(s.notInFlight(ctx, []domain.Wantable{e})) > 0 {
			if capped, _ := s.regrabCapped(ctx, e); !capped {
				targets = append(targets, e)
			}
		}
	}
	rows, err := s.db.ListDownloadReservations(ctx)
	if err != nil {
		return item, pack, profile, nil, false, err
	}
	for _, dl := range rows {
		if dl.MediaItemID == p.ItemID && dl.CopyID == p.CopyID && dl.Season == p.Season && (persistedDownloadHeld(dl.RunnerControl) || len(dl.WantableIDs) == 0) {
			eligiblePack = false
		}
	}
	return item, pack, profile, targets, eligiblePack, nil
}
func (s *Service) saveSeasonCheckpoint(ctx context.Context, j domain.Job, p seasonCheckpoint) error {
	// Payload and scheduling class are saved together. Storage preserves a
	// newer manual generation even when this worker ends its older epoch.
	raw, err := json.Marshal(p)
	if err != nil {
		return err
	}
	return s.db.UpdateJobCheckpoint(ctx, j.ID, j.LeaseOwner, string(raw), p.manualSpent, s.seasonBackgroundPriority(j, p))
}

func (s *Service) seasonBackgroundPriority(j domain.Job, p seasonCheckpoint) int64 {
	background := p.BackgroundPriority
	if background <= 0 {
		background = j.Priority
		if background <= 0 {
			background = 110
		}
	}
	return background
}

// seasonReplanRequested reports whether a failed grab asked for a fresh
// comparison after this run claimed its checkpoint.
func (s *Service) seasonReplanRequested(ctx context.Context, jobID int64, started seasonCheckpoint) bool {
	var generation int64
	err := s.db.R.QueryRowContext(ctx, `SELECT COALESCE(json_extract(payload,'$.replanGeneration'),0) FROM jobs WHERE id=?`, jobID).Scan(&generation)
	return err == nil && generation > started.ReplanGeneration
}

func (s *Service) seasonJobPromoted(ctx context.Context, jobID int64, started seasonCheckpoint) bool {
	var manual bool
	var generation int64
	err := s.db.R.QueryRowContext(ctx, `SELECT COALESCE(json_extract(payload,'$.manual'),0),
        COALESCE(json_extract(payload,'$.manualGeneration'),0) FROM jobs WHERE id=?`, jobID).Scan(&manual, &generation)
	return err == nil && manual && (!started.Manual || generation > started.ManualGeneration)
}

// endManualEpoch returns the checkpoint to unattended work. Manual covers the
// comparison a person asked for; the reruns the job schedules for itself
// afterwards (a new epoch after an incomplete comparison, a refresh after the
// evidence expired) are nobody waiting, and must not keep spending the
// allowance reserved for people.
func (p *seasonCheckpoint) endManualEpoch() {
	p.Manual, p.manualSpent = false, true
}

// feasibleFinishManual forecasts a manual comparison. Manual requests draw on
// one pool — the interactive reserve, then headroom, then unspent search
// capacity — with no twelve-hour share, so that pool and its own usage are
// what the forecast must simulate; forecasting it against the automatic
// share admits comparisons that cannot finish and defers ones that can.
func feasibleFinishManual(now time.Time, b sqlite.IndexerBudget, day []time.Time, requests int, duration time.Duration) time.Time {
	pool := sqlite.IndexerBudget{Unlimited: b.Unlimited, Search: b.Interactive + b.Headroom + b.Search}
	return forecastFinish(now, pool, false, day, nil, requests, duration)
}

// feasibleFinish simulates rolling token releases and serial request durations.
// Conservative two-page query bounds reserve one hour before evidence expiry.
func feasibleFinish(now time.Time, b sqlite.IndexerBudget, day, half []time.Time, requests int, duration time.Duration) time.Time {
	return forecastFinish(now, b, true, day, half, requests, duration)
}

func forecastFinish(now time.Time, b sqlite.IndexerBudget, halfShare bool, day, half []time.Time, requests int, duration time.Duration) time.Time {
	if b.Unlimited {
		return now.Add(time.Duration(max(0, requests)) * duration)
	}
	halfCap := (b.Search + 1) / 2
	if !halfShare {
		halfCap = b.Search + 1 // never binding
	}
	at := now
	d := slices.Clone(day)
	h := slices.Clone(half)
	for n := 0; n < requests; n++ {
		for {
			d = slices.DeleteFunc(d, func(t time.Time) bool { return !t.After(at) })
			h = slices.DeleteFunc(h, func(t time.Time) bool { return !t.After(at) })
			if len(d) < b.Search && len(h) < halfCap {
				break
			}
			next := at.Add(25 * time.Hour)
			if len(d) >= b.Search && len(d) > 0 && d[0].Before(next) {
				next = d[0]
			}
			if len(h) >= halfCap && len(h) > 0 && h[0].Before(next) {
				next = h[0]
			}
			if b.Search == 0 {
				return next
			}
			at = next
		}
		d = append(d, at.Add(24*time.Hour))
		h = append(h, at.Add(12*time.Hour))
		slices.SortFunc(d, func(a, b time.Time) int { return a.Compare(b) })
		slices.SortFunc(h, func(a, b time.Time) int { return a.Compare(b) })
		at = at.Add(duration)
	}
	return at
}

// handleSeasonSearch runs one step of a season comparison. If a person
// promoted the job while this step was running as unattended work and the
// step ended parked, the park is replaced by an immediate rerun: the next
// step reads the promoted payload and spends the manual allowance.
func (s *Service) handleSeasonSearch(ctx context.Context, j domain.Job) error {
	var started seasonCheckpoint
	_ = json.Unmarshal([]byte(j.Payload), &started)
	err := s.runSeasonSearch(ctx, j)
	if errors.Is(err, sqlite.ErrParentDispositionRequested) {
		// End this comparison even if another failed-grab request marked
		// the lease for replanning while the origin was being deleted.
		return nil
	}
	if errors.Is(err, sqlite.ErrAcquisitionSnapshotChanged) {
		fresh, readErr := s.db.GetJob(ctx, j.ID)
		if readErr != nil {
			return readErr
		}
		var p seasonCheckpoint
		if readErr = json.Unmarshal([]byte(fresh.Payload), &p); readErr != nil {
			return readErr
		}
		p.Fingerprint, p.Stage = "", ""
		p.Revision, p.Started, p.Deadline = 0, time.Time{}, time.Time{}
		p.Scopes, p.Releases = nil, nil
		p.IntrinsicPartial, p.SchedulingDeferred = false, false
		p.CooldownUntil = time.Time{}
		p.resetSlot()
		if readErr = s.saveSeasonCheckpoint(ctx, j, p); readErr != nil {
			return readErr
		}
		return &sqlite.BudgetDeferred{At: time.Now().Add(30 * time.Second), Reason: "library changed during discovery; comparing a fresh acquisition snapshot"}
	}
	var deferred *sqlite.BudgetDeferred
	if errors.As(err, &deferred) && time.Until(deferred.At) > 0 && s.seasonJobPromoted(ctx, j.ID, started) {
		return &sqlite.BudgetDeferred{At: time.Now(), Reason: "promoted to a manual comparison"}
	}
	if (err == nil || errors.As(err, &deferred) && time.Until(deferred.At) > 0) && s.seasonReplanRequested(ctx, j.ID, started) {
		// The evidence this run gathered was consumed by the plan it
		// admitted. Carrying Started into the rerun would park it behind
		// that plan as an open comparison and hold the single admission
		// slot every other season waits on until this download finished.
		if fresh, e := s.db.GetJob(ctx, j.ID); e == nil {
			var p seasonCheckpoint
			if json.Unmarshal([]byte(fresh.Payload), &p) == nil {
				p.Started, p.Scopes, p.Releases, p.Stage, p.Revision = time.Time{}, nil, nil, "", 0
				p.resetSlot()
				if e = s.saveSeasonCheckpoint(ctx, j, p); e != nil {
					return e
				}
			}
		}
		return &sqlite.BudgetDeferred{At: time.Now(), Reason: "a failed grab asked for a fresh comparison"}
	}
	s.settleAdmissionSlot(ctx, j, started, err)
	if !errors.As(err, &deferred) || deferred.Reason != waitingForSlot {
		// Hand the slot on now. Left to its own one-minute retry, a queue of
		// a few hundred seasons would outlast the time between two passes.
		if e := s.db.WakeSeasonWaiter(ctx, SeasonSearchJobKind, waitingForSlot, time.Now().Add(slotHandover)); e != nil {
			s.log.Warn("season admission slot: next comparison not woken", "job", j.ID, "err", e)
		}
	}
	return err
}

// slotReleaseAfter is how long a started comparison may wait without
// progress before it lets the admission slot go. Shorter waits (an indexer
// retry, the stall grace) keep it, so a comparison about to go on is not
// overtaken; a run of short waits counts as one long one.
const slotReleaseAfter = 5 * time.Minute

// slotHandover is how long after a comparison's step the next in line is due:
// long enough for the finished job to be stored as finished.
const slotHandover = time.Second

// waitingForSlot is the deferral reason of a comparison kept out of the
// admission slot. The open-searches projection maps it.
const waitingForSlot = "waiting for admitted season comparison"

// waitingForEpoch is the deferral reason of a comparison that finished without
// some indexer and will run again. The open-searches projection maps it.
const waitingForEpoch = "new discovery epoch after genuine incomplete comparison"

// settleAdmissionSlot records, after a step, whether a started comparison
// keeps the single admission slot. One that has waited without progress for
// longer than slotReleaseAfter lets it go and keeps its checkpoint; without
// it a comparison waiting hours on a backed-off indexer held every other
// season search in the queue (ADR 0024 addendum, 2026-12-08). A failure here
// is logged and leaves the step's outcome alone: the slot is settled again
// after the next step.
func (s *Service) settleAdmissionSlot(ctx context.Context, j domain.Job, before seasonCheckpoint, stepErr error) {
	var deferred *sqlite.BudgetDeferred
	waiting := errors.As(stepErr, &deferred) && time.Until(deferred.At) > 0
	fresh, err := s.db.GetJob(ctx, j.ID)
	if err != nil {
		s.log.Warn("season admission slot: read failed", "job", j.ID, "err", err)
		return
	}
	var p seasonCheckpoint
	if err = json.Unmarshal([]byte(fresh.Payload), &p); err != nil {
		s.log.Warn("season admission slot: read failed", "job", j.ID, "err", err)
		return
	}
	changed := false
	if p.SlotWaiting && (!waiting || deferred.Reason != waitingForSlot) {
		// Ready-and-waiting holds only while the step was kept out by the
		// slot; any other outcome gives up its place.
		p.SlotWaiting, changed = false, true
	}
	if waiting && !p.Started.IsZero() && !p.SlotReleased {
		now := time.Now()
		if p.WaitingSince.IsZero() || seasonProgressed(before, p) {
			p.WaitingSince, changed = now, true
		}
		if time.Until(deferred.At) > slotReleaseAfter || now.Sub(p.WaitingSince) >= slotReleaseAfter {
			p.SlotReleased, changed = true, true
		}
	}
	if !changed {
		return
	}
	if err = s.saveSeasonCheckpoint(ctx, j, p); err != nil {
		s.log.Warn("season admission slot: save failed", "job", j.ID, "err", err)
	}
}

// seasonProgressed reports whether a step moved a comparison on: it started,
// asked an indexer for another page, finished a scope or found releases.
// Failures and retry times are waiting, not progress.
func seasonProgressed(before, after seasonCheckpoint) bool {
	if !before.Started.Equal(after.Started) || len(before.Releases) != len(after.Releases) || len(before.Scopes) != len(after.Scopes) {
		return true
	}
	for i, a := range after.Scopes {
		b := before.Scopes[i]
		if a.Complete != b.Complete || a.Query != b.Query || a.Offset != b.Offset || a.Pages != b.Pages {
			return true
		}
	}
	return false
}

// claimSeasonSlot saves a checkpoint that takes the admission slot, only if
// no other comparison keeps this one out. "Taken" is per allowance: an
// unattended comparison parked on the spent automatic share holds its slot
// for hours; a manual one draws on a different pool and waiting behind it
// would make the button a no-op in exactly the state it is pressed in.
func (s *Service) claimSeasonSlot(ctx context.Context, j domain.Job, p seasonCheckpoint, resuming bool) (bool, error) {
	raw, err := json.Marshal(p)
	if err != nil {
		return false, err
	}
	return s.db.ClaimSeasonSlot(ctx, j.ID, j.LeaseOwner, string(raw), p.manualSpent, s.seasonBackgroundPriority(j, p), p.Manual, resuming)
}

func (s *Service) runSeasonSearch(ctx context.Context, j domain.Job) error {
	var p seasonCheckpoint
	if err := json.Unmarshal([]byte(j.Payload), &p); err != nil {
		return err
	}
	if p.Version != 1 || p.ItemID == 0 {
		return fmt.Errorf("invalid season checkpoint")
	}
	if err := s.db.CheckSeasonReplacementOrigin(ctx, p.ReplacementOrigin); err != nil {
		return err
	}
	if p.ReplacementOrigin != nil {
		ctx = context.WithValue(ctx, replacementGrabOwnerKey{}, p.ReplacementOrigin.DownloadID)
	}
	item, pack, profile, targets, allowPacks, err := s.seasonSnapshot(ctx, p)
	if err != nil {
		return err
	}
	if len(targets) == 0 {
		return nil
	}
	if item.Path == "" && p.CopyID == 0 {
		return ErrNoLibraryFolder
	}
	if p.Fingerprint == "" {
		p.Fingerprint = discoveryFingerprint(pack, profile, targets)
	}
	var activeScope int
	if err = s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM acquisition_plans WHERE media_item_id=? AND copy_id=? AND season=? AND state IN ('admitted','dispatching','active','cancel_requested')`, p.ItemID, p.CopyID, p.Season).Scan(&activeScope); err != nil {
		return err
	}
	if activeScope > 0 {
		return &sqlite.BudgetDeferred{At: time.Now().Add(time.Minute), Reason: "waiting for remaining active plan work"}
	}
	revision, err := s.db.AcquisitionRevision(ctx)
	if err != nil {
		return err
	}
	if p.Revision != 0 && revision != p.Revision {
		p.Scopes = nil
		p.Releases = nil
		p.Started = time.Time{}
		p.Stage = ""
		p.resetSlot()
	}
	enabled, err := s.enabledIndexers(ctx)
	if err != nil {
		return err
	}
	if len(enabled) == 0 {
		return ErrNoIndexers
	}
	now := time.Now()
	if p.Started.IsZero() && p.Trigger == seasonTriggerBacklog && !p.Manual &&
		!slices.ContainsFunc(targets, func(e domain.EpisodeWantable) bool { return !e.OnDisk() }) {
		wait, err := s.upgradesMustWait(ctx)
		if err != nil {
			return err
		}
		if wait {
			return &sqlite.BudgetDeferred{At: now.Add(upgradeRecheck), Reason: waitingForDownloads}
		}
	}
	if p.Started.IsZero() {
		// Completion-first admission: unopened work has no evidence clock. A single
		// open comparison is conservative and never creates partial via rotation.
		taken, err := s.db.SeasonSlotTaken(ctx, j.ID, p.Manual, false)
		if err != nil {
			return err
		}
		if !taken && !p.Manual {
			// Free, but somebody may have waited longer: waiters retry on
			// their own clocks, so whoever comes first is not who is next.
			if taken, err = s.db.SeasonWaiterAhead(ctx, j.ID, waitingForSlot); err != nil {
				return err
			}
			if taken {
				if err = s.db.WakeSeasonWaiter(ctx, SeasonSearchJobKind, waitingForSlot, now); err != nil {
					return err
				}
			}
		}
		if taken {
			return &sqlite.BudgetDeferred{At: now.Add(time.Minute), Reason: waitingForSlot}
		}
		for _, cfg := range enabled {
			requests := 7 // capability plus 3 alternatives × 2 pages
			for _, e := range targets {
				if !e.OnDisk() || p.Deep {
					requests += 6
				}
			}
			deadline := now.Add(23 * time.Hour)
			if p.Manual {
				b, d, e := s.db.ManualRequestCapacity(ctx, cfg.ID, now)
				if e != nil {
					return e
				}
				if feasibleFinishManual(now, b, nil, requests, s.searchTimeout).After(deadline) {
					p.IntrinsicPartial = true
					continue
				}
				if feasibleFinishManual(now, b, d, requests, s.searchTimeout).After(deadline) {
					return &sqlite.BudgetDeferred{At: now.Add(time.Hour), Reason: "waiting for manual request capacity to finish a complete season comparison"}
				}
				continue
			}
			b, d, h, e := s.db.RequestCapacity(ctx, cfg.ID, now)
			if e != nil {
				return e
			}
			empty := feasibleFinish(now, b, nil, nil, requests, s.searchTimeout)
			if empty.After(deadline) {
				p.IntrinsicPartial = true
				continue
			}
			if finish := feasibleFinish(now, b, d, h, requests, s.searchTimeout); finish.After(deadline) {
				return &sqlite.BudgetDeferred{At: now.Add(time.Hour), Reason: "waiting for capacity to finish a complete season comparison"}
			}
		}
		p.Started = now
		p.resetSlot()
		p.Deadline = now.Add(24 * time.Hour)
		p.Revision = revision
		p.Stage = "season"
		claimed, err := s.claimSeasonSlot(ctx, j, p, false)
		if err != nil {
			return err
		}
		if !claimed {
			return &sqlite.BudgetDeferred{At: now.Add(time.Minute), Reason: waitingForSlot}
		}
	} else if p.SlotReleased {
		// A comparison that let the slot go while it waited resumes with its
		// evidence once no other comparison holds the slot. Ready and kept
		// out, it waits in line ahead of comparisons not yet started. The
		// one holding the slot never yields to it, so they cannot livelock.
		resumed := p
		resumed.SlotReleased, resumed.SlotWaiting = false, false
		claimed, err := s.claimSeasonSlot(ctx, j, resumed, true)
		if err != nil {
			return err
		}
		if !claimed {
			if !p.SlotWaiting {
				p.SlotWaiting = true
				if err = s.saveSeasonCheckpoint(ctx, j, p); err != nil {
					return err
				}
			}
			return &sqlite.BudgetDeferred{At: now.Add(time.Minute), Reason: waitingForSlot}
		}
		p = resumed
	}
	if now.After(p.Deadline.Add(-time.Hour)) {
		// Scheduling expiration refreshes; it grants no incomplete dispatch.
		p.Started = time.Time{}
		p.Scopes = nil
		p.Releases = nil
		p.Stage = ""
		p.resetSlot()
		p.SchedulingDeferred = true
		p.endManualEpoch()
		if err = s.saveSeasonCheckpoint(ctx, j, p); err != nil {
			return err
		}
		return &sqlite.BudgetDeferred{At: now.Add(time.Minute), Reason: "refreshing interrupted discovery evidence"}
	}
	if len(p.Scopes) == 0 {
		for _, cfg := range enabled {
			p.Scopes = append(p.Scopes, discoveryScope{IndexerID: cfg.ID})
		}
		if err = s.saveSeasonCheckpoint(ctx, j, p); err != nil {
			return err
		}
	}
	for {
		var deferredErr error
		var nextRetry time.Time
		// waits records, per scope, when it can next be asked and why it
		// cannot be now (a back-off decides without it; ADR 0024 addendum).
		waits := map[int]scopeWait{}
		deferScope := func(i int, err error, at time.Time) {
			waits[i] = scopeWait{at: at, err: err}
			if deferredErr == nil || at.Before(nextRetry) {
				deferredErr, nextRetry = err, at
			}
		}
		allowPartial := false
		for i := range p.Scopes {
			sc := &p.Scopes[i]
			if sc.Complete || sc.Degraded {
				continue
			}
			if time.Now().Before(sc.RetryAt) {
				deferScope(i, &sqlite.BudgetDeferred{At: sc.RetryAt, Reason: "provider search deferred"}, sc.RetryAt)
				continue
			}
			var cfg ports.IndexerConfig
			for _, c := range enabled {
				if c.ID == sc.IndexerID {
					cfg = c
				}
			}
			// Unreviewed grabs follow either way, so the strict acquisition
			// capabilities always apply; who asked decides only the allowance.
			bucket, automatic := "search", true
			if p.Manual {
				bucket, automatic = "interactive", false
			}
			indexer := s.budgetIndexerStrict(cfg, bucket, automatic, true)
			if len(sc.Queries) == 0 {
				var scopeWantable domain.Wantable = pack
				if sc.EpisodeID != 0 {
					for _, ep := range targets {
						if ep.EpisodeID == sc.EpisodeID {
							scopeWantable = ep
						}
					}
				}
				callCtx, cancel := context.WithTimeout(ctx, s.searchTimeout)
				queries, reasons, e := queriesForIndexer(callCtx, indexer, scopeWantable, false)
				cancel()
				if e != nil {
					s.rememberIndexerDelay(ctx, cfg.ID, e)
					var deferred interface{ DeferredUntil() time.Time }
					var remote *ports.RemoteError
					if errors.As(e, &deferred) {
						deferScope(i, e, deferred.DeferredUntil())
						continue
					}
					sc.Failures++
					if sc.Failures >= 3 || terminalSearchError(e) {
						sc.Degraded = true
						sc.Complete = true
						sc.Reasons = append(sc.Reasons, searchFailureReason(e))
					} else {
						sc.RetryAt = time.Now().Add(time.Minute)
						if errors.As(e, &remote) && !remote.RetryAt.IsZero() {
							sc.RetryAt = remote.RetryAt
						}
					}
					if er := s.saveSeasonCheckpoint(ctx, j, p); er != nil {
						return er
					}
					if !sc.Complete {
						deferScope(i, &sqlite.BudgetDeferred{At: sc.RetryAt, Reason: "retrying capability scope"}, sc.RetryAt)
					}
					continue
				}
				sc.Queries = queries
				sc.Reasons = append(sc.Reasons, reasons...)
				sc.RetryAt = time.Time{}
				if len(queries) == 0 {
					sc.Complete = true
					sc.Degraded = true
				}
				if e = s.saveSeasonCheckpoint(ctx, j, p); e != nil {
					return e
				}
				if sc.Complete {
					continue
				}
			}
			for sc.Query < len(sc.Queries) {
				q := sc.Queries[sc.Query]
				callCtx, cancel := context.WithTimeout(ctx, s.searchTimeout)
				var rows []ports.Release
				complete := true
				next := 0
				if pager, ok := indexer.(ports.PagedIndexer); ok {
					page, e := pager.SearchPage(callCtx, q, sc.Offset)
					err = e
					rows = page.Releases
					complete = page.Complete
					next = page.NextOffset
					if !complete && next <= sc.Offset {
						sc.Reasons = append(sc.Reasons, "malformed pagination continuation")
						complete = true
					}
				} else {
					rows, err = indexer.Search(callCtx, q)
				}
				cancel()
				if err != nil {
					s.rememberIndexerDelay(ctx, cfg.ID, err)
					var deferred interface{ DeferredUntil() time.Time }
					var remote *ports.RemoteError
					if errors.As(err, &deferred) {
						deferScope(i, err, deferred.DeferredUntil())
						allowPartial = true
						break
					}
					if errors.As(err, &remote) && !remote.RetryAt.IsZero() {
						sc.RetryAt = remote.RetryAt
						if e := s.saveSeasonCheckpoint(ctx, j, p); e != nil {
							return e
						}
						deferScope(i, &sqlite.BudgetDeferred{At: sc.RetryAt, Reason: "provider RetryAt"}, sc.RetryAt)
						break
					}
					sc.Failures++
					if sc.Failures >= 3 || terminalSearchError(err) {
						sc.Degraded = true
						sc.Complete = true
						sc.Reasons = append(sc.Reasons, searchFailureReason(err))
					} else {
						sc.RetryAt = time.Now().Add(time.Minute)
					}
					if e := s.saveSeasonCheckpoint(ctx, j, p); e != nil {
						return e
					}
					if !sc.Complete {
						deferScope(i, &sqlite.BudgetDeferred{At: sc.RetryAt, Reason: "retrying incomplete provider scope"}, sc.RetryAt)
					}
					break
				}
				if sc.Failures > 0 {
					sc.Reasons = slices.DeleteFunc(sc.Reasons, func(reason string) bool {
						return strings.HasPrefix(reason, "search failed") || strings.HasPrefix(reason, "timeout") || strings.HasPrefix(reason, "remote") || reason == "indexer error" || reason == "network" || reason == "server_error"
					})
				}
				previousReleases := slices.Clone(p.Releases)
				p.Releases = deduplicateReleases(append(p.Releases, rows...))
				raw, _ := json.Marshal(p)
				if len(raw) > 2<<20 {
					// The wire query ran, but its evidence cannot fit. Retain
					// earlier complete scopes, explicitly refuse this scope's
					// absence/optimality claims, and never repeat the same page.
					p.Releases = previousReleases
					sc.Reasons = append(sc.Reasons, "discovery checkpoint exceeded 2 MiB; query evidence incomplete")
					sc.Query = len(sc.Queries)
					sc.Complete = true
					if e := s.saveSeasonCheckpoint(ctx, j, p); e != nil {
						return e
					}
					break
				}
				sc.Pages++
				stop := false
				if sc.EpisodeID != 0 {
					// A page arrives after a remote call, so read the library
					// afresh. Without it nothing can stop the paging early.
					if matches, e := s.releaseMatcher(ctx, time.Now()); e == nil {
						for _, ep := range targets {
							if ep.EpisodeID == sc.EpisodeID {
								stop = s.hasTargetSingle(ctx, matches, p.Releases, ep, profile)
							}
						}
					}
				}
				if !complete && !stop && sc.Pages < 2 {
					sc.Offset = next
				} else {
					if !complete && !stop {
						sc.Reasons = append(sc.Reasons, "advertised pages exceed bounded query")
					}
					sc.Query++
					sc.Offset = 0
					sc.Pages = 0
				}
				if stop {
					sc.Query = len(sc.Queries)
				}
				if e := s.saveSeasonCheckpoint(ctx, j, p); e != nil {
					return e
				}
				if ctx.Err() != nil {
					return ctx.Err()
				}
			}
			sc.Complete = sc.Complete || sc.Query == len(sc.Queries)
		}
		if deferredErr != nil && excludeStalledScopes(&p, waits, time.Now()) {
			// Every scope still open is an indexer that asked us to wait;
			// another has answered, so decide on what came back.
			if e := s.saveSeasonCheckpoint(ctx, j, p); e != nil {
				return e
			}
			continue
		}
		if deferredErr != nil {
			if e := s.saveSeasonCheckpoint(ctx, j, p); e != nil {
				return e
			}
			if allowPartial && p.IntrinsicPartial && p.Stage == "episodes" {
				tally, e := s.admitSeasonCandidates(ctx, p, item, pack, profile, targets, false)
				s.recordSearch(ctx, pack, seasonRecordTrigger(p), tally, e)
				if e != nil {
					return e
				}
			}
			return deferredErr
		}
		if p.Stage != "season" {
			break
		}
		matches, err := s.releaseMatcher(ctx, time.Now())
		if err != nil {
			return err
		}
		p.Stage = "episodes"
		for _, ep := range targets {
			if (ep.OnDisk() && !p.Deep) || s.hasTargetSingle(ctx, matches, p.Releases, ep, profile) {
				continue
			}
			for _, cfg := range enabled {
				excluded := false
				for _, sc := range p.Scopes {
					if sc.IndexerID == cfg.ID && sc.Degraded {
						excluded = true
					}
				}
				if excluded {
					continue
				}
				p.Scopes = append(p.Scopes, discoveryScope{IndexerID: cfg.ID, EpisodeID: ep.EpisodeID})
			}
		}
		if err = s.saveSeasonCheckpoint(ctx, j, p); err != nil {
			return err
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	tally, err := s.admitSeasonCandidates(ctx, p, item, pack, profile, targets, allowPacks)
	s.recordSearch(ctx, pack, seasonRecordTrigger(p), tally, err)
	if err == nil {
		incomplete := p.IntrinsicPartial
		for _, sc := range p.Scopes {
			incomplete = incomplete || sc.Degraded || len(sc.Reasons) > 0
		}
		wake := nextEpochWake(p.Scopes, time.Now())
		if incomplete {
			p.Started = time.Time{}
			p.Scopes = nil
			p.Stage = ""
			p.Revision = 0
			p.Releases = nil
			p.Deep = false // had its turn; DeepSince says when the next is due
			p.endManualEpoch()
			if e := s.saveSeasonCheckpoint(ctx, j, p); e != nil {
				return e
			}
			return &sqlite.BudgetDeferred{At: wake, Reason: waitingForEpoch}
		}
		p.CooldownUntil = time.Now().Add(seasonCooldown)
		if e := s.saveSeasonCheckpoint(ctx, j, p); e != nil {
			return e
		}
	}
	return err
}

// stallGrace is how near a wait may be before a comparison simply waits for
// it rather than deciding without that indexer.
const stallGrace = 2 * time.Minute

type scopeWait struct {
	at  time.Time
	err error
}

// nextEpochWake is when an incomplete comparison's follow-up runs: a day
// later, or sooner when an indexer was left out only because it could not
// be asked yet, once it can be (never sooner than an hour). Indexers
// degraded by failures keep the day-long epoch.
func nextEpochWake(scopes []discoveryScope, now time.Time) time.Time {
	wake := now.Add(24 * time.Hour)
	for _, sc := range scopes {
		if sc.ExcludedUntil.IsZero() {
			continue
		}
		at := sc.ExcludedUntil
		if floor := now.Add(time.Hour); at.Before(floor) {
			at = floor
		}
		if at.Before(wake) {
			wake = at
		}
	}
	return wake
}

// excludeStalledScopes decides whether a comparison can go on without the
// indexers it is waiting for. It can when every open scope waits longer
// than stallGrace (a provider back-off, or its request allowance used up)
// and some indexer has answered the season query in full. Those scopes are
// then excluded as degraded, keeping their wake time for the follow-up. One
// indexer that cannot be asked now no longer holds the decision, or the
// admission slot every other season waits on.
func excludeStalledScopes(p *seasonCheckpoint, waits map[int]scopeWait, now time.Time) bool {
	// Excluding a scope excludes its indexer's evidence altogether, so the
	// answer to decide on must come from an indexer that is not waiting.
	stalled := map[int64]bool{}
	for i, sc := range p.Scopes {
		if sc.Complete || sc.Degraded {
			continue
		}
		w, ok := waits[i]
		if !ok || w.at.Sub(now) <= stallGrace {
			return false
		}
		stalled[sc.IndexerID] = true
	}
	answered := false
	for _, sc := range p.Scopes {
		// Answered in full: a scope cut short (pages, checkpoint size) is
		// incomplete evidence, not an answer to decide on.
		if sc.EpisodeID == 0 && sc.Complete && !sc.Degraded && len(sc.Reasons) == 0 && !stalled[sc.IndexerID] {
			answered = true
		}
	}
	if !answered || len(stalled) == 0 {
		return false
	}
	for i := range p.Scopes {
		sc := &p.Scopes[i]
		if sc.Complete || sc.Degraded {
			continue
		}
		w := waits[i]
		sc.Degraded, sc.Complete, sc.RetryAt, sc.ExcludedUntil = true, true, w.at, w.at
		why := "provider back-off"
		if allowanceSpent(w.err) {
			why = "request allowance used up"
		}
		sc.Reasons = append(sc.Reasons, why+" until "+w.at.UTC().Format(time.RFC3339)+"; decided without it")
	}
	return true
}

// allowanceSpent reports a wait for this install's own request allowance.
// It is excluded like a back-off (the owner's decision, 2026-12-08); only
// the recorded reason differs.
func allowanceSpent(err error) bool {
	var d *sqlite.BudgetDeferred
	return errors.As(err, &d) && strings.Contains(d.Reason, "request allowance exhausted")
}

func (s *Service) hasTargetSingle(ctx context.Context, matches *releaseMatcher, rs []ports.Release, ep domain.EpisodeWantable, profile quality.Profile) bool {
	memory, err := s.releaseMemory(ctx, ep.Item)
	if err != nil {
		return false // unknown supply is not supply: the search goes on
	}
	for _, r := range rs {
		resolved := matches.resolve(r)
		parsed := resolved.parsed
		if parsed.SeasonPack || len(parsed.Episodes) != 1 || !resolved.match(ep).Matched || s.skipCandidateFor(ctx, ep.MediaItemID(), r) {
			continue
		}
		if rel := memory.judge(r, parsed, ep); !memory.decide(rel, r, ep, profile).Accepted || !profile.Met(rel.Quality, true) {
			continue
		}
		if _, bad := sizeImplausible(parsed.Quality, r, s.runtimeOf(ctx, ep)); !bad {
			return true
		}
	}
	return false
}

// Decision facts are public; transport remains on private download intents.
type seasonDecision struct {
	Version            int                                      `json:"version"`
	OriginalDownloadID int64                                    `json:"originalDownloadId,omitempty"`
	Trigger            string                                   `json:"trigger"`
	Target             string                                   `json:"target"`
	Partial            bool                                     `json:"partial"`
	Scopes             []discoveryScope                         `json:"scopes"`
	Plan               acquisitionplan.Plan                     `json:"plan"`
	Candidates         []acquisitionplan.Candidate              `json:"candidates"`
	Titles             map[acquisitionplan.CandidateKey]string  `json:"titles"`
	ImportAllowlists   map[acquisitionplan.CandidateKey][]int64 `json:"importAllowlists"`
	Reason             string                                   `json:"reason"`
}

// seasonRecordTrigger names who asked for a season comparison, for its
// search record: a person (manual) or the scheduler (the job's own trigger).
func seasonRecordTrigger(p seasonCheckpoint) string {
	if p.Manual {
		return "manual"
	}
	if p.Trigger == "" {
		return "automatic"
	}
	return p.Trigger
}

// admitSeasonCandidates plans and admits the season's grabs. The tally it
// returns is the comparison's funnel for the season's search record: releases
// seen, the ones tied to this show, and the ones the plan picked.
func (s *Service) admitSeasonCandidates(ctx context.Context, p seasonCheckpoint, item domain.MediaItem, pack domain.SeasonWantable, profile quality.Profile, targets []domain.EpisodeWantable, allowPacks bool) (tally searchTally, err error) {
	tally.Seen = len(deduplicateReleases(p.Releases))
	matches, err := s.releaseMatcher(ctx, time.Now())
	if err != nil {
		return tally, err
	}
	formats, err := s.db.ListCustomFormats(ctx)
	if err != nil {
		return tally, err
	}
	ids := make([]int64, 0, len(targets))
	for _, e := range targets {
		ids = append(ids, e.EpisodeID)
	}
	runtime := s.db.EpisodesRuntime(ctx, item.ID, ids)
	in := acquisitionplan.Input{AllowPacks: allowPacks}
	byEp := map[acquisitionplan.EpisodeKey]domain.EpisodeWantable{}
	for _, e := range targets {
		k := acquisitionplan.EpisodeKey(e.EpisodeID)
		in.Episodes = append(in.Episodes, k)
		byEp[k] = e
	}
	partial := p.IntrinsicPartial
	for _, sc := range p.Scopes {
		partial = partial || !sc.Complete
	}
	packIncomplete := p.IntrinsicPartial
	for _, sc := range p.Scopes {
		if len(sc.Reasons) > 0 || sc.Degraded {
			partial = true
		}
		if !sc.Degraded && (len(sc.Reasons) > 0 || !sc.Complete) {
			packIncomplete = true
		}
	}
	releases := map[acquisitionplan.CandidateKey]ports.Release{}
	evidence := map[acquisitionplan.CandidateKey]domain.MatchEvidence{}
	titles := map[acquisitionplan.CandidateKey]string{}
	parsedOf := map[acquisitionplan.CandidateKey]parser.Parsed{}
	wantOf := map[acquisitionplan.CandidateKey]domain.Wantable{}
	// unsure holds the episodes a candidate is eligible for only on a
	// measurement: its name can suggest an HDR upgrade but not be sure of
	// one (decision.CodeHDRUnmeasured). preflightPlan keeps them only when
	// the probe measures the upgrade.
	unsure := map[acquisitionplan.CandidateKey][]acquisitionplan.EpisodeKey{}
	// unproven holds the episodes it is an upgrade for only if the HDR its
	// name states is true (decision.HDRUnproven).
	unproven := map[acquisitionplan.CandidateKey][]acquisitionplan.EpisodeKey{}
	memory, err := s.releaseMemory(ctx, item.ID)
	if err != nil {
		return tally, err
	}
	for _, r := range p.Releases {
		excluded := false
		for _, sc := range p.Scopes {
			if sc.IndexerID == r.IndexerID && sc.Degraded {
				excluded = true
			}
		}
		if excluded {
			continue
		}
		resolved := matches.resolve(r)
		parsed := resolved.parsed
		isPack := parsed.SeasonPack
		if s.skipCandidateFor(ctx, item.ID, r) || isPack && (!allowPacks || packIncomplete) || !isPack && len(parsed.Episodes) != 1 {
			continue
		}
		var w domain.Wantable = pack
		if !isPack {
			for _, e := range targets {
				if e.Season == parsed.Season && e.Episode == parsed.Episodes[0] {
					w = e
					break
				}
			}
			if _, ok := w.(domain.EpisodeWantable); !ok {
				continue
			}
		}
		match := resolved.match(w)
		if !match.Matched {
			continue
		}
		tally.Matched++
		if _, bad := sizeImplausible(parsed.Quality, r, runtime); bad {
			continue
		}
		hash := sha256.Sum256([]byte(fmt.Sprintf("%d|%s|%s|%s", r.IndexerID, r.GUID, r.Title, r.DownloadURL)))
		key := acquisitionplan.CandidateKey(fmt.Sprintf("%x", hash[:16]))
		q := memory.judge(r, parsed, w).Quality
		class := quality.Rank(q)
		if profile.Met(q, true) {
			class = acquisitionplan.TargetMet
		}
		c := acquisitionplan.Candidate{Key: key, Pack: isPack, Pref: acquisitionplan.Preference{Class: class, QualityRank: quality.Rank(q), FormatScore: format.Score(r.Title, formats), HDRRank: profile.HDRRank(parsed.HDR.Tier())}, SizeBytes: r.Size, SizeKnown: r.Size > 0, Protocol: r.Protocol, Seeders: r.Seeders, SeedersKnown: r.SeedersKnown}
		if isPack {
			for _, e := range pack.Episodes {
				c.Payload = append(c.Payload, acquisitionplan.EpisodeKey(e.EpisodeID))
			}
		} else {
			c.Payload = []acquisitionplan.EpisodeKey{acquisitionplan.EpisodeKey(w.(domain.EpisodeWantable).EpisodeID)}
		}
		var releaseHDR []hdr.Evidence // of the release, per eligible episode
		for _, e := range targets {
			if !isPack && e.ID() != w.ID() {
				continue
			}
			rel := memory.judge(r, parsed, e)
			named := memory.decide(rel, r, e, profile)
			if !named.Accepted && !named.Measurable {
				continue
			}
			completed := true
			if partial && !isPack {
				for _, cfg := range enabledForScopes(p.Scopes) {
					found := false
					excluded := false
					for _, sc := range p.Scopes {
						if sc.IndexerID != cfg {
							continue
						}
						if sc.Degraded {
							excluded = true
						}
						if sc.EpisodeID == e.EpisodeID && sc.Complete && len(sc.Reasons) == 0 {
							found = true
						}
						if sc.EpisodeID == 0 && sc.Complete && len(sc.Reasons) == 0 {
							var same []ports.Release
							for _, known := range p.Releases {
								if known.IndexerID == cfg {
									same = append(same, known)
								}
							}
							if s.hasTargetSingle(ctx, matches, same, e, profile) {
								found = true
							}
						}
					}
					if !found && !excluded {
						completed = false
					}
				}
			}
			if completed {
				c.Eligible = append(c.Eligible, acquisitionplan.EpisodeKey(e.EpisodeID))
				releaseHDR = append(releaseHDR, rel.HDR)
				if named.HDRUnproven {
					unproven[key] = append(unproven[key], acquisitionplan.EpisodeKey(e.EpisodeID))
				}
				if !named.Accepted {
					unsure[key] = append(unsure[key], acquisitionplan.EpisodeKey(e.EpisodeID))
				}
			}
		}
		if len(c.Eligible) == 0 {
			continue
		}
		// Already measured, and the same for every episode it would serve:
		// it ranks on that and needs no probe.
		if first := releaseHDR[0]; first.Measured && !slices.ContainsFunc(releaseHDR, func(e hdr.Evidence) bool { return e != first }) {
			c.Pref.HDRRank, c.Pref.HDRMeasured = profile.HDRRank(first.Tier), true
		}
		in.Candidates = append(in.Candidates, c)
		releases[key] = r
		evidence[key] = matchEvidence(parsed, w, r, match)
		titles[key] = r.Title
		parsedOf[key], wantOf[key] = parsed, w
	}
	// Season packs and singles are measured before the plan is built, as a
	// single-title search measures before it chooses (ADR 0031 §6).
	in.Candidates = s.preflightPlan(ctx, profile, in.Candidates, releases, parsedOf, wantOf, unsure, unproven, memory, byEp, item.ID)
	plan, err := acquisitionplan.Build(in)
	if err != nil {
		return tally, err
	}
	if len(plan.Releases) == 0 {
		return tally, nil
	}
	tally.Accepted = len(plan.Releases) // the plan's picks, not every candidate
	var grabbed []string
	for _, key := range plan.Releases {
		grabbed = append(grabbed, titles[key])
	}
	decisionFacts := seasonDecision{Version: 1, OriginalDownloadID: p.OriginalDownloadID, Trigger: p.Trigger, Target: profile.Target.Display(), Partial: partial, Scopes: p.Scopes, Plan: plan, Candidates: in.Candidates, Titles: titles, ImportAllowlists: map[acquisitionplan.CandidateKey][]int64{}, Reason: "Compared attainable episode outcomes up to your target, then torrent health and full transfer cost; protected existing files are kept."}
	decisionFacts.Reason = selectionReason(plan, in.Candidates, partial, packIncomplete)

	for e, k := range plan.Providers {
		decisionFacts.ImportAllowlists[k] = append(decisionFacts.ImportAllowlists[k], int64(e))
	}
	for k, v := range decisionFacts.ImportAllowlists {
		slices.Sort(v)
		decisionFacts.ImportAllowlists[k] = v
	}
	clients, err := s.db.ListDownloadClients(ctx)
	if err != nil {
		return tally, err
	}
	priority, err := s.downloadPriority(ctx, item, p.CopyID)
	if err != nil {
		return tally, err
	}
	var intents []sqlite.Download
	for _, key := range plan.Releases {
		r := releases[key]
		var cfg *ports.ClientConfig
		for i := range clients {
			if clients[i].Enabled && protocolOfClient(clients[i].Type) == r.Protocol {
				cfg = &clients[i]
				break
			}
		}
		if cfg == nil {
			return tally, ErrNoClient
		}
		exec, _ := json.Marshal(plannedExecution{URL: r.DownloadURL, Category: cfg.Category, Priority: priority, ClientFingerprint: clientFingerprint(*cfg)})
		dl := sqlite.Download{MediaItemID: item.ID, CopyID: p.CopyID, Season: p.Season, ReleaseTitle: r.Title, Indexer: r.Indexer, Protocol: r.Protocol, Quality: parser.Parse(r.Title).Quality, Size: r.Size, ClientID: cfg.ID, CandidateKey: string(key), ExecutionPayload: string(exec), ReservedEpisodes: decisionFacts.ImportAllowlists[key], MatchEvidence: evidence[key], SourceGUID: r.GUID, SourceIndexerID: r.IndexerID}
		for _, id := range dl.ReservedEpisodes {
			dl.WantableIDs = append(dl.WantableIDs, string(byEp[acquisitionplan.EpisodeKey(id)].ID()))
		}
		intents = append(intents, dl)
	}
	dest := item.Path
	if p.CopyID != 0 {
		cp, e := s.db.GetMediaCopy(ctx, item.ID, p.CopyID)
		if e != nil {
			return tally, e
		}
		if cp.Path != "" {
			dest = cp.Path
		}
	}
	if dest == "" {
		return tally, ErrNoLibraryFolder
	}
	if plan.Cost.KnownBytes > (1<<62)-1 {
		return tally, fmt.Errorf("plan staging size overflow")
	}
	// checkStorageIdentity verifies configured completed-storage roots. A
	// library destination is not a completed root; applying that cleanup guard
	// here incorrectly rejects normal season admissions outside download
	// staging. Placement and the library's own path/root checks remain the
	// authority for this destination.
	if err = recoveryCapacity(dest, 2*plan.Cost.KnownBytes); err != nil {
		return tally, err
	}
	// The import lock serializes live file reread and durable admission with
	// publication/fallback. Conditional revision catches non-import edits.
	targetCtx, releaseTarget := s.lockImportTarget(ctx, item.ID)
	defer releaseTarget() // idempotent; released explicitly below
	_, _, _, fresh, _, err := s.seasonSnapshot(targetCtx, p)
	if err == nil && len(fresh) != len(targets) {
		err = fmt.Errorf("%w: season targets changed", sqlite.ErrAcquisitionSnapshotChanged)
	}
	var id int64
	if err == nil {
		raw, _ := json.Marshal(decisionFacts)
		id, err = s.db.AdmitAcquisitionPlan(targetCtx, sqlite.AcquisitionPlan{MediaItemID: item.ID, CopyID: p.CopyID, Season: p.Season, SnapshotFingerprint: p.Fingerprint, Decision: raw, ReplacementOrigin: p.ReplacementOrigin}, p.Revision, intents)
	}
	releaseTarget()
	if err != nil {
		return tally, err
	}
	tally.Grabbed = strings.Join(grabbed, " + ")
	return tally, s.dispatchPlan(ctx, id)
}

func (s *Service) enqueueItemSeasons(ctx context.Context, item domain.MediaItem) (AutoSearchOutcome, error) {
	out := AutoSearchOutcome{Targets: []AutoSearchTarget{}}
	copies := []int64{0}
	for _, cp := range item.Copies {
		if cp.Monitored {
			copies = append(copies, cp.ID)
		}
	}
	today := time.Now().UTC().Format(time.DateOnly)
	before, err := s.OpenSearches(ctx, item.ID)
	if err != nil {
		return out, err
	}
	type queuedTarget struct {
		index  int
		copyID int64
		season int
	}
	var queued []queuedTarget
	for _, copyID := range copies {
		for _, season := range item.Seasons {
			if season.FullyOffloaded() {
				continue
			}
			if !season.Monitored {
				// Not searched, and said so once: an unticked season with
				// aired episodes missing is the usual reason a show "won't
				// download", and leaving it out made the answer "no eligible
				// targets" instead of naming the season.
				if copyID == 0 && untickedWantedSeason(item, season) && airedMissing(season, today) > 0 {
					out.Targets = append(out.Targets, AutoSearchTarget{
						WantableID: fmt.Sprintf("season:%d:%d", item.ID, season.Number),
						Label:      fmt.Sprintf("%s season %d", item.Title, season.Number),
						Skipped:    SkipUnmonitored,
					})
				}
				continue
			}
			p := seasonCheckpoint{ItemID: item.ID, CopyID: copyID, Season: season.Number}
			_, pack, _, targets, _, err := s.seasonSnapshot(ctx, p)
			if err != nil {
				return out, err
			}
			if len(targets) == 0 {
				continue
			}
			missing := false
			for _, ep := range targets {
				missing = missing || !ep.OnDisk()
			}
			status, err := s.enqueueSeasonStatus(ctx, item.ID, copyID, season.Number, "item_search", missing)
			if err != nil {
				return out, err
			}
			if status == seasonNothingToDo {
				continue
			}
			if status == seasonQueued {
				queued = append(queued, queuedTarget{len(out.Targets), copyID, season.Number})
			}
			out.Targets = append(out.Targets, AutoSearchTarget{WantableID: string(pack.ID()), Label: describeTarget(pack), Skipped: status})
		}
	}
	if len(queued) > 0 {
		after, err := s.OpenSearches(ctx, item.ID)
		if err != nil {
			return out, err
		}
		for _, q := range queued {
			t := &out.Targets[q.index]
			t.Search = openSearchFor(after, q.copyID, q.season)
			t.AlreadyOpen = openSearchFor(before, q.copyID, q.season) != nil
		}
	}
	return out, nil
}

// untickedWantedSeason: a regular season the series' monitoring mode selects
// but that is unticked, on a series that is not paused and not offloaded.
// Its aired episodes will never be acquired, and nothing chose that: the
// case the status panel and auto search name (ADR 0010 §6). A season the
// mode leaves out (New seasons, Latest, First season only, Manual) is a
// choice and is not flagged.
func untickedWantedSeason(item domain.MediaItem, season domain.Season) bool {
	return item.Monitored && !item.Offloaded() && season.Number > 0 && !season.Monitored &&
		!season.Offloaded() && item.PolicyWantsSeason(season.Number)
}

// airedMissing counts a season's episodes that have aired by today (UTC),
// have no file and are not offloaded.
func airedMissing(season domain.Season, today string) int {
	n := 0
	for _, e := range season.Episodes {
		if !e.HasFile && !e.Offloaded() && e.AirDate != "" && e.AirDate <= today {
			n++
		}
	}
	return n
}

func discoveryFingerprint(pack domain.SeasonWantable, profile quality.Profile, targets []domain.EpisodeWantable) string {
	raw, _ := json.Marshal(struct {
		Pack    domain.SeasonWantable
		Profile quality.Profile
		Targets []domain.EpisodeWantable
	}{pack, profile, targets})
	sum := sha256.Sum256(raw)
	return fmt.Sprintf("%x", sum)
}
func (s *Service) enqueueRSSSeason(ctx context.Context, ep domain.EpisodeWantable, r ports.Release, profile quality.Profile) error {
	memory, err := s.releaseMemory(ctx, ep.Item)
	if err != nil {
		return err
	}
	var payload string
	err = s.db.R.QueryRowContext(ctx, `SELECT payload FROM jobs WHERE kind=? AND dedupe_key=? ORDER BY id DESC LIMIT 1`, SeasonSearchJobKind, seasonJobKey(ep.Item, ep.Copy, ep.Season)).Scan(&payload)
	if err == nil {
		var old seasonCheckpoint
		if json.Unmarshal([]byte(payload), &old) == nil {
			wanted := quality.Rank(parser.Parse(r.Title).Quality)
			if profile.Met(parser.Parse(r.Title).Quality, true) {
				wanted = acquisitionplan.TargetMet
			}
			best := -1
			for _, known := range old.Releases {
				p := parser.Parse(known.Title)
				if !p.SeasonPack && (p.Season != ep.Season || !slices.Contains(p.Episodes, ep.Episode)) {
					continue
				}
				if !memory.decide(memory.judge(known, p, ep), known, ep, profile).Accepted {
					continue
				}
				class := quality.Rank(p.Quality)
				if profile.Met(p.Quality, true) {
					class = acquisitionplan.TargetMet
				}
				best = max(best, class)
			}
			if wanted <= best {
				return nil
			}
		}
	}
	if err = s.enqueueSeason(ctx, ep.Item, ep.Copy, ep.Season, "rss_improvement", !ep.OnDisk()); err != nil {
		return err
	}
	// Merge fresh feed evidence only into queued checkpoints; lease owners alone
	// update running payloads. This response is supply evidence, never absence.
	rows, e := s.db.R.QueryContext(ctx, `SELECT id,payload FROM jobs WHERE kind=? AND dedupe_key=? AND state='queued'`, SeasonSearchJobKind, seasonJobKey(ep.Item, ep.Copy, ep.Season))
	if e != nil {
		return e
	}
	var id int64
	var raw string
	for rows.Next() {
		if e = rows.Scan(&id, &raw); e != nil {
			break
		}
	}
	_ = rows.Close()
	if e != nil {
		return e
	}
	if id == 0 {
		return nil
	}
	var checkpoint seasonCheckpoint
	if e = json.Unmarshal([]byte(raw), &checkpoint); e != nil {
		return e
	}
	checkpoint.Releases = deduplicateReleases(append(checkpoint.Releases, r))
	updated, e := json.Marshal(checkpoint)
	if e != nil {
		return e
	}
	if len(updated) > 2<<20 {
		return nil
	}
	_, e = s.db.W.ExecContext(ctx, `UPDATE jobs SET payload=?,updated_at=? WHERE id=? AND state='queued' AND payload=?`, string(updated), time.Now().UnixMilli(), id, raw)
	return e
}

func enabledForScopes(scopes []discoveryScope) []int64 {
	var ids []int64
	for _, sc := range scopes {
		if !slices.Contains(ids, sc.IndexerID) {
			ids = append(ids, sc.IndexerID)
		}
	}
	return ids
}

func selectionReason(plan acquisitionplan.Plan, candidates []acquisitionplan.Candidate, partial, packIncomplete bool) string {
	packs, singles, gaps := 0, 0, 0
	for _, key := range plan.Releases {
		for _, c := range candidates {
			if c.Key == key {
				if c.Pack {
					packs++
				} else {
					singles++
				}
			}
		}
	}
	for ep, key := range plan.Providers {
		for _, c := range candidates {
			if c.Key != key || !c.Pack {
				continue
			}
			equivalent := false
			for _, single := range candidates {
				if !single.Pack && slices.Contains(single.Eligible, ep) && single.Pref.Class >= plan.Outcomes[ep] {
					equivalent = true
				}
			}
			if !equivalent {
				gaps++
			}
		}
	}
	reason := fmt.Sprintf("Selected %d season pack(s) and %d single(s) to attain the best eligible outcome for each episode, up to your target.", packs, singles)
	if gaps > 0 {
		reason += fmt.Sprintf(" The pack supplies %d episode(s) without an equivalent acceptable single in this pool.", gaps)
	}
	if partial && packIncomplete {
		reason += " Completed episode searches permit singles; incomplete season comparison remains deferred."
	} else if partial {
		reason += " Unavailable provider scopes were excluded; healthy provider discovery completed."
	}
	reason += " Equivalent outcomes were compared by known-zero torrent risk, unknown sizes, full advertised bytes, unknown health, redundant episodes, and transfer count. Source and format only break remaining ties. Existing protected files are kept."
	return reason
}
