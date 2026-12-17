package store

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/cinc-project/cinc-collector/internal/auth"
)

// TokenStore manages API keys ("tokens"). It implements auth.Store.
type TokenStore struct {
	db *DB
}

// NewTokenStore returns a TokenStore backed by db.
func NewTokenStore(db *DB) *TokenStore { return &TokenStore{db: db} }

// TokenSpec describes a key to create.
type TokenSpec struct {
	Name        string
	Org         string // the key's home org; required for new keys
	Grants      auth.Grants
	ExpiresAt   *time.Time // nil: never expires
	Description string
	CreatedBy   string // who created it, for the record
}

// TokenInfo describes a key without exposing its hash or plaintext value.
type TokenInfo struct {
	ID          string
	Name        string
	Org         string
	Permissions auth.Grants
	Description string
	CreatedBy   string
	CreatedAt   time.Time
	ExpiresAt   *time.Time
	LastUsedAt  *time.Time
	RevokedAt   *time.Time
}

const tokenColumns = `id, name, COALESCE(org, ''), grants, COALESCE(description, ''), COALESCE(created_by, ''),
	created_at, expires_at, last_used_at, revoked_at`

func scanToken(row interface{ Scan(...any) error }) (TokenInfo, error) {
	var t TokenInfo
	var grants []byte
	if err := row.Scan(&t.ID, &t.Name, &t.Org, &grants, &t.Description, &t.CreatedBy,
		&t.CreatedAt, &t.ExpiresAt, &t.LastUsedAt, &t.RevokedAt); err != nil {
		return t, err
	}
	if err := json.Unmarshal(grants, &t.Permissions); err != nil {
		return t, fmt.Errorf("store: decode grants of key %s: %w", t.Name, err)
	}
	return t, nil
}

// Create generates a new key from spec, stores its hash, and returns the
// plaintext key with the stored record. The plaintext is never stored and
// this is the only time it is available. It returns ErrConflict if a key
// already has that name. The grants are normalized but not validated:
// callers validate them, and check that their namespaces exist.
func (s *TokenStore) Create(ctx context.Context, spec TokenSpec) (token string, info TokenInfo, err error) {
	if spec.Org == "" {
		return "", info, fmt.Errorf("store: create key: an org is required")
	}
	token, hash, err := auth.GenerateToken()
	if err != nil {
		return "", info, err
	}
	grants, err := json.Marshal(spec.Grants.Normalize())
	if err != nil {
		return "", info, err
	}
	row := s.db.Pool.QueryRow(ctx, `
		INSERT INTO tokens (name, token_hash, org, grants, expires_at, description, created_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		RETURNING `+tokenColumns,
		spec.Name, hash, spec.Org, json.RawMessage(grants), spec.ExpiresAt,
		nullableString(spec.Description), nullableString(spec.CreatedBy),
	)
	info, err = scanToken(row)
	if err != nil {
		if isUniqueViolation(err) {
			return "", TokenInfo{}, ErrConflict
		}
		return "", TokenInfo{}, fmt.Errorf("store: create key: %w", err)
	}
	return token, info, nil
}

// List returns the keys whose home org is org, or every key for an empty
// org, most recently created first.
func (s *TokenStore) List(ctx context.Context, org string) ([]TokenInfo, error) {
	q := `SELECT ` + tokenColumns + ` FROM tokens`
	var args []any
	if org != "" {
		q += ` WHERE org = $1`
		args = append(args, org)
	}
	rows, err := s.db.Pool.Query(ctx, q+` ORDER BY created_at DESC`, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list keys: %w", err)
	}
	defer rows.Close()

	var out []TokenInfo
	for rows.Next() {
		t, err := scanToken(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan key: %w", err)
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// GetByName returns the key named name, or ErrNotFound.
func (s *TokenStore) GetByName(ctx context.Context, name string) (*TokenInfo, error) {
	t, err := scanToken(s.db.Pool.QueryRow(ctx, `SELECT `+tokenColumns+` FROM tokens WHERE name = $1`, name))
	if err != nil {
		if isNoRows(err) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("store: get key: %w", err)
	}
	return &t, nil
}

func nullableString(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// Revoke marks the key named name as revoked. Revoking an already-revoked
// or missing key is not an error.
func (s *TokenStore) Revoke(ctx context.Context, name string) error {
	_, err := s.db.Pool.Exec(ctx,
		`UPDATE tokens SET revoked_at = now() WHERE name = $1 AND revoked_at IS NULL`,
		name,
	)
	if err != nil {
		return fmt.Errorf("store: revoke key: %w", err)
	}
	return nil
}

// RevokeID revokes the key with that id in org. It returns ErrNotFound if
// org has no such key; revoking an already-revoked key is not an error.
func (s *TokenStore) RevokeID(ctx context.Context, org, id string) error {
	var revoked *time.Time
	err := s.db.Pool.QueryRow(ctx, `SELECT revoked_at FROM tokens WHERE id = $1 AND org = $2`, id, org).Scan(&revoked)
	if err != nil {
		if isNoRows(err) || isInvalidUUID(err) {
			return ErrNotFound
		}
		return fmt.Errorf("store: revoke key: %w", err)
	}
	if revoked != nil {
		return nil
	}
	if _, err := s.db.Pool.Exec(ctx, `UPDATE tokens SET revoked_at = now() WHERE id = $1 AND org = $2 AND revoked_at IS NULL`, id, org); err != nil {
		return fmt.Errorf("store: revoke key: %w", err)
	}
	return nil
}

// SetGrants replaces the permissions of the key named name. It returns
// ErrNotFound if there is no such key.
func (s *TokenStore) SetGrants(ctx context.Context, name string, grants auth.Grants) error {
	raw, err := json.Marshal(grants.Normalize())
	if err != nil {
		return err
	}
	tag, err := s.db.Pool.Exec(ctx, `UPDATE tokens SET grants = $1 WHERE name = $2`, json.RawMessage(raw), name)
	if err != nil {
		return fmt.Errorf("store: set key permissions: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// Authenticate returns the unrevoked key whose hash is tokenHash, or nil,
// and best-effort records its use. It implements auth.Store; the
// middleware judges expiry.
func (s *TokenStore) Authenticate(ctx context.Context, tokenHash string) (*auth.Principal, error) {
	var p auth.Principal
	var grants []byte
	err := s.db.Pool.QueryRow(ctx,
		`SELECT id, name, COALESCE(org, ''), grants, expires_at FROM tokens WHERE token_hash = $1 AND revoked_at IS NULL`,
		tokenHash,
	).Scan(&p.ID, &p.Name, &p.Org, &grants, &p.ExpiresAt)
	if err != nil {
		if isNoRows(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("store: authenticate: %w", err)
	}
	if err := json.Unmarshal(grants, &p.Grants); err != nil {
		return nil, fmt.Errorf("store: decode grants of key %s: %w", p.Name, err)
	}

	// Best-effort: a failure here must not fail the request.
	_, _ = s.db.Pool.Exec(ctx, `UPDATE tokens SET last_used_at = now() WHERE id = $1`, p.ID)

	return &p, nil
}
