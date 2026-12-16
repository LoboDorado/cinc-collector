package store

import (
	"context"
	"errors"
	"testing"
)

// A second Create for the same org, name and version must report
// ErrConflict, not a generic error: the upload handler relies on telling
// "that version is taken" apart from a database failure.
func TestProfileStoreCreateReportsConflict(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	profiles := NewProfileStore(db)
	org := uniqueName(t, "org")

	p := ProfileMetadata{Org: org, Namespace: "security", Name: "baseline", Version: "1.0.0", SHA256: "aa", StorageKey: org + "/security/baseline/1.0.0.tar.gz", SizeBytes: 1}
	created, err := profiles.Create(ctx, p)
	if err != nil {
		t.Fatalf("first Create: %v", err)
	}
	if created.ID == "" || created.Namespace != "security" || created.StorageKey != p.StorageKey {
		t.Errorf("Create returned %+v", created)
	}
	p.SHA256 = "bb"
	if _, err := profiles.Create(ctx, p); !errors.Is(err, ErrConflict) {
		t.Fatalf("second Create = %v, want ErrConflict", err)
	}
	// The same name and version in another namespace is another profile.
	p.Namespace = "app"
	if _, err := profiles.Create(ctx, p); err != nil {
		t.Fatalf("Create in another namespace: %v", err)
	}
	got, err := profiles.Get(ctx, org, "security", "baseline", "1.0.0")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.SHA256 != "aa" {
		t.Errorf("SHA256 = %q after a refused second Create, want the first upload's %q", got.SHA256, "aa")
	}
}

// Latest picks the highest version by version order, not upload order or
// string order: 1.10.0 is newer than 1.9.0.
func TestProfileStoreLatest(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	profiles := NewProfileStore(db)
	org := uniqueName(t, "org")

	if _, err := profiles.Latest(ctx, org, "security", "baseline"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Latest with no versions = %v, want ErrNotFound", err)
	}
	for _, v := range []string{"1.10.0", "1.9.0", "1.2.3"} {
		_, err := profiles.Create(ctx, ProfileMetadata{Org: org, Namespace: "security", Name: "baseline", Version: v, SHA256: v, StorageKey: org + "/baseline/" + v + ".tar.gz", SizeBytes: 1})
		if err != nil {
			t.Fatalf("Create %s: %v", v, err)
		}
	}
	// Another profile's, another namespace's, and another org's versions
	// must not count.
	for _, other := range []ProfileMetadata{
		{Org: org, Namespace: "security", Name: "other", Version: "9.0.0"},
		{Org: org, Namespace: "app", Name: "baseline", Version: "9.0.0"},
		{Org: org + "-b", Namespace: "security", Name: "baseline", Version: "9.0.0"},
	} {
		other.SHA256, other.StorageKey, other.SizeBytes = "x", "k", 1
		if _, err := profiles.Create(ctx, other); err != nil {
			t.Fatal(err)
		}
	}

	got, err := profiles.Latest(ctx, org, "security", "baseline")
	if err != nil {
		t.Fatalf("Latest: %v", err)
	}
	if got.Version != "1.10.0" {
		t.Errorf("Latest version = %q, want 1.10.0", got.Version)
	}
}

func TestCompareVersions(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want int
	}{
		{"1.0.0", "1.0.0", 0},
		{"1.10.0", "1.9.0", 1},
		{"1.9.0", "1.10.0", -1},
		{"2.0", "1.99.99", 1},
		{"1.0", "1.0.0", 0},
		{"1.0.1", "1.0", 1},
		{"0.1.0", "0.0.9", 1},
		// A segment that isn't a number compares as text, after any numeric
		// segment in the same position.
		{"1.0.0-rc1", "1.0.0-rc2", -1},
		{"1.0.x", "1.0.9", 1},
	} {
		if got := compareVersions(tc.a, tc.b); got != tc.want {
			t.Errorf("compareVersions(%q, %q) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
		if got := compareVersions(tc.b, tc.a); got != -tc.want {
			t.Errorf("compareVersions(%q, %q) = %d, want %d", tc.b, tc.a, got, -tc.want)
		}
	}
}
