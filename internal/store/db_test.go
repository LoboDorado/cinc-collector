package store

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"
)

// Open retries until its context ends. Each failed attempt must say why, and so
// must the error it finally returns: otherwise a wrong password or a firewalled
// host looks exactly like a slow start, until a liveness probe kills the pod
// with nothing but "context canceled" to show for it. Needs no database: it
// connects to a port nothing listens on.
func TestOpenReportsWhyItCannotConnect(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	_, err := Open(ctx, "postgres://svc:db-secret@127.0.0.1:1/cinc_collector?sslmode=disable&connect_timeout=1", 1)
	if err == nil {
		t.Fatal("Open against a closed port succeeded")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want it to wrap context.DeadlineExceeded", err)
	}
	if !strings.Contains(err.Error(), "refused") {
		t.Errorf("err = %v, want the last connection failure in it", err)
	}
	if !strings.Contains(logs.String(), "refused") {
		t.Errorf("no failed attempt was logged; logs:\n%s", logs.String())
	}
	for what, s := range map[string]string{"error": err.Error(), "logs": logs.String()} {
		if strings.Contains(s, "db-secret") {
			t.Errorf("%s leak the database password:\n%s", what, s)
		}
	}
}
