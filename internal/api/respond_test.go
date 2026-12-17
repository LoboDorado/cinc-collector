package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// A list endpoint with nothing to return must still send a JSON array. The
// store returns a nil slice for no rows, which encoding/json writes as
// null, and clients that iterate the response (cinc-dashboard's Nodes and
// Compliance pages) fail on null.
func TestWriteListAlwaysWritesAnArray(t *testing.T) {
	for _, tc := range []struct {
		name  string
		items []string
		want  string
	}{
		{"nil", nil, "[]\n"},
		{"empty", []string{}, "[]\n"},
		{"items", []string{"a", "b"}, `["a","b"]` + "\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			writeList(rec, tc.items)

			if rec.Code != http.StatusOK {
				t.Errorf("status = %d, want %d", rec.Code, http.StatusOK)
			}
			if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
				t.Errorf("Content-Type = %q, want application/json", ct)
			}
			if got := rec.Body.String(); got != tc.want {
				t.Errorf("body = %q, want %q", got, tc.want)
			}
		})
	}
}
