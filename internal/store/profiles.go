package store

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// ProfileMetadata describes one version of an InSpec profile,
// <Namespace>/<Name> at Version. The tarball bytes themselves live in blob
// storage (internal/storage), keyed by StorageKey; only metadata lives
// here. See docs/specs for why the tarball itself isn't stored in SereneDB.
type ProfileMetadata struct {
	ID             string
	Org            string
	Namespace      string
	Name           string
	Version        string
	Title          string
	Summary        string
	Maintainer     string
	SHA256         string
	StorageKey     string `json:"-"`
	SizeBytes      int64
	Metadata       json.RawMessage // the profile's inspec.yml, as JSON
	UploadedBy     string          // the uploading key's id
	UploadedByUser string          // the person the key uploaded for, if its caller said so
	UploadedAt     time.Time
}

// ProfileFilter narrows List. Empty fields match everything.
type ProfileFilter struct {
	Namespace string
	Name      string
}

// ProfileStore manages the profile_versions table.
type ProfileStore struct {
	db *DB
}

// NewProfileStore returns a ProfileStore backed by db.
func NewProfileStore(db *DB) *ProfileStore { return &ProfileStore{db: db} }

const profileColumns = `id, org, namespace, name, version, COALESCE(title, ''), COALESCE(summary, ''),
	COALESCE(maintainer, ''), sha256, storage_key, size_bytes, metadata,
	COALESCE(uploaded_by::text, ''), COALESCE(uploaded_by_user, ''), uploaded_at`

func scanProfile(row interface{ Scan(...any) error }) (ProfileMetadata, error) {
	var p ProfileMetadata
	err := row.Scan(&p.ID, &p.Org, &p.Namespace, &p.Name, &p.Version, &p.Title, &p.Summary,
		&p.Maintainer, &p.SHA256, &p.StorageKey, &p.SizeBytes, &p.Metadata,
		&p.UploadedBy, &p.UploadedByUser, &p.UploadedAt)
	return p, err
}

// Create inserts metadata for a newly uploaded version. It returns
// ErrConflict if that version of the profile already exists.
func (s *ProfileStore) Create(ctx context.Context, p ProfileMetadata) (ProfileMetadata, error) {
	if p.Metadata == nil {
		p.Metadata = json.RawMessage(`{}`)
	}
	out, err := scanProfile(s.db.Pool.QueryRow(ctx, `
		INSERT INTO profile_versions (
			org, namespace, name, version, title, summary, maintainer,
			sha256, storage_key, size_bytes, metadata, uploaded_by, uploaded_by_user
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
		RETURNING `+profileColumns,
		p.Org, p.Namespace, p.Name, p.Version, nullableString(p.Title), nullableString(p.Summary),
		nullableString(p.Maintainer), p.SHA256, p.StorageKey, p.SizeBytes, p.Metadata,
		nullableUUID(p.UploadedBy), nullableString(p.UploadedByUser),
	))
	if err != nil {
		if isUniqueViolation(err) {
			return ProfileMetadata{}, ErrConflict
		}
		return ProfileMetadata{}, fmt.Errorf("store: create profile: %w", err)
	}
	return out, nil
}

// Get returns one profile version, or ErrNotFound.
func (s *ProfileStore) Get(ctx context.Context, org, namespace, name, version string) (*ProfileMetadata, error) {
	p, err := scanProfile(s.db.Pool.QueryRow(ctx, `
		SELECT `+profileColumns+`
		  FROM profile_versions
		 WHERE org = $1 AND namespace = $2 AND name = $3 AND version = $4
	`, org, namespace, name, version))
	if err != nil {
		if isNoRows(err) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("store: get profile: %w", err)
	}
	return &p, nil
}

// List returns org's profile versions that match f, newest upload first.
func (s *ProfileStore) List(ctx context.Context, org string, f ProfileFilter) ([]ProfileMetadata, error) {
	q := `SELECT ` + profileColumns + ` FROM profile_versions WHERE org = $1`
	args := []any{org}
	if f.Namespace != "" {
		args = append(args, f.Namespace)
		q += fmt.Sprintf(" AND namespace = $%d", len(args))
	}
	if f.Name != "" {
		args = append(args, f.Name)
		q += fmt.Sprintf(" AND name = $%d", len(args))
	}
	rows, err := s.db.Pool.Query(ctx, q+` ORDER BY uploaded_at DESC`, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list profiles: %w", err)
	}
	defer rows.Close()

	var out []ProfileMetadata
	for rows.Next() {
		p, err := scanProfile(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan profile: %w", err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// Latest returns the highest version of one profile, by compareVersions, or
// ErrNotFound if it has none.
func (s *ProfileStore) Latest(ctx context.Context, org, namespace, name string) (*ProfileMetadata, error) {
	rows, err := s.db.Pool.Query(ctx,
		`SELECT version FROM profile_versions WHERE org = $1 AND namespace = $2 AND name = $3`,
		org, namespace, name)
	if err != nil {
		return nil, fmt.Errorf("store: list profile versions: %w", err)
	}
	defer rows.Close()
	latest, found := "", false
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return nil, fmt.Errorf("store: scan profile version: %w", err)
		}
		if !found || compareVersions(v, latest) > 0 {
			latest, found = v, true
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list profile versions: %w", err)
	}
	if !found {
		return nil, ErrNotFound
	}
	return s.Get(ctx, org, namespace, name, latest)
}

// compareVersions orders two profile versions, returning -1, 0, or 1. It
// compares dot-separated segments in turn: as numbers when both are, as
// text otherwise, with a numeric segment before a non-numeric one. A missing
// segment counts as 0, so "1.0" equals "1.0.0". InSpec profile versions are
// semantic versions, which this orders correctly apart from pre-release
// suffixes, which it orders as text.
func compareVersions(a, b string) int {
	as, bs := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < max(len(as), len(bs)); i++ {
		x, y := "0", "0"
		if i < len(as) {
			x = as[i]
		}
		if i < len(bs) {
			y = bs[i]
		}
		xn, xErr := strconv.ParseUint(x, 10, 64)
		yn, yErr := strconv.ParseUint(y, 10, 64)
		switch {
		case xErr == nil && yErr == nil:
			if xn != yn {
				return cmp.Compare(xn, yn)
			}
		case xErr == nil:
			return -1
		case yErr == nil:
			return 1
		default:
			if c := strings.Compare(x, y); c != 0 {
				return c
			}
		}
	}
	return 0
}

// Delete removes one profile version's metadata row. It does not delete the
// underlying blob; callers are expected to delete that separately via
// internal/storage once this succeeds.
func (s *ProfileStore) Delete(ctx context.Context, org, namespace, name, version string) error {
	_, err := s.db.Pool.Exec(ctx,
		`DELETE FROM profile_versions WHERE org = $1 AND namespace = $2 AND name = $3 AND version = $4`,
		org, namespace, name, version,
	)
	if err != nil {
		return fmt.Errorf("store: delete profile: %w", err)
	}
	return nil
}
