package api

import (
	"net/http"
	"strconv"

	"github.com/cinc-project/cinc-collector/internal/auth"
	"github.com/cinc-project/cinc-collector/internal/store"
)

// registerQueryRoutes wires the read API Cinc Console uses to display node
// converge history and compliance reports. Every route needs reports:read
// and is scoped to the authenticated key's org.
func (a *API) registerQueryRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v0/nodes", a.require(auth.ReportsRead, a.handleListNodes))
	mux.HandleFunc("GET /api/v0/nodes/{name}", a.require(auth.ReportsRead, a.handleGetNode))
	mux.HandleFunc("GET /api/v0/nodes/{name}/runs", a.require(auth.ReportsRead, a.handleListRuns))
	mux.HandleFunc("GET /api/v0/nodes/{name}/compliance", a.require(auth.ReportsRead, a.handleListReports))
	mux.HandleFunc("GET /api/v0/runs/{run_id}", a.require(auth.ReportsRead, a.handleGetRun))
	mux.HandleFunc("GET /api/v0/compliance/reports/{report_id}", a.require(auth.ReportsRead, a.handleGetReport))
	mux.HandleFunc("GET /api/v0/compliance/search", a.require(auth.ReportsRead, a.handleSearchReports))
}

func (a *API) handleListNodes(w http.ResponseWriter, r *http.Request) {
	org := auth.TokenOrg(r.Context())
	nodes, err := a.opts.Nodes.List(r.Context(), org, queryLimit(r))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list nodes")
		return
	}
	writeList(w, nodes)
}

func (a *API) handleGetNode(w http.ResponseWriter, r *http.Request) {
	org := auth.TokenOrg(r.Context())
	node, err := a.opts.Nodes.Get(r.Context(), org, r.PathValue("name"))
	if err == store.ErrNotFound {
		writeError(w, http.StatusNotFound, "node not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to get node")
		return
	}
	writeJSON(w, http.StatusOK, node)
}

// maxRunsListed caps GET /api/v0/nodes/{name}/runs's limit.
const maxRunsListed = 200

// handleListRuns lists a node's runs, newest first: 50 by default, at most
// maxRunsListed. Each run's Resources and RawMessage are null here, since
// they can be a megabyte a run; GET /api/v0/runs/{run_id} has them.
func (a *API) handleListRuns(w http.ResponseWriter, r *http.Request) {
	org := auth.TokenOrg(r.Context())
	limit := min(queryLimit(r), maxRunsListed)
	runs, err := a.opts.Runs.ListByNode(r.Context(), org, r.PathValue("name"), limit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list runs")
		return
	}
	writeList(w, runs)
}

func (a *API) handleGetRun(w http.ResponseWriter, r *http.Request) {
	run, err := a.opts.Runs.Get(r.Context(), r.PathValue("run_id"))
	if err == nil && !a.inKeyOrg(r, run.Org) {
		err = store.ErrNotFound
	}
	if err == store.ErrNotFound {
		writeError(w, http.StatusNotFound, "run not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to get run")
		return
	}
	writeJSON(w, http.StatusOK, run)
}

func (a *API) handleListReports(w http.ResponseWriter, r *http.Request) {
	org := auth.TokenOrg(r.Context())
	reports, err := a.opts.Reports.ListByNode(r.Context(), org, r.PathValue("name"), queryLimit(r))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list compliance reports")
		return
	}
	writeList(w, reports)
}

func (a *API) handleGetReport(w http.ResponseWriter, r *http.Request) {
	report, err := a.opts.Reports.Get(r.Context(), r.PathValue("report_id"))
	if err == nil && !a.inKeyOrg(r, report.Org) {
		err = store.ErrNotFound
	}
	if err == store.ErrNotFound {
		writeError(w, http.StatusNotFound, "report not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to get report")
		return
	}
	writeJSON(w, http.StatusOK, report)
}

// handleSearchReports performs full-text search over compliance reports
// using SereneDB's native inverted index (see docs/specs). Query params:
// q (required), status (optional exact filter), limit (optional).
func (a *API) handleSearchReports(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query().Get("q")
	if q == "" {
		writeError(w, http.StatusBadRequest, "missing required query parameter: q")
		return
	}
	org := auth.TokenOrg(r.Context())
	status := r.URL.Query().Get("status")
	results, err := a.opts.Reports.Search(r.Context(), org, q, status, queryLimit(r))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "search failed")
		return
	}
	writeList(w, results)
}

// inKeyOrg reports whether a record of org may be shown to the request's
// key: every key reads only its own org's data, so a run or report looked
// up by id in another org is answered as not found. With no key store
// configured, everything is visible.
func (a *API) inKeyOrg(r *http.Request, org string) bool {
	// Org names, not secrets: the key itself was already verified by
	// auth.Middleware.
	return a.auth == nil || auth.TokenOrg(r.Context()) == org // nosemgrep: go-timing-attack-string-comparison
}

func queryLimit(r *http.Request) int {
	s := r.URL.Query().Get("limit")
	if s == "" {
		return 0
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 {
		return 0
	}
	return n
}
