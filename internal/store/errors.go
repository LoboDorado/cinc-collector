package store

import (
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// ErrNotFound is returned by single-row lookups that find nothing.
var ErrNotFound = errors.New("store: not found")

// ErrConflict is returned by a Create whose row already exists.
var ErrConflict = errors.New("store: already exists")

// ErrOtherOrg is returned when a write names a row, by its id, that
// belongs to another org: RunStore.Upsert with another org's run_id.
var ErrOtherOrg = errors.New("store: belongs to another org")

func isNoRows(err error) bool {
	return errors.Is(err, pgx.ErrNoRows)
}

// ErrNotEmpty is returned when deleting something that still holds data,
// such as a namespace with profiles in it.
var ErrNotEmpty = errors.New("store: not empty")

// isUniqueViolation reports whether err is a unique-constraint violation,
// SQLSTATE 23505. SereneDB reports it with the same code as PostgreSQL.
func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

// isInvalidUUID reports whether err is a malformed value for a UUID column,
// SQLSTATE 22P02, as for an id taken from a URL. Callers treat it as no such
// row.
func isInvalidUUID(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "22P02"
}
