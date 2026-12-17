// Package retention applies each org's report retention settings: it
// validates them, caches them for ingest, and prunes converge runs and
// compliance reports in the background. The settings and the SQL live in
// internal/store (RetentionStore).
package retention

import (
	"fmt"

	"github.com/cinc-project/cinc-collector/internal/store"
)

// The highest values the settings take. 0 means no limit.
const (
	MaxKeepPerNode = 10000
	MaxAgeDays     = 3650
)

// Validate reports the first setting out of range, naming it as the API's
// JSON does ("converge_runs.keep_per_node").
func Validate(conv store.ConvergeRetention, comp store.ComplianceRetention) error {
	for _, c := range []struct {
		name     string
		value, n int
	}{
		{"converge_runs.keep_per_node", conv.KeepPerNode, MaxKeepPerNode},
		{"converge_runs.max_age_days", conv.MaxAgeDays, MaxAgeDays},
		{"compliance_reports.keep_per_node", comp.KeepPerNode, MaxKeepPerNode},
		{"compliance_reports.max_age_days", comp.MaxAgeDays, MaxAgeDays},
	} {
		if c.value < 0 || c.value > c.n {
			return fmt.Errorf("%s must be between 0 and %d (0 is no limit), not %d", c.name, c.n, c.value)
		}
	}
	if !ValidRawMessages(conv.RawMessages) {
		return fmt.Errorf("converge_runs.raw_messages must be %q, %q or %q, not %q",
			store.RawMessagesAll, store.RawMessagesLatest, store.RawMessagesNone, conv.RawMessages)
	}
	if !ValidResources(conv.Resources) {
		return fmt.Errorf("converge_runs.resources must be %q or %q, not %q",
			store.ResourcesAll, store.ResourcesChanged, conv.Resources)
	}
	return nil
}

// ValidRawMessages reports whether s is a raw_messages value.
func ValidRawMessages(s string) bool {
	return s == store.RawMessagesAll || s == store.RawMessagesLatest || s == store.RawMessagesNone
}

// ValidResources reports whether s is a converge_runs.resources value.
func ValidResources(s string) bool {
	return s == store.ResourcesAll || s == store.ResourcesChanged
}
