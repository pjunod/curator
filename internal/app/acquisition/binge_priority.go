package acquisition

import (
	"context"
	"errors"
	"fmt"

	"github.com/pjunod/monarr/internal/infra/logging"
	"github.com/pjunod/monarr/internal/infra/sqlite"
	"github.com/pjunod/monarr/internal/ports"
)

// Binge plan Runner priority (ADR 0033 §9): a plan grab is admitted at the
// priority its target wants (Grab), and ReconcileBingePriorities moves the
// plan's jobs still in Runner's queue as the window moves, through Runner's
// existing PUT /api/v1/jobs/{id}/priority. A grab the window no longer
// covers, and every grab of a plan that ended, goes back to the show's
// ordinary priority.
//
// Rules for the call:
//   - only when the wanted priority differs from the one Curator last set,
//     so a settled plan costs no request;
//   - only while Runner still reports the one Curator last set: a priority a
//     person set by hand is never overwritten, and the job is left alone for
//     good;
//   - a client that cannot change a job's priority keeps the one it was
//     admitted with, without an error;
//   - a failure is logged and retried on the next pass; it never blocks
//     acquisition.

// ReconcileBingePriorities brings a plan's queued grabs (planID 0: every
// plan's, ended ones included) to the priority the plan wants. It returns
// the failures, already logged, joined.
func (s *Service) ReconcileBingePriorities(ctx context.Context, planID int64) error {
	s.bingePriorityMu.Lock()
	defer s.bingePriorityMu.Unlock()
	jobs, err := s.db.BingePriorityJobs(ctx, planID)
	if err != nil {
		return err
	}
	clients := map[int64]ports.JobPrioritizer{}
	ordinary := map[int64]int{}
	var errs []error
	for _, j := range jobs {
		want := j.Wanted
		if want == 0 {
			p, ok := ordinary[j.MediaItemID]
			if !ok {
				if p, err = s.ordinaryPriority(ctx, j.MediaItemID); err != nil {
					errs = append(errs, fmt.Errorf("download %d: %w", j.DownloadID, err))
					continue
				}
				ordinary[j.MediaItemID] = p
			}
			want = p
		} else {
			want = sqlite.BingePriority(want)
		}
		if want == j.Last {
			continue
		}
		client, cached := clients[j.ClientID]
		if !cached {
			client = s.jobPrioritizer(ctx, j.ClientID)
			clients[j.ClientID] = client
		}
		if client == nil {
			continue
		}
		if err := s.setBingePriority(ctx, client, j, want); err != nil {
			s.log.Warn("binge: could not change a plan grab's Runner priority; retrying on the next pass",
				"plan", j.PlanID, "download", j.DownloadID, "priority", logging.SafeInt(int64(want)), "err", logging.SafeErr(err))
			errs = append(errs, fmt.Errorf("download %d: %w", j.DownloadID, err))
		}
	}
	return errors.Join(errs...)
}

// setBingePriority changes one job from the priority Curator last set to
// want, unless a person changed it by hand.
func (s *Service) setBingePriority(ctx context.Context, client ports.JobPrioritizer, j sqlite.BingePriorityJob, want int) error {
	current, found, err := client.JobPriority(ctx, ports.Handle(j.Handle))
	if err != nil {
		return err
	}
	if !found {
		// Gone from the queue: the reducer sees it finish or fail.
		return nil
	}
	if current != j.Last {
		// Set by hand: never overwritten, and never looked at again.
		if _, err := s.db.SetBingeRunnerPriority(ctx, j.DownloadID, j.Generation, j.Last, nil); err != nil {
			return err
		}
		s.log.Info("binge: a plan grab's Runner priority was changed by hand; leaving it alone",
			"plan", j.PlanID, "download", j.DownloadID, "priority", logging.SafeInt(int64(current)))
		return nil
	}
	if err := client.SetJobPriority(ctx, ports.Handle(j.Handle), want); err != nil {
		return err
	}
	_, err = s.db.SetBingeRunnerPriority(ctx, j.DownloadID, j.Generation, j.Last, &want)
	return err
}

// ordinaryPriority is the priority an ordinary grab of the show's primary
// gets: what a plan grab returns to.
func (s *Service) ordinaryPriority(ctx context.Context, itemID int64) (int, error) {
	item, err := s.db.GetMediaItemFull(ctx, itemID)
	if err != nil {
		return 0, err
	}
	return s.downloadPriority(ctx, item, 0)
}

// jobPrioritizer is the client a download went to, when it can change a
// queued job's priority; nil otherwise (no-op, not an error).
func (s *Service) jobPrioritizer(ctx context.Context, clientID int64) ports.JobPrioritizer {
	if clientID == 0 {
		return nil
	}
	cfg, err := s.db.GetDownloadClient(ctx, clientID)
	if err != nil {
		if !errors.Is(err, sqlite.ErrNotFound) {
			s.log.Warn("binge: could not read a download client for Runner priority", "client", clientID, "err", logging.SafeErr(err))
		}
		return nil
	}
	p, _ := s.newClient(cfg).(ports.JobPrioritizer)
	return p
}
