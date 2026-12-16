package main

import (
	"io"
	"os"
	"strings"
	"testing"
	"time"
)

// The container passes the SereneDB connection string, password included, as
// CINC_COLLECTOR_DB_DSN. A flag default is printed in the usage text for -h
// and for every flag-parse error, which lands in the pod's logs, so the
// environment must be applied after parsing instead.
const envDSN = "postgres://svc:db-secret@db.example.com:7890/cinc_collector?sslmode=require"

// stderrOf runs fn and returns what it wrote to os.Stderr, where a FlagSet
// with no explicit output prints its usage.
func stderrOf(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	prev := os.Stderr
	os.Stderr = w
	defer func() { os.Stderr = prev }()
	fn()
	_ = w.Close()
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

func TestDBDSNFromEnvNotInUsage(t *testing.T) {
	t.Setenv("CINC_COLLECTOR_DB_DSN", envDSN)
	commands := map[string]func(args []string) error{
		"serve": func(args []string) error {
			_, err := parseServeFlags(args)
			return err
		},
		"migrate": runMigrate,
		"token": func(args []string) error {
			return runToken(append([]string{"list"}, args...))
		},
		"namespace": func(args []string) error {
			return runNamespace(append([]string{"list"}, args...))
		},
		"retention": func(args []string) error {
			return runRetention(append([]string{"show"}, args...), io.Discard)
		},
	}
	for name, cmd := range commands {
		for _, args := range [][]string{{"-h"}, {"--no-such-flag"}} {
			var err error
			out := stderrOf(t, func() { err = cmd(args) })
			if err == nil {
				t.Errorf("%s %v succeeded, want a flag error", name, args)
			}
			if strings.Contains(out, "db-secret") {
				t.Errorf("%s %v usage leaks the database password:\n%s", name, args, out)
			}
			if !strings.Contains(out, "-db-dsn") {
				t.Errorf("%s %v usage should document -db-dsn:\n%s", name, args, out)
			}
		}
	}
}

func TestServeDBDSNFromEnv(t *testing.T) {
	t.Setenv("CINC_COLLECTOR_DB_DSN", envDSN)
	opts, err := parseServeFlags(nil)
	if err != nil {
		t.Fatalf("parseServeFlags: %v", err)
	}
	if opts.DB.DSN != envDSN {
		t.Errorf("DSN = %q, want the CINC_COLLECTOR_DB_DSN value", opts.DB.DSN)
	}
}

func TestServeDBDSNFlagOverridesEnv(t *testing.T) {
	t.Setenv("CINC_COLLECTOR_DB_DSN", envDSN)
	const flagDSN = "postgres://other@db2.example.com:7890/cinc_collector"
	opts, err := parseServeFlags([]string{"-db-dsn", flagDSN})
	if err != nil {
		t.Fatalf("parseServeFlags: %v", err)
	}
	if opts.DB.DSN != flagDSN {
		t.Errorf("DSN = %q, want %q", opts.DB.DSN, flagDSN)
	}
}

func TestDBDSNRequired(t *testing.T) {
	t.Setenv("CINC_COLLECTOR_DB_DSN", "")
	if _, err := parseServeFlags(nil); err == nil || !strings.Contains(err.Error(), "CINC_COLLECTOR_DB_DSN") {
		t.Errorf("parseServeFlags with no DSN: err = %v, want the -db-dsn required error", err)
	}
}

func TestParseExpiry(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		in   string
		want string
	}{
		{"", ""},
		{"90d", "2027-03-11T12:00:00Z"},
		{"720h", "2027-01-10T12:00:00Z"},
		{"2027-06-30", "2027-06-30T00:00:00Z"},
		{"2027-06-30T08:00:00-05:00", "2027-06-30T13:00:00Z"},
	} {
		got, err := parseExpiry(tc.in, now)
		if err != nil {
			t.Errorf("parseExpiry(%q): %v", tc.in, err)
			continue
		}
		if s := ""; got != nil {
			s = got.Format(time.RFC3339)
			if s != tc.want {
				t.Errorf("parseExpiry(%q) = %s, want %s", tc.in, s, tc.want)
			}
		} else if tc.want != "" {
			t.Errorf("parseExpiry(%q) = never, want %s", tc.in, tc.want)
		}
	}
	for _, bad := range []string{"0d", "-5d", "soon", "2020-01-01", "-1h"} {
		if _, err := parseExpiry(bad, now); err == nil {
			t.Errorf("parseExpiry(%q) succeeded, want an error", bad)
		}
	}
}

func TestGrantsFromFlags(t *testing.T) {
	if g, err := grantsFromFlags("publisher", "security, app", ""); err != nil || g.String() != "profiles:read; profiles:write=app,security; profiles:delete=app,security" {
		t.Errorf("publisher preset = %q, %v", g, err)
	}
	if g, err := grantsFromFlags("", "", "reports:read; profiles:write=security"); err != nil || g.String() != "reports:read; profiles:write=security" {
		t.Errorf("explicit permissions = %q, %v", g, err)
	}
	for _, tc := range [][3]string{
		{"", "", ""},
		{"server", "", "reports:read"},
		{"", "security", "reports:read"},
		{"nope", "", ""},
	} {
		if _, err := grantsFromFlags(tc[0], tc[1], tc[2]); err == nil {
			t.Errorf("grantsFromFlags%q succeeded, want an error", tc)
		}
	}
}
