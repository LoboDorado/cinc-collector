package api

import (
	"encoding/json"
	"net/http"
)

// errorBody is the single error response shape used across every API
// surface: {"error": ["message", ...]}. Unrouted 404/405s are converted to
// this shape too, by withJSONErrors.
type errorBody struct {
	Error []string `json:"error"`
}

func writeError(w http.ResponseWriter, status int, messages ...string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(errorBody{Error: messages})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// writeList writes a list endpoint's 200 response. It always writes a JSON
// array: the store returns a nil slice when nothing matches, which
// encoding/json writes as null, and clients iterating the response
// (cinc-dashboard among them) fail on null. Every list endpoint goes
// through here, not writeJSON.
func writeList[T any](w http.ResponseWriter, items []T) {
	if items == nil {
		items = []T{}
	}
	writeJSON(w, http.StatusOK, items)
}
