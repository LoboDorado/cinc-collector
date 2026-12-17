package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cinc-project/cinc-collector/internal/metrics"
)

// statsGet requests GET /_stats from an API with the given stats settings,
// with Basic auth when user or pass is non-empty.
func statsGet(t *testing.T, cfgUser, cfgPass, user, pass string) *httptest.ResponseRecorder {
	t.Helper()
	h := New(Options{StatsUser: cfgUser, StatsPassword: cfgPass, Metrics: metrics.NewRegistry()}).Handler()
	req := httptest.NewRequest("GET", "/_stats", nil)
	if user != "" || pass != "" {
		req.SetBasicAuth(user, pass)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// With no stats password, /_stats is off: 403 for everyone, with or without
// credentials, and no metrics. (It used to be served to anyone.)
func TestStatsAreOffWithoutAPassword(t *testing.T) {
	for _, tc := range []struct{ name, cfgUser, user, pass string }{
		{"nothing configured, no credentials", "", "", ""},
		{"user configured, no password", "metrics", "metrics", ""},
		{"nothing configured, made-up credentials", "", "anyone", "anything"},
	} {
		rec := statsGet(t, tc.cfgUser, "", tc.user, tc.pass)
		if rec.Code != http.StatusForbidden || !strings.Contains(errorText(rec.Body.Bytes()), "stats are off") {
			t.Errorf("%s: /_stats = %d %s, want 403 saying stats are off", tc.name, rec.Code, rec.Body.String())
		}
		if rec.Header().Get("WWW-Authenticate") != "" {
			t.Errorf("%s: a 403 for stats that are off must not ask for credentials", tc.name)
		}
	}
}

func TestStatsNeedTheConfiguredCredentials(t *testing.T) {
	for _, tc := range []struct {
		name, user, pass string
		want             int
	}{
		{"no credentials", "", "", http.StatusUnauthorized},
		{"wrong password", "metrics", "nope", http.StatusUnauthorized},
		{"wrong user", "someone", "s3cret", http.StatusUnauthorized},
		{"right credentials", "metrics", "s3cret", http.StatusOK},
	} {
		rec := statsGet(t, "metrics", "s3cret", tc.user, tc.pass)
		if rec.Code != tc.want {
			t.Errorf("%s: /_stats = %d, want %d", tc.name, rec.Code, tc.want)
		}
		if tc.want == http.StatusUnauthorized && rec.Header().Get("WWW-Authenticate") == "" {
			t.Errorf("%s: a 401 must carry WWW-Authenticate", tc.name)
		}
	}
}
