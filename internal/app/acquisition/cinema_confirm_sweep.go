package acquisition

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"time"
)

// Asking Cinema about files nobody asked about.
//
// "In cinema" is decided only by Cinema's own per-file read-back of a scan
// request. Files imported before those requests were recorded, adopted by a
// library scan, or added by hand never had one, so their status stayed at
// "no scan request on record" until someone clicked Ask cinema to confirm on
// each item or episode. This sweep makes that request itself, a batch of
// items per run, so the panel fills in without a click.

const (
	// JobCinemaConfirm is the scheduled sweep's task name.
	JobCinemaConfirm = "cinema.confirm-sweep"
	// CinemaConfirmInterval is how often it runs.
	CinemaConfirmInterval = 15 * time.Minute
	// CinemaConfirmBatch bounds the items asked about per run, so a large
	// library reaches Cinema as a steady trickle rather than one burst.
	CinemaConfirmBatch = 25
	// cinemaConfirmBackpressure: with this many scan requests still waiting
	// for Cinema, the sweep skips its run rather than queue ahead of imports.
	cinemaConfirmBackpressure = 50
	// cinemaConfirmGrace leaves a just-written file to the import that wrote
	// it, which sends its own request.
	cinemaConfirmGrace = time.Hour
	// cinemaConfirmCursor is the app_meta key holding the last item asked
	// about. The sweep walks ids upward and wraps, so an item it cannot ask
	// about (no readable file) never holds back the rest.
	cinemaConfirmCursor = "cinema.confirm_sweep_cursor"
)

// ConfirmUnrequestedInCinema asks Cinema to confirm the files of the next
// batch of items that have no scan request on record. It returns how many
// items it asked about.
func (s *Service) ConfirmUnrequestedInCinema(ctx context.Context) (int, error) {
	var after int64
	switch raw, err := s.db.GetMeta(ctx, cinemaConfirmCursor); {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return 0, err
	default:
		after, _ = strconv.ParseInt(raw, 10, 64)
	}
	if pending, err := s.db.PendingCinemaRequests(ctx); err != nil || pending >= cinemaConfirmBackpressure {
		return 0, err
	}
	before := time.Now().Add(-cinemaConfirmGrace).UnixMilli()
	ids, err := s.db.ItemsWithUnrequestedFiles(ctx, after, before, CinemaConfirmBatch)
	if err != nil {
		return 0, err
	}
	if len(ids) == 0 && after > 0 {
		// End of the walk: start over from the lowest id, this run.
		if ids, err = s.db.ItemsWithUnrequestedFiles(ctx, 0, before, CinemaConfirmBatch); err != nil {
			return 0, err
		}
		if len(ids) == 0 {
			return 0, s.db.SetMeta(ctx, cinemaConfirmCursor, "0")
		}
	}
	asked := 0
	for _, id := range ids {
		asking := time.Now()
		settled := true
		switch _, err := s.ConfirmInCinema(ctx, id, 0); {
		case err == nil:
			asked++
		case errors.Is(err, ErrNoCinema):
			// No Cinema to ask: nothing to do until one is configured.
			return asked, nil
		case errors.Is(err, ErrNothingToConfirm):
			// No readable file for this item; the cursor moves past it.
		case ctx.Err() != nil:
			return asked, ctx.Err()
		default:
			// One item that cannot be asked about must not stall the rest;
			// it is tried again on the next pass.
			settled = false
			s.log.Warn("cinema confirm sweep: item skipped", "item", id, "err", err)
		}
		if settled {
			// Not asked again until a newer file appears.
			if err := s.db.MarkCinemaConfirmSwept(ctx, id, asking); err != nil {
				return asked, err
			}
		}
		if err := s.db.SetMeta(ctx, cinemaConfirmCursor, strconv.FormatInt(id, 10)); err != nil {
			return asked, err
		}
	}
	if asked > 0 {
		s.log.Info("asked cinema to confirm files with no scan request on record", "items", asked)
	}
	return asked, nil
}

// CinemaConfirmSweep is the scheduler entry point.
func (s *Service) CinemaConfirmSweep(ctx context.Context) error {
	_, err := s.ConfirmUnrequestedInCinema(ctx)
	return err
}
