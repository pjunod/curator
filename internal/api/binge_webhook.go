package api

import (
	"errors"
	"net/http"
	"time"

	apigen "github.com/pjunod/monarr/internal/api/gen"
	"github.com/pjunod/monarr/internal/app/binge"
	"github.com/pjunod/monarr/internal/domain"
	"github.com/pjunod/monarr/internal/infra/logging"
	"github.com/pjunod/monarr/internal/infra/sqlite"
)

// bingeService is the one Service every binge write goes through, so its
// per-plan locks serialise them; without Deps.Binge (tests) one is built
// once over Store.
func (s *Server) bingeService() *binge.Service {
	if s.deps.Binge != nil {
		return s.deps.Binge
	}
	s.bingeOnce.Do(func() { s.binge = binge.New(s.deps.Store, s.deps.Library, s.deps.Log) })
	return s.binge
}

// isBingeEvent reports the plan events of contract §4.8.
func isBingeEvent(event string) bool {
	switch event {
	case "binge_start", "binge_join", "binge_leave", "binge_end", "holder", "binge_sync", "binge_status":
		return true
	}
	return false
}

// plurxBinge answers the binge plan events (ADR 0033, contract §4.8). Every
// reply carries `state`: that is how Cinema tells this Curator keeps plans.
//
// Plan events act on a person, and a plan's members are Cinema identities
// that never match by name (§2), so an event whose identity cannot be
// verified against the connected Cinema is refused with 403 rather than
// kept by username as a watch would be.
func (s *Server) plurxBinge(w http.ResponseWriter, r *http.Request, body apigen.PlurxWatchedEvent) {
	issuer, ok := s.bingeIssuer(w, r, body)
	if !ok {
		return
	}
	person := binge.Person{Issuer: issuer}
	if body.UserId != nil {
		person.UserID = *body.UserId
	}
	if body.User != nil {
		person.Name = *body.User
	}
	person.Admin = body.Admin != nil && *body.Admin
	switch body.Event {
	case "binge_start", "binge_join", "binge_leave", "binge_end":
		if person.UserID == "" {
			writeError(w, http.StatusForbidden, "plan events need the Cinema user's identity")
			return
		}
	}
	svc := s.bingeService()
	ctx := r.Context()
	var (
		plan domain.BingePlan
		err  error
	)
	switch body.Event {
	case "binge_status":
		s.bingeStatus(w, r, body, person)
		return
	case "binge_start":
		itemID, tmdb, found := s.bingeShow(w, r, body)
		if !found {
			return
		}
		req := binge.StartRequest{Person: person, ItemID: itemID, TmdbID: tmdb}
		if body.From != nil {
			req.From = binge.Ep{Season: body.From.Season, Episode: body.From.Episode}
		}
		if body.Invitations != nil {
			req.Invitations = *body.Invitations
		}
		plan, err = svc.Start(ctx, req)
	case "holder":
		itemID, err2 := s.bingeLibraryShow(r, body)
		if err2 != nil {
			writeJSON(w, http.StatusOK, map[string]any{"matched": false, "state": "none"})
			return
		}
		h := domain.BingeHold{LastAt: eventTime(body)}
		if body.HolderRef != nil {
			h.Ref = *body.HolderRef
		}
		if body.Season != nil {
			h.Season = *body.Season
		}
		if body.Episode != nil {
			h.Episode = *body.Episode
		}
		h.Finished = body.Finished != nil && *body.Finished
		var held bool
		plan, held, err = svc.Hold(ctx, issuer, itemID, h)
		if err == nil && !held {
			writeJSON(w, http.StatusOK, map[string]any{"matched": false, "state": "none"})
			return
		}
	default:
		if body.PlanId == nil {
			writeError(w, http.StatusBadRequest, "plan_id is required")
			return
		}
		id := *body.PlanId
		switch body.Event {
		case "binge_join":
			req := binge.JoinRequest{Person: person, PlanID: id}
			if body.Invitation != nil {
				req.Invitation = *body.Invitation
			}
			if body.From != nil {
				req.From = &binge.Ep{Season: body.From.Season, Episode: body.From.Episode}
			}
			plan, err = svc.Join(ctx, req)
		case "binge_leave":
			plan, err = svc.Leave(ctx, person, id)
		case "binge_end":
			plan, err = svc.EndByPerson(ctx, person, id)
		case "binge_sync":
			var applied int
			plan, applied, err = svc.Sync(ctx, issuer, id, syncEntries(body), eventTime(body))
			if err == nil {
				writeJSON(w, http.StatusOK, map[string]any{"matched": true, "plan_id": plan.ID, "state": plan.State, "applied": applied})
				return
			}
		}
	}
	if s.bingeErr(w, err) {
		return
	}
	s.deps.Log.Info("plurx: binge event", "event", logging.Safe(body.Event), "plan", plan.ID, "user", logging.Safe(person.Name), "state", plan.State)
	writeJSON(w, http.StatusOK, map[string]any{"matched": true, "plan_id": plan.ID, "state": plan.State})
}

// bingeIssuer verifies that the event comes from the connected Cinema. With
// no connection, or another issuer, nothing about it can be trusted.
func (s *Server) bingeIssuer(w http.ResponseWriter, r *http.Request, body apigen.PlurxWatchedEvent) (string, bool) {
	if body.Issuer == nil || *body.Issuer == "" {
		writeError(w, http.StatusForbidden, "plan events need the Cinema issuer")
		return "", false
	}
	conn, err := s.deps.Store.CinemaConnection(r.Context())
	if err != nil && !errors.Is(err, sqlite.ErrNotFound) {
		s.acqErr(w, err)
		return "", false
	}
	if err != nil || conn.Issuer == "" || conn.ClientSecret == "" || conn.Issuer != *body.Issuer {
		writeError(w, http.StatusForbidden, "plan events need a verified identity from the connected Cinema")
		return "", false
	}
	return conn.Issuer, true
}

// bingeShow resolves binge_start's show: the library item when Curator has
// it, otherwise its tmdb id, which approval adds to the library.
func (s *Server) bingeShow(w http.ResponseWriter, r *http.Request, body apigen.PlurxWatchedEvent) (int64, int64, bool) {
	tmdb := int64(0)
	if body.Tmdb != nil {
		tmdb = *body.Tmdb
	}
	itemID, err := s.bingeLibraryShow(r, body)
	switch {
	case err == nil:
		item, err := s.deps.Store.GetMediaItemFull(r.Context(), itemID)
		if err != nil {
			s.acqErr(w, err)
			return 0, 0, false
		}
		if item.IDs.TMDB != 0 {
			tmdb = item.IDs.TMDB
		}
		return itemID, tmdb, true
	case errors.Is(err, sqlite.ErrNotFound) && tmdb > 0:
		return 0, tmdb, true
	case errors.Is(err, sqlite.ErrNotFound):
		writeError(w, http.StatusBadRequest, "a show Curator does not have needs its tmdb id")
	default:
		s.acqErr(w, err)
	}
	return 0, 0, false
}

func (s *Server) bingeLibraryShow(r *http.Request, body apigen.PlurxWatchedEvent) (int64, error) {
	tmdb, imdb := int64(0), ""
	if body.Tmdb != nil {
		tmdb = *body.Tmdb
	}
	if body.Imdb != nil {
		imdb = *body.Imdb
	}
	if tmdb == 0 && imdb == "" {
		return 0, sqlite.ErrNotFound
	}
	return s.deps.Store.FindItemByIDs(r.Context(), domain.KindSeries, tmdb, imdb)
}

// bingeStatus is the direct read: with show ids, that show's plan (or state
// none with the defaults); without, the asker's plans and plan_shows.
func (s *Server) bingeStatus(w http.ResponseWriter, r *http.Request, body apigen.PlurxWatchedEvent, asker binge.Person) {
	svc := s.bingeService()
	if (body.Tmdb == nil || *body.Tmdb == 0) && (body.Imdb == nil || *body.Imdb == "") {
		out, err := svc.PersonStatus(r.Context(), asker)
		if !s.bingeErr(w, err) {
			writeJSON(w, http.StatusOK, out)
		}
		return
	}
	tmdb := int64(0)
	if body.Tmdb != nil {
		tmdb = *body.Tmdb
	}
	itemID, err := s.bingeLibraryShow(r, body)
	if err != nil && !errors.Is(err, sqlite.ErrNotFound) {
		s.acqErr(w, err)
		return
	}
	out, err := svc.ShowStatus(r.Context(), itemID, tmdb, asker)
	if !s.bingeErr(w, err) {
		writeJSON(w, http.StatusOK, out)
	}
}

// bingeErr writes the answer for a service error and reports whether it
// did. An unknown plan is not a delivery failure: it answers state none.
func (s *Server) bingeErr(w http.ResponseWriter, err error) bool {
	switch {
	case err == nil:
		return false
	case errors.Is(err, binge.ErrNotFound):
		writeJSON(w, http.StatusOK, map[string]any{"matched": false, "state": "none"})
	case errors.Is(err, binge.ErrForbidden):
		writeError(w, http.StatusForbidden, err.Error())
	case errors.Is(err, binge.ErrInvalid):
		writeError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, binge.ErrConflict):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, binge.ErrUnavailable):
		writeError(w, http.StatusServiceUnavailable, err.Error())
	default:
		s.deps.Log.Warn("binge: request failed", "err", logging.SafeErr(err))
		writeError(w, http.StatusInternalServerError, "binge plans are unavailable")
	}
	return true
}

func eventTime(body apigen.PlurxWatchedEvent) time.Time {
	if body.At != nil {
		return time.Unix(*body.At, 0)
	}
	return time.Now()
}

func pairs(in *[][]int) [][2]int {
	if in == nil {
		return nil
	}
	out := make([][2]int, 0, len(*in))
	for _, p := range *in {
		if len(p) == 2 && p[0] > 0 {
			out = append(out, [2]int{p[0], p[1]})
		}
	}
	return out
}

func syncEntries(body apigen.PlurxWatchedEvent) []domain.BingeSyncEntry {
	if body.Members == nil {
		return nil
	}
	out := make([]domain.BingeSyncEntry, 0, len(*body.Members))
	for _, m := range *body.Members {
		e := domain.BingeSyncEntry{UserID: m.UserId, Seq: m.Seq, FromSeason: 1, FromEpisode: 1,
			Watched: pairs(m.Watched), Skipped: pairs(m.Skipped), InProgress: pairs(m.InProgress)}
		if m.From != nil {
			e.FromSeason, e.FromEpisode = m.From.Season, m.From.Episode
		}
		out = append(out, e)
	}
	return out
}
