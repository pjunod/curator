package api

import (
	"errors"
	"net/http"

	apigen "github.com/pjunod/monarr/internal/api/gen"
	"github.com/pjunod/monarr/internal/app/binge"
)

// Owner API for binge plans (ADR 0033 §11). These routes are not member
// routes, so authGuard admits only owner sessions, the API key and the open
// default: a plan is the owner's standing approval.

func (s *Server) ListBingePlans(w http.ResponseWriter, r *http.Request) {
	plans, err := s.bingeService().List(r.Context())
	if !s.bingeOwnerErr(w, err) {
		writeJSON(w, http.StatusOK, plans)
	}
}

func (s *Server) GetBingePlan(w http.ResponseWriter, r *http.Request, id int64) {
	plan, err := s.bingeService().Get(r.Context(), id)
	s.writeBingePlan(w, plan, err)
}

func (s *Server) UpdateBingePlan(w http.ResponseWriter, r *http.Request, id int64) {
	var body apigen.UpdateBingePlanJSONRequestBody
	if !decodeHouseholdBody(w, r, &body) {
		return
	}
	plan, err := s.bingeService().Update(r.Context(), id, binge.UpdateInput{PauseDays: body.PauseDays, BudgetBytes: body.BudgetBytes})
	s.writeBingePlan(w, plan, err)
}

func (s *Server) ApproveBingePlan(w http.ResponseWriter, r *http.Request, id int64) {
	var body apigen.ApproveBingePlanJSONRequestBody
	if r.ContentLength != 0 && !decodeHouseholdBody(w, r, &body) {
		return
	}
	in := binge.ApproveInput{}
	if body.RootFolderId != nil {
		in.RootFolderID = *body.RootFolderId
	}
	if body.ProfileId != nil {
		in.ProfileID = *body.ProfileId
	}
	if body.BudgetBytes != nil {
		in.BudgetBytes = *body.BudgetBytes
	}
	if body.PauseDays != nil {
		in.PauseDays = *body.PauseDays
	}
	plan, err := s.bingeService().Approve(r.Context(), id, in, approverName(currentPrincipal(r)))
	s.writeBingePlan(w, plan, err)
}

// approverName is what Cinema shows as the approver: the owner's display
// name, or "Owner" for the API key and the open default.
func approverName(p principal) string {
	switch {
	case p.Account.DisplayName != "":
		return p.Account.DisplayName
	case p.Account.Username != "":
		return p.Account.Username
	default:
		return "Owner"
	}
}

func (s *Server) DeclineBingePlan(w http.ResponseWriter, r *http.Request, id int64) {
	var body apigen.DeclineBingePlanJSONRequestBody
	if !decodeHouseholdBody(w, r, &body) {
		return
	}
	plan, err := s.bingeService().Decline(r.Context(), id, body.Reason)
	s.writeBingePlan(w, plan, err)
}

func (s *Server) EndBingePlan(w http.ResponseWriter, r *http.Request, id int64) {
	plan, err := s.bingeService().End(r.Context(), id)
	s.writeBingePlan(w, plan, err)
}

func (s *Server) ApproveBingeMember(w http.ResponseWriter, r *http.Request, id, memberID int64) {
	plan, err := s.bingeService().DecideMember(r.Context(), id, memberID, true)
	s.writeBingePlan(w, plan, err)
}

func (s *Server) DeclineBingeMember(w http.ResponseWriter, r *http.Request, id, memberID int64) {
	plan, err := s.bingeService().DecideMember(r.Context(), id, memberID, false)
	s.writeBingePlan(w, plan, err)
}

func (s *Server) writeBingePlan(w http.ResponseWriter, plan binge.PlanView, err error) {
	if !s.bingeOwnerErr(w, err) {
		writeJSON(w, http.StatusOK, plan)
	}
}

// bingeOwnerErr is bingeErr for the owner API, where an unknown plan is a
// plain 404.
func (s *Server) bingeOwnerErr(w http.ResponseWriter, err error) bool {
	if err != nil && errors.Is(err, binge.ErrNotFound) {
		writeError(w, http.StatusNotFound, "no such binge plan")
		return true
	}
	return s.bingeErr(w, err)
}
