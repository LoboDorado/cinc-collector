package api

import (
	"errors"
	"net/http"

	"github.com/cinc-project/cinc-collector/internal/auth"
	"github.com/cinc-project/cinc-collector/internal/retention"
	"github.com/cinc-project/cinc-collector/internal/store"
)

// registerRetentionRoutes wires the caller's org's report retention
// settings (retention:admin). internal/retention applies them.
func (a *API) registerRetentionRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v0/retention", a.require(auth.RetentionAdmin, a.handleGetRetention))
	mux.HandleFunc("PUT /api/v0/retention", a.require(auth.RetentionAdmin, a.handlePutRetention))
}

func (a *API) handleGetRetention(w http.ResponseWriter, r *http.Request) {
	org, ok := a.keyOrg(w, r)
	if !ok {
		return
	}
	s, err := a.opts.Retention.Get(r.Context(), org)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to read retention settings")
		return
	}
	writeJSON(w, http.StatusOK, s)
}

// putRetentionRequest is PUT /api/v0/retention's body. Every field is
// required, so each is a pointer: nil means it was left out (or null).
type putRetentionRequest struct {
	ConvergeRuns *struct {
		KeepPerNode *int    `json:"keep_per_node"`
		MaxAgeDays  *int    `json:"max_age_days"`
		RawMessages *string `json:"raw_messages"`
	} `json:"converge_runs"`
	ComplianceReports *struct {
		KeepPerNode *int `json:"keep_per_node"`
		MaxAgeDays  *int `json:"max_age_days"`
	} `json:"compliance_reports"`
}

// settings returns the request's settings, or the first field missing.
func (req putRetentionRequest) settings() (store.ConvergeRetention, store.ComplianceRetention, error) {
	var conv store.ConvergeRetention
	var comp store.ComplianceRetention
	missing := func(name string) error { return errors.New(name + " is required") }
	cr, rep := req.ConvergeRuns, req.ComplianceReports
	switch {
	case cr == nil:
		return conv, comp, missing("converge_runs")
	case cr.KeepPerNode == nil:
		return conv, comp, missing("converge_runs.keep_per_node")
	case cr.MaxAgeDays == nil:
		return conv, comp, missing("converge_runs.max_age_days")
	case cr.RawMessages == nil:
		return conv, comp, missing("converge_runs.raw_messages")
	case rep == nil:
		return conv, comp, missing("compliance_reports")
	case rep.KeepPerNode == nil:
		return conv, comp, missing("compliance_reports.keep_per_node")
	case rep.MaxAgeDays == nil:
		return conv, comp, missing("compliance_reports.max_age_days")
	}
	conv = store.ConvergeRetention{KeepPerNode: *cr.KeepPerNode, MaxAgeDays: *cr.MaxAgeDays, RawMessages: *cr.RawMessages}
	comp = store.ComplianceRetention{KeepPerNode: *rep.KeepPerNode, MaxAgeDays: *rep.MaxAgeDays}
	return conv, comp, retention.Validate(conv, comp)
}

func (a *API) handlePutRetention(w http.ResponseWriter, r *http.Request) {
	org, ok := a.keyOrg(w, r)
	if !ok {
		return
	}
	var req putRetentionRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	conv, comp, err := req.settings()
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	updatedBy := ""
	if p := auth.PrincipalFrom(r.Context()); p != nil {
		updatedBy = p.Name
	}
	saved, err := a.opts.Retention.Put(r.Context(), org, conv, comp, updatedBy)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to save retention settings")
		return
	}
	a.opts.RetentionCache.Put(saved)
	writeJSON(w, http.StatusOK, saved)
}
