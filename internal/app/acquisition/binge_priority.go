package acquisition

import (
	"context"
	"errors"
	"fmt"
	"time"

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

// bingePriorityCallTimeout bounds each Runner request of a priority pass, so
// an unreachable Runner costs the worker seconds, never the 30 s client
// timeout per job.
const bingePriorityCallTimeout = 5 * time.Second

// errBingePriorityRefused: Runner answered 404 to the change while the job is
// still in its queue (it refused and rolled the change back). Curator keeps
// the priority it last set and tries again on the next pass.
var errBingePriorityRefused = errors.New("the runner refused the priority change")

// clientFailure marks an error from the download client itself (transport,
// timeout, a refusal it answered with an error): the pass stops talking to
// that client until the next one.
type clientFailure struct{ err error }

func (c clientFailure) Error() string { return c.err.Error() }
func (c clientFailure) Unwrap() error { return c.err }

// ReconcileBingePriorities brings a plan's queued grabs (planID 0: every
// plan's, ended ones included) to the priority the plan wants. It runs on
// the binge priority worker, never under a plan lock. It returns the
// failures, already logged once per client, joined.
func (s *Service) ReconcileBingePriorities(ctx context.Context, planID int64) error {
	s.bingePriorityMu.Lock()
	defer s.bingePriorityMu.Unlock()
	if planID == 0 {
		// Grabs that left the queue are no longer Curator's to order: forget
		// what was set on them, so the pass reads only live jobs.
		if _, err := s.db.ForgetFinishedBingePriorities(ctx); err != nil {
			return err
		}
	}
	jobs, err := s.db.BingePriorityJobs(ctx, planID)
	if err != nil {
		return err
	}
	clients := map[int64]ports.JobPrioritizer{}
	failed := map[int64]error{} // clients whose first request failed this pass
	skipped := map[int64]int{}  // jobs not tried because their client failed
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
		if want == j.Last && j.Next == nil {
			continue
		}
		if failed[j.ClientID] != nil {
			skipped[j.ClientID]++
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
		err := s.setBingePriority(ctx, client, j, want)
		var cf clientFailure
		switch {
		case err == nil:
		case errors.As(err, &cf):
			failed[j.ClientID] = cf.err
			errs = append(errs, fmt.Errorf("client %d: %w", j.ClientID, cf.err))
		default: // refused (retried next pass) or a database error
			errs = append(errs, fmt.Errorf("download %d: %w", j.DownloadID, err))
		}
	}
	// One line per unreachable client per pass, however many jobs wait.
	for id, err := range failed {
		s.log.Warn("binge: a download client did not take Runner priority changes; retrying on the next pass",
			"client", id, "jobs_waiting", logging.SafeInt(int64(skipped[id]+1)), "err", logging.SafeErr(err))
	}
	return errors.Join(errs...)
}

// setBingePriority changes one job from the priority Curator last set to
// want, unless a person changed it by hand.
//
// Runner has no compare-and-set, so a person's change made between the read
// and the write is overwritten (ADR 0033 §9 records this). A job id Runner
// reused for another job after losing its queue reads as a hand-set
// priority, so Curator releases it rather than reordering a stranger.
func (s *Service) setBingePriority(ctx context.Context, client ports.JobPrioritizer, j sqlite.BingePriorityJob, want int) error {
	h := ports.Handle(j.Handle)
	current, found, err := s.readJobPriority(ctx, client, h)
	if err != nil {
		return err
	}
	if !found {
		// Gone from the queue: the reducer sees it finish or fail.
		return nil
	}
	if j.Next != nil && current == *j.Next && current != j.Last {
		// Curator's own write whose record was lost (the change reached
		// Runner, the database write after it did not): adopt it.
		if _, err := s.db.SetBingeRunnerPriority(ctx, j.DownloadID, j.Generation, j.Last, &current); err != nil {
			return err
		}
		j.Last, j.Next = current, nil
	}
	if current != j.Last {
		// Set by hand, even to the very value Curator wants next: never
		// overwritten, and never looked at again.
		if _, err := s.db.SetBingeRunnerPriority(ctx, j.DownloadID, j.Generation, j.Last, nil); err != nil {
			return err
		}
		s.log.Info("binge: a plan grab's Runner priority was changed by hand; leaving it alone",
			"plan", j.PlanID, "download", j.DownloadID, "priority", logging.SafeInt(int64(current)))
		return nil
	}
	if current == want {
		if j.Next == nil {
			return nil
		}
		// The change in flight never landed and is no longer wanted.
		_, err := s.db.SetBingeRunnerPriority(ctx, j.DownloadID, j.Generation, j.Last, &want)
		return err
	}
	if ok, err := s.db.IntendBingeRunnerPriority(ctx, j.DownloadID, j.Generation, j.Last, want); err != nil || !ok {
		return err
	}
	call, cancel := context.WithTimeout(ctx, bingePriorityCallTimeout)
	applied, err := client.SetJobPriority(call, h, want)
	cancel()
	if err != nil {
		return clientFailure{err}
	}
	if !applied {
		// 404: the job is gone, or Runner refused the change and rolled it
		// back. Only a second read tells which; neither records want.
		now, found, err := s.readJobPriority(ctx, client, h)
		if err != nil || !found {
			return err
		}
		if now == j.Last {
			// Refused for certain: forget the intent, or a priority a person
			// later sets to the same value would pass for Curator's own.
			if _, err := s.db.SetBingeRunnerPriority(ctx, j.DownloadID, j.Generation, j.Last, &now); err != nil {
				return err
			}
		}
		return errBingePriorityRefused
	}
	_, err = s.db.SetBingeRunnerPriority(ctx, j.DownloadID, j.Generation, j.Last, &want)
	return err
}

// readJobPriority reads a job's priority within the per-call timeout.
func (s *Service) readJobPriority(ctx context.Context, client ports.JobPrioritizer, h ports.Handle) (int, bool, error) {
	call, cancel := context.WithTimeout(ctx, bingePriorityCallTimeout)
	defer cancel()
	p, found, err := client.JobPriority(call, h)
	if err != nil {
		return 0, false, clientFailure{err}
	}
	return p, found, nil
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
