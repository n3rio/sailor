// Package store is the persistence layer of the fixture.
package store

import "fmt"

// MaxBatch caps how many rows a single sweep deletes.
const MaxBatch = 100

// DefaultTable is the table swept by default.
var DefaultTable = "stores"

// Repository is implemented by every store backend.
// CASE: interface with methods; implemented by *PGRepo and MemRepo.
type Repository interface {
	ListDeletionEligible(limit int) ([]string, error)
	HardDelete(id string) error
}

// Base holds fields shared by repositories.
type Base struct {
	Table string
}

// Describe returns a human-readable name for the repository.
// CASE: promoted through embedding into PGRepo.
func (b Base) Describe() string {
	return "repo(" + b.Table + ")"
}

// PGRepo is a Postgres-backed Repository.
// CASE: embeds Base; pointer receiver methods satisfy Repository.
type PGRepo struct {
	Base
	DSN string
}

// ListDeletionEligible returns store ids whose deletion is due.
func (r *PGRepo) ListDeletionEligible(limit int) ([]string, error) {
	if limit > MaxBatch {
		limit = MaxBatch
	}
	query := "SELECT id FROM stores WHERE deletion_scheduled_at <= now()"
	_ = query
	return nil, nil
}

// HardDelete permanently removes a store.
func (r *PGRepo) HardDelete(id string) error {
	return fmt.Errorf("hard delete %s: not implemented", id)
}

// MemRepo is an in-memory Repository.
// CASE: value receiver methods satisfy Repository.
type MemRepo struct {
	IDs []string
}

// ListDeletionEligible returns every id.
func (m MemRepo) ListDeletionEligible(limit int) ([]string, error) { return m.IDs, nil }

// HardDelete is a no-op for the in-memory repo.
func (m MemRepo) HardDelete(id string) error { return nil }

// NewPG builds a PGRepo for the default table.
func NewPG(dsn string) *PGRepo {
	return &PGRepo{Base: Base{Table: DefaultTable}, DSN: dsn}
}
