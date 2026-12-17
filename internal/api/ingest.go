package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/cinc-project/cinc-collector/internal/auth"
	"github.com/cinc-project/cinc-collector/internal/automate"
	"github.com/cinc-project/cinc-collector/internal/store"
)

func (a *API) registerIngestRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /data-collector/v0", a.require(auth.ReportsWrite, a.handleIngest))
}

// handleIngest accepts a Chef Automate data-collector message: a
// chef-client run_start or run_converge message, or an InSpec compliance
// report. This is the one endpoint cinc-server-ng's data-collector reverse
// proxy and InSpec's "automate" reporter plugin both POST to.
func (a *API) handleIngest(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "failed to read request body")
		return
	}

	kind, err := automate.Detect(raw)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	var kindName string
	switch kind {
	case automate.KindRunStart:
		kindName, err = "run_start", a.ingestRunStart(r, raw)
	case automate.KindRunConverge:
		kindName, err = "run_converge", a.ingestRunConverge(r, raw)
	case automate.KindComplianceReport:
		kindName, err = "inspec_report", a.ingestComplianceReport(r, raw)
	}
	var wrongOrg *wrongOrgError
	switch {
	case errors.As(err, &wrongOrg):
		// A misconfigured client, or a key used where it shouldn't be: worth
		// a line either way. It names the key, never its value.
		slog.Warn("ingest: refused a run for another org", "kind", kindName, "key", requestKeyName(r), "key_org", wrongOrg.keyOrg, "named_org", wrongOrg.named)
		writeError(w, http.StatusForbidden, wrongOrg.Error())
		return
	case errors.Is(err, store.ErrOtherOrg):
		slog.Warn("ingest: refused a run whose id another org holds", "kind", kindName, "key", requestKeyName(r))
		writeError(w, http.StatusConflict, "this run id belongs to another org")
		return
	}
	if err != nil {
		// The client only ever sees "failed to store message", so this log
		// line is the one place the real cause (a payload this collector
		// can't decode, a database error) shows up. Neither carries the
		// token or the DSN.
		slog.Error("ingest: failed to store message", "kind", kindName, "error", err)
		writeError(w, http.StatusInternalServerError, "failed to store message")
		return
	}

	writeJSON(w, http.StatusOK, struct{}{})
}

// wrongOrgError is a run naming an org its key may not file under.
type wrongOrgError struct{ named, keyOrg string }

func (e *wrongOrgError) Error() string {
	return fmt.Sprintf("this key files runs only under org %q, not %q", e.keyOrg, e.named)
}

// runOrg returns the org a run_start or run_converge is filed under: the
// org it names, or the key's own when it names none. A key may name only
// its own org, unless it also holds reports:write-any-org, as the one key
// cinc-server-ng forwards every org's reports with does; anything else is
// a *wrongOrgError. (Compliance reports name no org, so they always go to
// the key's.) With no key store configured, the named org is taken as is.
func (a *API) runOrg(r *http.Request, named string) (string, error) {
	if a.auth == nil {
		return named, nil
	}
	keyOrg := auth.TokenOrg(r.Context())
	if named == "" || named == keyOrg || a.allows(r, auth.ReportsAnyOrg, "") {
		if named == "" {
			return keyOrg, nil
		}
		return named, nil
	}
	return "", &wrongOrgError{named: named, keyOrg: keyOrg}
}

// requestKeyName returns the request's key's name, for a log line, or "".
func requestKeyName(r *http.Request) string {
	if p := auth.PrincipalFrom(r.Context()); p != nil {
		return p.Name
	}
	return ""
}

func (a *API) ingestRunStart(r *http.Request, raw []byte) error {
	var msg automate.RunStartMessage
	if err := json.Unmarshal(raw, &msg); err != nil {
		return err
	}

	org, err := a.runOrg(r, msg.OrganizationName)
	if err != nil {
		return err
	}
	runID := strOrEmpty(msg.RunID)
	if runID == "" {
		runID = strOrEmpty(msg.ID)
	}
	if runID == "" {
		return nil // nothing to key a row by; silently accept, matching a dumb-pipe ingest's tolerance
	}

	// A started run has no resources yet, so it holds "all" of them: the
	// pruner trims it, if the org keeps only changed ones, once its
	// run_converge has stored them, whichever replica or version took that.
	conv := a.opts.RetentionCache.Converge(r.Context(), org)
	return a.opts.Runs.Upsert(r.Context(), store.ConvergeRun{
		RunID:         runID,
		Org:           org,
		NodeName:      msg.NodeName,
		Status:        "started",
		StartTime:     parseTimeOr(msg.StartTime, time.Now()),
		ResourcesKept: store.ResourcesAll,
		RawMessage:    rawToStore(conv, raw),
	})
}

// rawToStore returns the raw message to store with a run under conv, an
// org's settings: raw, or nil when they keep none (raw_messages "none").
// Ingest reads the settings from an in-memory cache, not the database.
func rawToStore(conv store.ConvergeRetention, raw []byte) []byte {
	if conv.RawMessages == store.RawMessagesNone {
		return nil
	}
	return raw
}

// resourcesToStore returns the resources to store with a run under conv,
// and what they hold (ConvergeRun.ResourcesKept): all of them, or under
// converge_runs.resources "changed", only the updated and failed ones. The
// raw message keeps them all either way.
func resourcesToStore(conv store.ConvergeRetention, all []automate.Resource) ([]automate.Resource, string) {
	if conv.Resources != store.ResourcesChanged {
		return all, store.ResourcesAll
	}
	if all == nil {
		return nil, store.ResourcesChanged
	}
	changed := []automate.Resource{}
	for _, res := range all {
		if store.ResourceChanged(res.Status) {
			changed = append(changed, res)
		}
	}
	return changed, store.ResourcesChanged
}

func (a *API) ingestRunConverge(r *http.Request, raw []byte) error {
	var msg automate.RunConvergeMessage
	if err := json.Unmarshal(raw, &msg); err != nil {
		return err
	}

	org, err := a.runOrg(r, msg.OrganizationName)
	if err != nil {
		return err
	}
	runID := strOrEmpty(msg.RunID)
	if runID == "" {
		runID = strOrEmpty(msg.ID)
	}
	if runID == "" {
		return nil
	}

	ctx := r.Context()
	conv := a.opts.RetentionCache.Converge(ctx, org)
	keep, kept := resourcesToStore(conv, msg.Resources)
	resources, err := json.Marshal(keep)
	if err != nil {
		return err
	}
	var errJSON json.RawMessage
	if msg.Error != nil {
		if errJSON, err = json.Marshal(msg.Error); err != nil {
			return err
		}
	}

	endTime := parseTimePtr(msg.EndTime)
	if err := a.opts.Runs.Upsert(ctx, store.ConvergeRun{
		RunID:                runID,
		Org:                  org,
		NodeName:             msg.NodeName,
		Status:               msg.Status,
		StartTime:            parseTimeOr(msg.StartTime, time.Now()),
		EndTime:              endTime,
		TotalResourceCount:   &msg.TotalResourceCount,
		UpdatedResourceCount: &msg.UpdatedResourceCount,
		RunList:              msg.RunList,
		Resources:            resources,
		ResourcesKept:        kept,
		Error:                errJSON,
		RawMessage:           rawToStore(conv, raw),
	}); err != nil {
		return err
	}

	fields := automate.ExtractNodeFields(msg.Node)
	seenAt := time.Now()
	if endTime != nil {
		seenAt = *endTime
	}
	return a.opts.Nodes.Upsert(ctx, store.NodeUpsert{
		Org:             org,
		Name:            msg.NodeName,
		FQDN:            fields.FQDN,
		Platform:        fields.Platform,
		PlatformFamily:  fields.PlatformFamily,
		PlatformVersion: fields.PlatformVersion,
		Environment:     fields.Environment,
		ChefVersion:     fields.ChefVersion,
		PolicyName:      strOrEmpty(msg.PolicyName),
		PolicyGroup:     strOrEmpty(msg.PolicyGroup),
		Attributes:      msg.Node,
		LastCCRStatus:   msg.Status,
		LatestRunID:     runID,
		SeenAt:          seenAt,
	})
}

func (a *API) ingestComplianceReport(r *http.Request, raw []byte) error {
	var rep automate.ComplianceReport
	if err := json.Unmarshal(raw, &rep); err != nil {
		return err
	}

	// Compliance reports carry no org field at all (Chef Automate's own
	// data model isn't org-scoped) -- the authenticated token's home org is
	// the only source of org scoping here. See docs/specs.
	org := auth.TokenOrg(r.Context())

	profiles, err := json.Marshal(rep.Profiles)
	if err != nil {
		return err
	}
	counts := rep.Counts()
	status := rep.OverallStatus()

	reportID := rep.ReportUUID
	endTime := parseTimePtr(&rep.EndTime)
	startTime := time.Now()
	if endTime != nil {
		startTime = endTime.Add(-time.Duration(rep.Statistics.Duration * float64(time.Second)))
	}

	return a.opts.Reports.Create(r.Context(), store.ComplianceReport{
		ReportID:        reportID,
		Org:             org,
		NodeName:        rep.NodeName,
		Environment:     rep.Environment,
		Status:          status,
		ControlsPassed:  &counts.Passed,
		ControlsFailed:  &counts.Failed,
		ControlsSkipped: &counts.Skipped,
		Profiles:        profiles,
		RawReport:       raw,
		StartTime:       startTime,
		EndTime:         endTime,
	}, rep.SearchText())
}

func strOrEmpty(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func parseTimeOr(s *string, fallback time.Time) time.Time {
	if t := parseTimePtr(s); t != nil {
		return *t
	}
	return fallback
}

func parseTimePtr(s *string) *time.Time {
	if s == nil || *s == "" {
		return nil
	}
	t, err := time.Parse(time.RFC3339, *s)
	if err != nil {
		return nil
	}
	return &t
}
