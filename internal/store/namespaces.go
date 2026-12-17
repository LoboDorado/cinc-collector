package store

import (
	"context"
	"fmt"
	"time"
)

// Namespace is an owner namespace for InSpec profiles, within one org.
type Namespace struct {
	ID          string
	Org         string
	Name        string
	Description string
	CreatedBy   string
	CreatedAt   time.Time
}

// NamespaceStore manages the namespaces table.
type NamespaceStore struct {
	db *DB
}

// NewNamespaceStore returns a NamespaceStore backed by db.
func NewNamespaceStore(db *DB) *NamespaceStore { return &NamespaceStore{db: db} }

const namespaceColumns = `id, org, name, COALESCE(description, ''), COALESCE(created_by, ''), created_at`

func scanNamespace(row interface{ Scan(...any) error }) (Namespace, error) {
	var n Namespace
	err := row.Scan(&n.ID, &n.Org, &n.Name, &n.Description, &n.CreatedBy, &n.CreatedAt)
	return n, err
}

// Create adds a namespace. It returns ErrConflict if org already has one of
// that name. The caller validates the name (auth.ValidNamespaceName).
func (s *NamespaceStore) Create(ctx context.Context, n Namespace) (Namespace, error) {
	out, err := scanNamespace(s.db.Pool.QueryRow(ctx, `
		INSERT INTO namespaces (org, name, description, created_by)
		VALUES ($1, $2, $3, $4)
		RETURNING `+namespaceColumns,
		n.Org, n.Name, nullableString(n.Description), nullableString(n.CreatedBy),
	))
	if err != nil {
		if isUniqueViolation(err) {
			return Namespace{}, ErrConflict
		}
		return Namespace{}, fmt.Errorf("store: create namespace: %w", err)
	}
	return out, nil
}

// Get returns one namespace, or ErrNotFound.
func (s *NamespaceStore) Get(ctx context.Context, org, name string) (*Namespace, error) {
	n, err := scanNamespace(s.db.Pool.QueryRow(ctx,
		`SELECT `+namespaceColumns+` FROM namespaces WHERE org = $1 AND name = $2`, org, name))
	if err != nil {
		if isNoRows(err) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("store: get namespace: %w", err)
	}
	return &n, nil
}

// List returns org's namespaces, by name.
func (s *NamespaceStore) List(ctx context.Context, org string) ([]Namespace, error) {
	rows, err := s.db.Pool.Query(ctx,
		`SELECT `+namespaceColumns+` FROM namespaces WHERE org = $1 ORDER BY name`, org)
	if err != nil {
		return nil, fmt.Errorf("store: list namespaces: %w", err)
	}
	defer rows.Close()
	var out []Namespace
	for rows.Next() {
		n, err := scanNamespace(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan namespace: %w", err)
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// Delete removes an empty namespace. It returns ErrNotFound if there is no
// such namespace, and ErrNotEmpty if any profile version is still in it.
func (s *NamespaceStore) Delete(ctx context.Context, org, name string) error {
	if _, err := s.Get(ctx, org, name); err != nil {
		return err
	}
	tag, err := s.db.Pool.Exec(ctx, `
		DELETE FROM namespaces
		 WHERE org = $1 AND name = $2
		   AND NOT EXISTS (SELECT 1 FROM profile_versions WHERE org = $1 AND namespace = $2)`,
		org, name)
	if err != nil {
		return fmt.Errorf("store: delete namespace: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotEmpty
	}
	return nil
}
