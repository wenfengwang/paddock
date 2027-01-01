// SPDX-License-Identifier: AGPL-3.0-only

package migrate

import (
	"context"
	"fmt"
	"io/fs"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const createTable = `CREATE TABLE IF NOT EXISTS schema_migrations (
  service    TEXT           NOT NULL,
  version    BIGINT         NOT NULL,
  name       TEXT           NOT NULL,
  applied_at TIMESTAMPTZ(3) NOT NULL DEFAULT now(),
  PRIMARY KEY (service, version)
)`

const lockKey int64 = 0x7061646d6967

// Apply runs those files of a set that the database has not had, in order, each in a transaction with its record.
func Apply(ctx context.Context, db *pgxpool.Pool, set string, files fs.FS) error {
	names, err := fs.Glob(files, "*.sql")
	for had := -1; err == nil && had < len(names); {
		err = Locked(ctx, db, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, createTable); err != nil {
				return err
			}
			rows, _ := tx.Query(ctx, "SELECT name || '.sql' FROM schema_migrations WHERE service = $1 ORDER BY version", set)
			recorded, err := pgx.CollectRows(rows, pgx.RowTo[string])
			if err != nil {
				return err
			}
			had = len(recorded)
			if both := min(had, len(names)); !slices.Equal(recorded[:both], names[:both]) {
				return fmt.Errorf("schema_migrations does not match the embedded migrations (recorded: %s; embedded: %s)", strings.Join(recorded, ", "), strings.Join(names, ", "))
			} else if had > both {
				return fmt.Errorf("the database is newer than this binary (recorded versions with no embedded file: %s): this paddock binary is older than the database; upgrade the binary", strings.Join(recorded[both:], ", "))
			} else if had == len(names) {
				return nil
			}
			sql, err := fs.ReadFile(files, names[had])
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, string(sql)); err != nil {
				return fmt.Errorf("%s: %w", names[had], err)
			}
			_, err = tx.Exec(ctx, "INSERT INTO schema_migrations (service, version, name) VALUES ($1, split_part($2, '_', 1)::bigint, $2)", set, strings.TrimSuffix(names[had], ".sql"))
			return err
		})
	}
	if err != nil {
		return fmt.Errorf("migrate %s: %w", set, err)
	}
	return nil
}

// Locked runs fn while no other server changes the tables.
func Locked(ctx context.Context, db *pgxpool.Pool, fn func(pgx.Tx) error) error {
	return pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, fmt.Sprintf("SET LOCAL lock_timeout = '60s'; SELECT pg_advisory_xact_lock(%d)", lockKey)); err != nil {
			return fmt.Errorf("take the lock: %w", err)
		}
		return fn(tx)
	})
}
