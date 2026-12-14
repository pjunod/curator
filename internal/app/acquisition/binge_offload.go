package acquisition

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"

	"github.com/pjunod/monarr/internal/infra/sqlite"
)

// Binge plan offloads (ADR 0033 §5). The plan decides which of its files go
// behind the group; each goes as an ordinary episode-scope Offload (ADR
// 0028), the path the after-watching rule uses, with the preview
// fingerprint, history, fences and Cinema sub-deliveries of any Offload.
// There is no second deletion path.

// BingeOffload is one plan offload: a group of episodes sharing files, every
// one of which the plan lets go, and the plan's files that cover them.
type BingeOffload struct {
	PlanID, ItemID int64
	// EpisodeID is the group's first episode, the Offload's scope; Episodes
	// is every episode of the group.
	EpisodeID int64
	Episodes  []int64
	// FileIDs are the files the plan decided on, every one carrying its id.
	FileIDs []int64
}

// BingeOffloadOutcome is what one OffloadBingeEpisodes call did.
type BingeOffloadOutcome struct {
	Started bool
	// Exists: the request already has an Offload, running, finished, or
	// stopped by a person (which the plan respects: only new files make a
	// new request).
	Exists bool
	// Waiting says why nothing started now; the next pass tries again.
	Waiting string
}

// BingeOffloadRequestPrefix starts the request id of every offload the plan
// starts.
func BingeOffloadRequestPrefix(planID int64) string { return fmt.Sprintf("binge:%d:", planID) }

// BingeOffloadRequestID names one plan offload. It carries the file ids, so
// a retry of the same files is idempotent while a re-acquired episode (new
// files) is a new request.
func BingeOffloadRequestID(o BingeOffload) string {
	ids := slices.Clone(o.FileIDs)
	slices.Sort(ids)
	h := sha256.New()
	for _, id := range ids {
		fmt.Fprintf(h, "%d,", id)
	}
	return fmt.Sprintf("%s%d:e%d:%s", BingeOffloadRequestPrefix(o.PlanID), o.ItemID, o.EpisodeID, hex.EncodeToString(h.Sum(nil))[:16])
}

// OffloadBingeEpisodes starts one plan offload, unless its request already
// has an Offload. It starts nothing, and says why, while higher-class work
// holds the show's device, while the Offload would be blocked (a download or
// import on the episodes, an unreadable share), while Cinema would drop the
// title's watch history, or when the Offload would delete any file the plan
// did not decide on or offload any episode outside the group: the files
// changed since the plan looked, and its next pass looks again.
func (s *Service) OffloadBingeEpisodes(ctx context.Context, o BingeOffload) (BingeOffloadOutcome, error) {
	var out BingeOffloadOutcome
	if o.PlanID == 0 || o.ItemID == 0 || o.EpisodeID == 0 || len(o.FileIDs) == 0 {
		return out, fmt.Errorf("%w: a plan offload names its plan, show, episode and files", ErrInvalidOffload)
	}
	requestID := BingeOffloadRequestID(o)
	if _, err := s.db.OffloadOperationByRequest(ctx, requestID); err == nil {
		out.Exists = true
		return out, nil
	} else if !errors.Is(err, sqlite.ErrNotFound) {
		return out, err
	}
	if path, err := s.db.ImportDestination(ctx, o.ItemID, 0); err == nil && path != "" {
		if why := s.offloadYield(s.offloadDevices(ctx, []string{path})); why != "" {
			out.Waiting = why
			return out, nil
		}
	}
	req := OffloadRequest{ItemID: o.ItemID, Scope: "episode", EpisodeID: o.EpisodeID}
	plan, err := s.planOffload(ctx, req)
	if err != nil {
		return out, err
	}
	p := plan.preview
	switch {
	case p.CinemaWarning:
		out.Waiting = "Cinema does not keep watch history for offloaded titles: " + p.Cinema
		return out, nil
	case p.Blocked != nil:
		out.Waiting = p.Blocked.Message
		return out, nil
	}
	files := map[int64]bool{}
	for _, id := range o.FileIDs {
		files[id] = true
	}
	for _, f := range plan.files {
		if f.Kind == "media" && !files[f.FileID] {
			out.Waiting = "the episode's files changed"
			return out, nil
		}
	}
	for _, id := range plan.episodes {
		if !slices.Contains(o.Episodes, id) {
			out.Waiting = "the episode's files changed"
			return out, nil
		}
	}
	req.RequestID, req.PlanFingerprint = requestID, p.Fingerprint
	if _, err := s.StartOffload(ctx, req); err != nil {
		var blocked *OffloadBlockedError
		switch {
		case errors.As(err, &blocked):
			out.Waiting = blocked.Blocked.Message
			return out, nil
		case errors.Is(err, ErrOffloadStalePreview):
			out.Waiting = "the episode's files changed"
			return out, nil
		}
		return out, err
	}
	out.Started = true
	return out, nil
}

// StopQueuedBingeOffloads cancels the plan's offloads that have not started
// deleting (ADR 0033 §7: ending a plan stops offloads not yet started). An
// offload already running finishes, as ADR 0028 §6 requires.
func (s *Service) StopQueuedBingeOffloads(ctx context.Context, planID int64) error {
	n, err := s.db.CancelQueuedOffloads(ctx, BingeOffloadRequestPrefix(planID))
	if err != nil || n == 0 {
		return err
	}
	s.InvalidateWanted()
	s.dispatchOffloads(s.rematchBase())
	return nil
}
