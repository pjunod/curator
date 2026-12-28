package acquisition

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/pjunod/monarr/internal/domain"
	"github.com/pjunod/monarr/internal/domain/acquisitionplan"
	"github.com/pjunod/monarr/internal/domain/decision"
	"github.com/pjunod/monarr/internal/domain/parser"
	"github.com/pjunod/monarr/internal/infra/sqlite"
	"github.com/pjunod/monarr/internal/ports"
)

type plannedExecution struct {
	URL               string
	Category          string
	Priority          int
	ClientFingerprint string
}
type executionObservation struct {
	Config               string        `json:"config"`
	LastInventory        time.Time     `json:"lastInventory"`
	AbsenceSince         time.Time     `json:"absenceSince"`
	Inventories          int           `json:"inventories"`
	LastProgress         time.Time     `json:"lastProgress"`
	LastBytes            int64         `json:"lastBytes"`
	BytesKnown           bool          `json:"bytesKnown"`
	ShortStall           time.Duration `json:"shortStall"`
	LongStall            time.Duration `json:"longStall"`
	LastStallObservation time.Time     `json:"lastStallObservation"`
	DuplicateRisk        bool          `json:"duplicateRisk"`
}

func clientFingerprint(cfg ports.ClientConfig) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%d|%s|%s|%s|%s|%s", cfg.ID, cfg.Type, cfg.URL, cfg.Username, cfg.Password, cfg.Category)))
	return fmt.Sprintf("%x", sum)
}
func (s *Service) dispatchPlan(ctx context.Context, id int64) error {
	release, err := s.planDispatchLocks.lock(ctx, id)
	if err != nil {
		return err
	}
	defer release()
	p, err := s.db.GetAcquisitionPlan(ctx, id)
	if err != nil {
		return err
	}
	if p.State != "admitted" && p.State != "dispatching" && p.State != "active" {
		return nil
	}
	if err = s.db.CheckSeasonReplacementOrigin(ctx, p.ReplacementOrigin); errors.Is(err, sqlite.ErrParentDispositionRequested) {
		return s.db.CloseRevokedSeasonPlanIntents(ctx, id)
	} else if err != nil {
		return err
	}
	rows, err := s.db.PlanDownloads(ctx, id)
	if err != nil {
		return err
	}
	if _, err = s.db.W.ExecContext(ctx, `UPDATE acquisition_plans SET state='dispatching',revision=revision+1,updated_at=? WHERE id=? AND state IN ('admitted','dispatching','active')`, time.Now().UnixMilli(), id); err != nil {
		return err
	}
	for _, dl := range rows {
		if dl.SubmissionPhase != "pending" || dl.State != "planned" {
			continue
		}
		cfg, err := s.db.GetDownloadClient(ctx, dl.ClientID)
		if err != nil {
			return err
		}
		if !cfg.Enabled {
			return s.settleSeasonPlan(ctx, p, rows, "needs_replan")
		}
		var payload plannedExecution
		if err = json.Unmarshal([]byte(dl.ExecutionPayload), &payload); err != nil {
			return err
		}
		if payload.Category != cfg.Category || (payload.ClientFingerprint != "" && payload.ClientFingerprint != clientFingerprint(cfg)) {
			return s.settleSeasonPlan(ctx, p, rows, "needs_replan")
		}
		memory, err := s.releaseMemory(ctx, dl.MediaItemID)
		if err != nil {
			return err
		}
		for _, want := range dl.WantableIDs {
			w, e := s.wantableFromID(ctx, want)
			if e != nil {
				return e
			}
			profile, e := s.db.GetProfile(ctx, w.ProfileID())
			if e != nil {
				return e
			}
			// Judged as it was admitted: on what it measured, when it was.
			if !decision.Decide(memory.judge(downloadRelease(dl), parser.Parse(dl.ReleaseTitle), w), w, profile).Accepted {
				return s.settleSeasonPlan(ctx, p, rows, "needs_replan")
			}
		}
		blocked, err := s.db.IsBlocklisted(ctx, dl.ReleaseTitle, dl.Indexer)
		if err != nil {
			return err
		}
		if !blocked && dl.SourceGUID != "" && dl.SourceIndexerID > 0 {
			_, blocked, err = s.db.ReleaseIdentityBlocklistReason(ctx, dl.MediaItemID, dl.SourceIndexerID, dl.SourceGUID)
			if err != nil {
				return err
			}
		}
		if blocked {
			return s.settleSeasonPlan(ctx, p, rows, "needs_replan")
		}
		client := s.newClient(cfg)
		if client == nil {
			return fmt.Errorf("planned download client is unavailable")
		}
		deliveryExpected, requestTokenIdempotent, err := negotiateRunnerDelivery(ctx, client)
		if err != nil {
			return err
		}
		exactTransferCorrelation := false
		if correlator, ok := client.(ports.ExactTransferCorrelator); ok {
			exactTransferCorrelation = correlator.SupportsExactTransferCorrelation()
		}
		accepted, err := s.dispatchPlannedDownload(ctx, p, dl, payload, cfg, client, deliveryExpected, requestTokenIdempotent, exactTransferCorrelation)
		if err != nil {
			return err
		}
		if accepted {
			_ = s.db.AddHistory(ctx, "grabbed", dl.MediaItemID, dl.ReleaseTitle, map[string]any{"planId": id, "downloadId": dl.ID})
			s.publish(ReleaseGrabbed{MediaItemID: dl.MediaItemID, Title: dl.ReleaseTitle, Indexer: dl.Indexer, Protocol: dl.Protocol})
		}
	}
	_, err = s.db.W.ExecContext(ctx, `UPDATE acquisition_plans SET state='active',revision=revision+1,updated_at=? WHERE id=? AND state IN ('admitted','dispatching','active')`, time.Now().UnixMilli(), id)
	return err
}

// dispatchPlannedDownload serializes planned admission with cancellation,
// receipt recovery, and automatic retry for this exact row. Protocol IO is
// negotiated by the caller before taking this per-download lock.
func (s *Service) dispatchPlannedDownload(ctx context.Context, plan sqlite.AcquisitionPlan, dl sqlite.Download, payload plannedExecution, cfg ports.ClientConfig, client ports.DownloadClient, deliveryExpected, requestTokenIdempotent, exactTransferCorrelation bool) (bool, error) {
	unlock := s.lockDownload(dl.ID)
	defer unlock()

	fresh, err := s.db.GetDownload(ctx, dl.ID)
	if err != nil {
		return false, err
	}
	if fresh.GenerationKey != dl.GenerationKey || fresh.Transfer != dl.Transfer || fresh.PlanID != plan.ID || fresh.State != "planned" || fresh.SubmissionPhase != "pending" || fresh.Superseded || fresh.ParkedAt.UnixMilli() != 0 {
		return false, nil
	}
	currentPlan, err := s.db.GetAcquisitionPlan(ctx, plan.ID)
	if err != nil {
		return false, err
	}
	if currentPlan.State != "admitted" && currentPlan.State != "dispatching" && currentPlan.State != "active" {
		return false, nil
	}
	targetCtx, releaseTarget := s.lockImportTarget(ctx, fresh.MediaItemID)
	defer releaseTarget()
	decisionCtx, releaseDecision := s.lockStorageDecision(targetCtx)
	defer releaseDecision()
	// The title lock was chosen from the pre-wait row. It cannot authorize
	// a reassociated title, generation, or a plan cancelled while waiting.
	targeted, targetErr := s.db.GetDownload(decisionCtx, fresh.ID)
	if targetErr != nil || targeted.MediaItemID != fresh.MediaItemID || targeted.GenerationKey != fresh.GenerationKey || targeted.Transfer != fresh.Transfer || targeted.PlanID != plan.ID {
		releaseDecision()
		releaseTarget()
		if targetErr != nil {
			return false, targetErr
		}
		return false, fmt.Errorf("planned download title or generation changed while awaiting publication authority")
	}
	if targeted.Superseded || targeted.ParkedAt.UnixMilli() != 0 || targeted.State != "planned" || targeted.SubmissionPhase != "pending" {
		releaseDecision()
		releaseTarget()
		return false, nil
	}
	fresh = targeted
	item, scopeErr := s.db.GetMediaItemFull(decisionCtx, fresh.MediaItemID)
	if scopeErr == nil {
		scopeErr = s.checkReplacementSourceExclusion(decisionCtx, item, grabRequestForDownload(fresh))
	}
	if scopeErr != nil {
		releaseDecision()
		releaseTarget()
		_ = s.db.RejectDownloadSubmission(ctx, fresh.ID, fresh.GenerationKey, fresh.Transfer, "original source excluded by open replacement operation")
		return false, scopeErr
	}
	if deliveryExpected {
		scopeErr = s.db.EnableRunnerDeliveryV1(decisionCtx, cfg.ID)
	}
	releaseDecision()
	releaseTarget()
	if scopeErr != nil {
		return false, scopeErr
	}
	pinned, err := s.db.SetPlannedSubmissionCapabilities(ctx, fresh.ID, deliveryExpected, requestTokenIdempotent, exactTransferCorrelation)
	if err != nil {
		return false, err
	}
	if !pinned {
		return false, nil
	}
	claimed, err := s.db.ClaimPlannedSubmission(ctx, fresh.ID)
	if err != nil || !claimed {
		return false, err
	}
	fresh, err = s.db.GetDownload(ctx, dl.ID)
	if err != nil {
		return false, err
	}
	if fresh.GenerationKey != dl.GenerationKey || fresh.Transfer != dl.Transfer || fresh.PlanID != plan.ID || fresh.SubmissionPhase != "submitting" || fresh.Superseded || fresh.ParkedAt.UnixMilli() != 0 {
		return false, nil
	}
	currentPlan, err = s.db.GetAcquisitionPlan(ctx, plan.ID)
	if err != nil {
		return false, err
	}
	if currentPlan.State != "admitted" && currentPlan.State != "dispatching" && currentPlan.State != "active" {
		return false, nil
	}
	fresh.DeliveryExpected = deliveryExpected
	fresh.RequestTokenIdempotent = requestTokenIdempotent
	fresh.ExactTransferCorrelation = exactTransferCorrelation
	s.advance(ctx, &fresh, "grabbed", 0, "", stepGrabbed, "submitting planned release as "+fresh.Transfer)
	if deleted, e := s.db.DownloadDeletionRequested(ctx, fresh.ID, fresh.GenerationKey); e != nil {
		return false, e
	} else if deleted {
		return false, nil
	}
	handle, err := addToClient(ctx, client, payload.URL, cfg.Category, fresh.ReleaseTitle, fresh.Transfer, payload.Priority, deliveryExpected, false)
	if err != nil {
		if permanentSubmissionRefusal(err) {
			reason := "client permanently rejected the exact planned submission: " + err.Error()
			if e := s.db.RejectDownloadSubmission(context.WithoutCancel(ctx), fresh.ID, fresh.GenerationKey, fresh.Transfer, reason); e != nil {
				return false, e
			}
			return false, nil
		}
		if e := s.db.SetSubmissionPhase(context.WithoutCancel(ctx), fresh.ID, "uncertain"); e != nil {
			return false, e
		}
		if e := s.db.UpdateDownloadState(context.WithoutCancel(ctx), fresh.ID, "grabbed", 0, "submission uncertain; reconciling before any retry"); e != nil {
			return false, e
		}
		if requestTokenIdempotent {
			if _, e := s.db.ScheduleRunnerSubmissionRetry(context.WithoutCancel(ctx), fresh.ID, fresh.GenerationKey, time.Now(), err.Error(), submissionRetryDeadline(err)); e != nil {
				return false, e
			}
		}
		return false, nil
	}
	if handle == "" {
		if !exactTransferCorrelation {
			if err = s.db.SetSubmissionPhase(context.WithoutCancel(ctx), fresh.ID, "uncertain"); err != nil {
				return false, err
			}
			return false, s.db.UpdateDownloadState(context.WithoutCancel(ctx), fresh.ID, "grabbed", 0, "client accepted without an exact handle or transfer correlation; review required")
		}
		err = s.db.RecordHandlelessSubmission(context.WithoutCancel(ctx), fresh.ID, fresh.GenerationKey, fresh.Transfer)
	} else {
		err = s.db.RecordDownloadSubmission(context.WithoutCancel(ctx), fresh.ID, fresh.GenerationKey, fresh.Transfer, string(handle))
	}
	if err != nil {
		return false, fmt.Errorf("persist planned submission acknowledgement: %w", err)
	}
	return true, nil
}

// RunSeasonCoordinator repairs pending dispatch and reconciles bounded claims.
func (s *Service) RecoverSeasonSubmissions(ctx context.Context) error {
	_, err := s.db.W.ExecContext(ctx, `UPDATE downloads SET submission_phase='uncertain' WHERE submission_phase='submitting'`)
	return err
}
func (s *Service) RunSeasonCoordinator(ctx context.Context) {
	timer := time.NewTicker(30 * time.Second)
	defer timer.Stop()
	for {
		s.reconcileSeasonPlans(ctx)
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
	}
}
func (s *Service) reconcileSeasonPlans(ctx context.Context) {
	ctx, releaseWork, admissionErr := ports.EnterWork(ctx, s.admission, "reconcileSeasonPlans")
	if admissionErr != nil {
		return
	}
	defer releaseWork()
	if err := s.recoverFailedSeasonSearches(ctx); err != nil {
		s.log.Warn("failed season search recovery deferred", "err", err)
	}
	rows, err := s.db.R.QueryContext(ctx, `SELECT id FROM acquisition_plans WHERE state IN ('admitted','dispatching','active','cancel_requested') ORDER BY id`)
	if err != nil {
		return
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if e := rows.Scan(&id); e == nil {
			ids = append(ids, id)
		}
	}
	_ = rows.Close()
	for _, id := range ids {
		p, e := s.db.GetAcquisitionPlan(ctx, id)
		if e != nil {
			continue
		}
		dls, e := s.db.PlanDownloads(ctx, id)
		if e != nil {
			continue
		}
		pending := false
		active := false
		parked := false
		terminal := true
		for _, dl := range dls {

			if dl.SubmissionPhase == "pending" {
				pending = true
				terminal = false
			}
			if dl.State != "imported" && dl.State != "failed" && !dl.Superseded {
				terminal = false
				active = true
			}
			if dl.ParkedAt.UnixMilli() > 0 {
				parked = true
			}
		}
		if pending && p.State != "cancel_requested" && time.Since(p.AddedAt) < 48*time.Hour {
			if e = s.dispatchPlan(ctx, id); e != nil {
				s.log.Warn("planned dispatch deferred", "plan", id, "err", e)
			}
		}
		if terminal || parked || time.Since(p.AddedAt) >= 48*time.Hour || p.State == "cancel_requested" {
			state := "settled_with_reservations"
			if terminal {
				state = "completed"
			}
			if p.State == "cancel_requested" {
				state = "cancelled"
			}
			if e = s.settleSeasonPlan(ctx, p, dls, state); e != nil {
				s.log.Warn("plan settlement pending", "plan", id, "err", e)
			}
		} else if !active && !pending {
			_ = s.db.UpdatePlanState(ctx, id, "needs_replan")
		}
	}
}
func (s *Service) settleSeasonPlan(ctx context.Context, p sqlite.AcquisitionPlan, dls []sqlite.Download, state string) error {
	tx, err := s.db.W.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	now := time.Now().UnixMilli()
	for _, dl := range dls {
		var phase, actualState string
		var superseded bool
		if err = tx.QueryRowContext(ctx, `SELECT submission_phase,state,superseded FROM downloads WHERE id=?`, dl.ID).Scan(&phase, &actualState, &superseded); err != nil {
			return err
		}
		dl.SubmissionPhase, dl.State, dl.Superseded = phase, actualState, superseded
		if dl.SubmissionPhase == "pending" {
			if _, err = tx.ExecContext(ctx, `UPDATE downloads SET state='failed',submission_phase='rejected',superseded=1,reserved_episodes='[]',wantables='[]',error='unsubmitted intent closed at scope settlement' WHERE id=? AND submission_phase='pending'`, dl.ID); err != nil {
				return err
			}
		} else if dl.State != "imported" && dl.State != "failed" && !dl.Superseded {
			if _, err = tx.ExecContext(ctx, `UPDATE downloads SET parked_at=CASE WHEN parked_at=0 THEN ? ELSE parked_at END,parked_reason=CASE WHEN parked_reason='' THEN 'scope settled; episode custody retained' ELSE parked_reason END WHERE id=?`, now, dl.ID); err != nil {
				return err
			}
		}
	}
	if _, err = tx.ExecContext(ctx, `UPDATE acquisition_plans SET state=?,revision=revision+1,updated_at=? WHERE id=? AND state IN ('admitted','dispatching','active','cancel_requested')`, state, now, p.ID); err != nil {
		return err
	}
	// Enqueue intent and scope transition share a transaction. A no-work successor
	// terminates immediately; dedupe prevents restart from multiplying work.
	if state == "cancelled" {
		return tx.Commit()
	}
	successor := seasonCheckpoint{Version: 1, ItemID: p.MediaItemID, CopyID: p.CopyID, Season: p.Season, Trigger: "plan_settlement", ReplacementOrigin: p.ReplacementOrigin}
	checkpoint, _ := json.Marshal(successor)
	if _, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO jobs(kind,payload,priority,run_after,dedupe_key,created_at,updated_at) VALUES(?,?,50,?,?,?,?)`, SeasonSearchJobKind, string(checkpoint), now, successor.jobKey(), now, now); err != nil {
		return err
	}
	return tx.Commit()
}
func (s *Service) observeUncertain(ctx context.Context, dl sqlite.Download, cfg ports.ClientConfig, statuses []ports.DownloadStatus, complete bool) {
	if dl.SubmissionPhase != "uncertain" && dl.SubmissionPhase != "submitting" {
		return
	}
	unlock := s.lockDownload(dl.ID)
	defer unlock()
	fresh, err := s.db.GetDownload(ctx, dl.ID)
	if err != nil || fresh.Superseded {
		return
	}
	dl = fresh
	if dl.SubmissionPhase != "uncertain" && dl.SubmissionPhase != "submitting" {
		return
	}
	// Managed manual requests are deliberately allowed to submit the same
	// release more than once. A title-only inventory match could bind two
	// deliberate requests to one job, and an empty inventory cannot prove
	// absence for a client without exact request-token support. Their exact
	// transfer token is reconciled through RequestAdmissionProtocol instead.
	if dl.Intent == GrabIntentManualAdditional || dl.ExactTransferCorrelation || dl.RequestTokenIdempotent || dl.DeliveryExpected {
		return
	}
	// A Runner row's submission is confirmed by its request receipt
	// (confirmAdmissions), never by inventory guessing, and never parked.
	if isRunnerClient(s.newClient(cfg)) {
		return
	}
	now := time.Now()
	var ob executionObservation
	_ = json.Unmarshal([]byte(dl.Observation), &ob)
	fp := clientFingerprint(cfg)
	matches := 0
	for _, st := range statuses {
		if dl.Handle != "" && string(st.Handle) == dl.Handle || normalizeRelease(st.Name) == normalizeRelease(dl.ReleaseTitle) {
			matches++
		}
	}
	if matches > 0 {
		ob.AbsenceSince = time.Time{}
		ob.Inventories = 0
		_ = s.db.UpdateDownloadObservation(ctx, dl.ID, ob)
		if matches > 1 {
			_ = s.db.ParkDownload(ctx, dl.ID, "ambiguous client inventory match; review required")
		}
		return
	}
	if !complete {
		ob.AbsenceSince = time.Time{}
		ob.Inventories = 0
		if now.Sub(dl.AddedAt) >= 30*time.Minute {
			_ = s.db.ParkDownload(ctx, dl.ID, "uncertain submission; client inventory unavailable")
		}
		_ = s.db.UpdateDownloadObservation(ctx, dl.ID, ob)
		return
	}
	if ob.Config != fp || ob.LastInventory.IsZero() || now.Sub(ob.LastInventory) > 6*time.Hour {
		ob.AbsenceSince = now
		ob.Inventories = 0
	}
	ob.Config = fp
	ob.LastInventory = now
	ob.Inventories++
	if now.Sub(dl.AddedAt) >= 30*time.Minute && ob.Inventories >= 3 && now.Sub(ob.AbsenceSince) >= 30*time.Minute {
		_ = s.db.ParkDownload(ctx, dl.ID, "submission uncertain; episode reserved while inventories continue")
	}
	if !ob.AbsenceSince.IsZero() && now.Sub(ob.AbsenceSince) >= 7*24*time.Hour && dl.PlanID != 0 && !persistedDownloadHeld(dl.RunnerControl) && !operatorCancelled(&dl) {
		if err = s.releaseUncertainRisk(ctx, dl, ob); err != nil {
			s.log.Warn("uncertain risk retry pending", "download", dl.ID, "err", err)
		}
		return
	}
	_ = s.db.UpdateDownloadObservation(ctx, dl.ID, ob)
}
func (s *Service) releaseUncertainRisk(ctx context.Context, dl sqlite.Download, ob executionObservation) error {
	if time.Since(ob.LastInventory) > 5*time.Minute {
		return fmt.Errorf("final inventory stale")
	}
	origin := &sqlite.SeasonReplacementOrigin{DownloadID: dl.ID, GenerationKey: dl.GenerationKey}
	tx, err := s.db.W.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	ob.DuplicateRisk = true
	raw, _ := json.Marshal(ob)
	now := time.Now().UnixMilli()
	result, err := tx.ExecContext(ctx, `UPDATE downloads SET superseded=1,parked_at=0,parked_reason='retry_with_duplicate_risk',reserved_episodes='[]',wantables='[]',observation=?,error='Possible duplicate: uncertain original submission retried after seven days of complete successful inventories',updated_at=? WHERE id=? AND generation_key=? AND superseded=0 AND submission_phase IN ('submitting','uncertain')
		AND NOT EXISTS (SELECT 1 FROM download_dispositions x WHERE x.download_id=downloads.id AND x.generation_key=downloads.generation_key)`, string(raw), now, dl.ID, dl.GenerationKey)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil || n == 0 {
		return err
	}
	successor := seasonCheckpoint{Version: 1, ItemID: dl.MediaItemID, CopyID: dl.CopyID, Season: dl.Season, Trigger: "retry_with_duplicate_risk", OriginalDownloadID: dl.ID, ReplacementOrigin: origin}
	p, _ := json.Marshal(successor)
	if _, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO jobs(kind,payload,priority,run_after,dedupe_key,created_at,updated_at) VALUES(?,?,50,?,?,?,?)`, SeasonSearchJobKind, string(p), now, successor.jobKey(), now, now); err != nil {
		return err
	}
	warning, _ := json.Marshal(map[string]any{"originalDownloadId": dl.ID, "evidenceSince": ob.AbsenceSince, "warning": "Possible duplicate: absence is not proof of nonacceptance"})
	if _, err = tx.ExecContext(ctx, `INSERT INTO history_events(ts,type,media_item_id,release_title,data) VALUES(?,'retry_with_duplicate_risk',?,?,?)`, now, dl.MediaItemID, dl.ReleaseTitle, string(warning)); err != nil {
		return err
	}
	return tx.Commit()
}
func (s *Service) effectiveImportAllowlist(ctx context.Context, dl sqlite.Download) ([]int64, error) {
	if operatorCancelled(&dl) {
		return nil, fmt.Errorf("operator cancellation prohibits automatic publication")
	}
	if dl.Superseded {
		return nil, fmt.Errorf("superseded submission cannot publish; possible duplicate requires review")
	}
	p, err := s.db.GetAcquisitionPlan(ctx, dl.PlanID)
	if err != nil {
		return nil, err
	}
	if p.State == "cancel_requested" || p.State == "cancelled" {
		return nil, fmt.Errorf("cancelled plan cannot publish automatically")
	}
	var facts seasonDecision
	if err = json.Unmarshal(p.Decision, &facts); err != nil {
		return nil, err
	}
	allowed := slices.Clone(facts.ImportAllowlists[acquisitionplan.CandidateKey(dl.CandidateKey)])
	var pack bool
	var payload []acquisitionplan.EpisodeKey
	for _, c := range facts.Candidates {
		if string(c.Key) == dl.CandidateKey {
			pack = c.Pack
			payload = c.Payload
		}
	}
	if !pack {
		return allowed, nil
	}
	rows, err := s.db.PlanDownloads(ctx, dl.PlanID)
	if err != nil {
		return nil, err
	}
	reservations, err := s.db.ListDownloadReservations(ctx)
	if err != nil {
		return nil, err
	}
	for ep, key := range facts.Plan.Providers {
		if string(key) == dl.CandidateKey || !slices.Contains(payload, ep) {
			continue
		}
		var failed *sqlite.Download
		for i := range rows {
			r := &rows[i]
			if r.CandidateKey == string(key) && r.State == "failed" && r.SubmissionPhase != "uncertain" && r.SubmissionPhase != "submitting" && !persistedDownloadHeld(r.RunnerControl) && !r.Superseded && !operatorCancelled(r) {
				failed = r
				break
			}
		}
		if failed == nil {
			continue
		}
		occupied := false
		for _, r := range reservations {
			if r.ID != dl.ID && r.ID != failed.ID && r.MediaItemID == dl.MediaItemID && r.CopyID == dl.CopyID && (slices.Contains(r.ReservedEpisodes, int64(ep)) || slices.Contains(r.WantableIDs, seasonIdentityForDownload(dl)) || s.downloadReservesEpisode(ctx, r, int64(ep))) {
				occupied = true
			}
		}
		if !occupied {
			allowed = append(allowed, int64(ep))
			_ = s.db.AddHistory(ctx, "planned_pack_fallback", dl.MediaItemID, dl.ReleaseTitle, map[string]any{"episodeId": ep, "failedDownloadId": failed.ID})
		}
	}
	// Updating the row's exact reservation under the import lock fences successor
	// admission until publication. The immutable decision itself is unchanged.
	raw, _ := json.Marshal(allowed)
	wants := slices.Clone(dl.WantableIDs)
	item, e := s.db.GetMediaItemFull(ctx, dl.MediaItemID)
	if e != nil {
		return nil, e
	}
	for _, season := range item.Seasons {
		for _, episode := range season.Episodes {
			if !slices.Contains(allowed, episode.ID) {
				continue
			}
			want := fmt.Sprintf("episode:%d:%d:%d", dl.MediaItemID, season.Number, episode.EpisodeNumber)
			if dl.CopyID != 0 {
				want += fmt.Sprintf(":c%d", dl.CopyID)
			}
			if !slices.Contains(wants, want) {
				wants = append(wants, want)
			}
		}
	}
	wantJSON, _ := json.Marshal(wants)
	_, err = s.db.W.ExecContext(ctx, `UPDATE downloads SET reserved_episodes=?,wantables=? WHERE id=? AND superseded=0`, string(raw), string(wantJSON), dl.ID)
	return allowed, err
}

func seasonIdentityForDownload(dl sqlite.Download) string {
	id := fmt.Sprintf("season:%d:%d", dl.MediaItemID, dl.Season)
	if dl.CopyID != 0 {
		id += fmt.Sprintf(":c%d", dl.CopyID)
	}
	return id
}
func (s *Service) downloadReservesEpisode(ctx context.Context, dl sqlite.Download, episodeID int64) bool {
	for _, id := range dl.WantableIDs {
		w, err := s.wantableFromID(ctx, id)
		if ep, ok := w.(domain.EpisodeWantable); err == nil && ok && ep.EpisodeID == episodeID {
			return true
		}
	}
	return false
}

// ResolveReservation is a deliberate operator acknowledgment, never absence
// proof. Keep the original identity and block its late automatic publication.
func (s *Service) ResolveReservation(ctx context.Context, id int64) error {
	unlock := s.lockDownload(id)
	defer unlock()
	// The download lock keeps its title stable while we take that title.
	owner, err := s.db.GetDownload(ctx, id)
	if err != nil {
		return err
	}
	ctx, releaseTarget := s.lockImportTarget(ctx, owner.MediaItemID)
	defer releaseTarget()
	dl, err := s.db.GetDownload(ctx, id)
	if err != nil {
		return err
	}
	if dl.MediaItemID != owner.MediaItemID {
		return fmt.Errorf("download changed title while resolving; try again")
	}
	if dl.Superseded {
		return nil
	}
	if dl.CleanupPending || dl.State == "imported" || dl.State == "importing" || (dl.SubmissionPhase != "uncertain" && dl.ParkedAt.UnixMilli() <= 0) {
		return fmt.Errorf("row has no resolvable uncertain or cancelled reservation")
	}
	tx, err := s.db.W.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(ctx, `UPDATE downloads SET superseded=1,parked_at=0,parked_reason='operator_acknowledged_duplicate_risk',wantables='[]',reserved_episodes='[]',error='Possible duplicate: operator released original custody; deliberate Search may acquire a replacement',updated_at=? WHERE id=? AND superseded=0`, time.Now().UnixMilli(), id)
	if err != nil {
		return err
	}
	warning, _ := json.Marshal(map[string]any{"originalDownloadId": id, "warning": "Possible duplicate: operator acknowledgment, not proof of nonacceptance"})
	_, err = tx.ExecContext(ctx, `INSERT INTO history_events(ts,type,media_item_id,release_title,data) VALUES(?,'operator_acknowledged_duplicate_risk',?,?,?)`, time.Now().UnixMilli(), dl.MediaItemID, dl.ReleaseTitle, string(warning))
	if err != nil {
		return err
	}
	return tx.Commit()
}

// Called under the common admission/import mutex. Only a conditional pending
// claim can yield to an explicit manual choice; possibly sent rows keep custody.
func (s *Service) closePendingForManual(ctx context.Context, dl sqlite.Download) (bool, error) {
	tx, err := s.db.W.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	result, err := tx.ExecContext(ctx, `UPDATE downloads SET state='failed',submission_phase='rejected',superseded=1,wantables='[]',reserved_episodes='[]',error='unsubmitted intent superseded by explicit manual choice' WHERE id=? AND submission_phase='pending' AND state='planned'`, dl.ID)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	if err != nil || n == 0 {
		return false, err
	}
	_, err = tx.ExecContext(ctx, `UPDATE acquisition_plans SET replan_pending=1 WHERE id=?`, dl.PlanID)
	if err != nil {
		return false, err
	}
	return true, tx.Commit()
}

func wantablesOverlap(row sqlite.Download, wants []string) bool {
	for _, want := range wants {
		if wantableOnRow(row, want) {
			return true
		}
		candidate := sqlite.Download{WantableIDs: []string{want}}
		for _, existing := range row.WantableIDs {
			if wantableOnRow(candidate, existing) {
				return true
			}
		}
	}
	return false
}
