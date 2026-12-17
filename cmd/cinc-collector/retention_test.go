package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cinc-project/cinc-collector/internal/store"
)

// These fail before connecting, so the DSN needn't reach a database.
func TestRetentionArgumentErrors(t *testing.T) {
	t.Setenv("CINC_COLLECTOR_DB_DSN", envDSN)
	for _, tc := range []struct {
		args []string
		want string
	}{
		{nil, "usage: cinc-collector retention <show|set|prune>"},
		{[]string{"-org", "acme"}, "usage: cinc-collector retention <show|set|prune>"},
		{[]string{"show"}, "-org is required"},
		{[]string{"purge", "-org", "acme"}, `unknown retention subcommand "purge"`},
		{[]string{"set", "-org", "acme"}, "nothing to set"},
		{[]string{"show", "-org", "acme", "-converge-keep", "5"}, "go with `retention set`"},
		{[]string{"prune", "-org", "acme", "-raw-messages", "none"}, "go with `retention set`"},
		{[]string{"set", "-org", "acme", "-raw-messages", "some"}, `converge_runs.raw_messages must be "all", "latest" or "none"`},
		{[]string{"set", "-org", "acme", "-converge-resources", "updated"}, `converge_runs.resources must be "all" or "changed", not "updated"`},
		{[]string{"prune", "-org", "acme", "-converge-resources", "changed"}, "go with `retention set`"},
		{[]string{"set", "-org", "acme", "-converge-keep", "10001"}, "converge_runs.keep_per_node must be between 0 and 10000"},
		{[]string{"set", "-org", "acme", "-compliance-max-age-days", "-1"}, "compliance_reports.max_age_days must be between 0 and 3650"},
	} {
		err := runRetention(tc.args, io.Discard)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("retention %q = %v, want an error containing %q", tc.args, err, tc.want)
		}
	}
	t.Setenv("CINC_COLLECTOR_DB_DSN", "")
	if err := runRetention([]string{"show", "-org", "acme"}, io.Discard); err == nil || !strings.Contains(err.Error(), "CINC_COLLECTOR_DB_DSN") {
		t.Errorf("retention show with no DSN = %v, want the -db-dsn required error", err)
	}
	var err error
	out := stderrOf(t, func() { err = runRetention([]string{"-h"}, io.Discard) })
	if err != flag.ErrHelp || !strings.Contains(out, "-raw-messages") || !strings.Contains(out, "prune  apply") ||
		!strings.Contains(out, "-converge-resources") || !strings.Contains(out, "-raw-messages latest or none") {
		t.Errorf("retention -h = %v, usage:\n%s", err, out)
	}
}

func TestServeRetentionInterval(t *testing.T) {
	t.Setenv("CINC_COLLECTOR_DB_DSN", envDSN)
	opts, err := parseServeFlags(nil)
	if err != nil || opts.RetentionInterval != time.Hour {
		t.Errorf("default RetentionInterval = %v, %v; want 1h", opts.RetentionInterval, err)
	}
	t.Setenv("CINC_COLLECTOR_RETENTION_INTERVAL", "0")
	if opts, err := parseServeFlags(nil); err != nil || opts.RetentionInterval != 0 {
		t.Errorf("CINC_COLLECTOR_RETENTION_INTERVAL=0 gives %v, %v; want 0 (off)", opts.RetentionInterval, err)
	}
	if opts, err := parseServeFlags([]string{"-retention-interval", "15m"}); err != nil || opts.RetentionInterval != 15*time.Minute {
		t.Errorf("-retention-interval 15m gives %v, %v", opts.RetentionInterval, err)
	}
	for _, bad := range []string{"hourly", "-1h", "10"} {
		if _, err := parseServeFlags([]string{"-retention-interval", bad}); err == nil || !strings.Contains(err.Error(), "-retention-interval") {
			t.Errorf("-retention-interval %q = %v, want an error", bad, err)
		}
	}
}

func TestRetentionCommands(t *testing.T) {
	dsn := os.Getenv("CINC_COLLECTOR_TEST_DB_DSN")
	if dsn == "" {
		t.Skip("CINC_COLLECTOR_TEST_DB_DSN not set; skipping integration test")
	}
	if err := store.Migrate(dsn); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CINC_COLLECTOR_DB_DSN", dsn)
	org := "org-" + t.Name() + "-" + time.Now().Format("150405.000000000")
	cli := func(args ...string) string {
		t.Helper()
		var out bytes.Buffer
		if err := runRetention(append(args[:1:1], append([]string{"-org", org}, args[1:]...)...), &out); err != nil {
			t.Fatalf("retention %q: %v", args, err)
		}
		return out.String()
	}

	out := cli("show")
	for _, want := range []string{"org: " + org, "converge_runs: keep_per_node=0 max_age_days=0 raw_messages=all resources=all", "compliance_reports: keep_per_node=0 max_age_days=0", "updated: never", "last_prune: never"} {
		if !strings.Contains(out, want) {
			t.Errorf("show with nothing saved lacks %q:\n%s", want, out)
		}
	}
	if out := cli("prune"); !strings.Contains(out, "no retention settings") {
		t.Errorf("prune with nothing saved = %q", out)
	}

	out = cli("set", "-converge-keep", "2", "-raw-messages", "latest")
	if !strings.Contains(out, "converge_runs: keep_per_node=2 max_age_days=0 raw_messages=latest") || !strings.Contains(out, "by cli") {
		t.Errorf("set printed:\n%s", out)
	}
	// Flags left out keep their values.
	out = cli("set", "-compliance-max-age-days", "1")
	if !strings.Contains(out, "converge_runs: keep_per_node=2 max_age_days=0 raw_messages=latest") || !strings.Contains(out, "compliance_reports: keep_per_node=0 max_age_days=1") {
		t.Errorf("second set printed:\n%s", out)
	}

	// Seed a node with 4 runs and 2 reports, then prune.
	ctx := context.Background()
	db, err := store.Open(ctx, dsn, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	runs, reports := store.NewRunStore(db), store.NewReportStore(db)
	now := time.Now()
	for i := range 4 {
		if err := runs.Upsert(ctx, store.ConvergeRun{RunID: uuid.NewString(), Org: org, NodeName: "n", Status: "success",
			StartTime: now.Add(-time.Duration(i) * time.Hour), RawMessage: json.RawMessage(`{}`),
			Resources: json.RawMessage(`[{"status":"updated"},{"status":"up-to-date"}]`)}); err != nil {
			t.Fatal(err)
		}
	}
	for _, age := range []time.Duration{time.Hour, 48 * time.Hour} {
		start := now.Add(-age)
		if err := reports.Create(ctx, store.ComplianceReport{ReportID: uuid.NewString(), Org: org, NodeName: "n", Status: "passed",
			Profiles: json.RawMessage(`[]`), RawReport: json.RawMessage(`{}`), StartTime: start}, ""); err != nil {
			t.Fatal(err)
		}
	}
	out = cli("prune")
	if want := "pruned org " + org + ": deleted 2 converge runs and 1 compliance reports, cleared 1 raw messages, trimmed the resources of 0 runs"; !strings.Contains(out, want) {
		t.Errorf("prune printed %q, want %q", out, want)
	}
	out = cli("show")
	if !strings.Contains(out, "last_prune: ") || !strings.Contains(out, "converge_runs_deleted=2 compliance_reports_deleted=1 raw_messages_cleared=1 resources_trimmed=0") {
		t.Errorf("show after prune:\n%s", out)
	}

	// -converge-resources changed: the next pass trims the two runs left.
	out = cli("set", "-converge-resources", "changed")
	if !strings.Contains(out, "converge_runs: keep_per_node=2 max_age_days=0 raw_messages=latest resources=changed") {
		t.Errorf("set -converge-resources printed:\n%s", out)
	}
	if want := "cleared 0 raw messages, trimmed the resources of 2 runs"; !strings.Contains(cli("prune"), want) {
		t.Errorf("prune under changed lacks %q", want)
	}
	if out := cli("show"); !strings.Contains(out, "resources=changed") || !strings.Contains(out, "resources_trimmed=2") {
		t.Errorf("show after trimming:\n%s", out)
	}
	if want := "trimmed the resources of 0 runs"; !strings.Contains(cli("prune"), want) {
		t.Errorf("a second prune under changed lacks %q", want)
	}
}
