// Package executionstore persists execution state in the main SQLite store.
package executionstore

import (
	"database/sql"

	"accesslayer/internal/store"
)

type Store struct {
	*store.Store
	db *sql.DB
}

func New(st *store.Store) *Store {
	return &Store{Store: st, db: store.ExecutionDB(st)}
}

type rowScanner interface {
	Scan(...any) error
}
