package sqlmig

import (
	"context"
	"database/sql"
	"fmt"
)

// createLedger is the table typeorm wrote, kept exactly as it was: these
// services were node services first, and their databases still hold the rows it
// left. The constraint carries typeorm's own name on typeorm's own table, so a
// database that gets its ledger from here looks like one that got it from
// typeorm; a table under any other name takes a name of its own, because
// constraint names are unique across the schema and two ledgers cannot both be
// that one.
func createLedger(table string) string {
	key := "PK_" + table
	if table == "migrations" {
		key = "PK_8c82d7f526340ab734260ea46be"
	}

	return fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %q (
	"id" SERIAL NOT NULL,
	"timestamp" bigint NOT NULL,
	"name" character varying NOT NULL,
	CONSTRAINT %q PRIMARY KEY ("id")
);
CREATE TABLE IF NOT EXISTS %q (
	"name" character varying NOT NULL,
	"checksum" character(64) NOT NULL,
	"recorded_at" timestamptz NOT NULL DEFAULT now(),
	CONSTRAINT %q PRIMARY KEY ("name")
)`, table, key, table+"_checksum", "PK_"+table+"_checksum")
}

func (m *Migrations) ensure(ctx context.Context, db *sql.DB) error {
	if _, err := db.ExecContext(ctx, createLedger(m.table)); err != nil {
		return fmt.Errorf("the database refused the migrations table: %w", err)
	}

	return nil
}

// applied is what the database says it has, oldest first.
func (m *Migrations) applied(ctx context.Context, db *sql.DB) ([]string, error) {
	if err := m.ensure(ctx, db); err != nil {
		return nil, err
	}

	rows, err := db.QueryContext(ctx, fmt.Sprintf(`SELECT "name" FROM %q ORDER BY "timestamp", "id"`, m.table))
	if err != nil {
		return nil, fmt.Errorf("read the applied migrations: %w", err)
	}
	defer rows.Close()

	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}

	return names, rows.Err()
}

func (m *Migrations) checksums(ctx context.Context, db *sql.DB) (map[string]string, error) {
	if err := m.ensure(ctx, db); err != nil {
		return nil, err
	}

	rows, err := db.QueryContext(ctx, fmt.Sprintf(`SELECT "name", "checksum" FROM %q`, m.table+"_checksum"))
	if err != nil {
		return nil, fmt.Errorf("read the recorded checksums: %w", err)
	}
	defer rows.Close()

	recorded := map[string]string{}
	for rows.Next() {
		var name, sum string
		if err := rows.Scan(&name, &sum); err != nil {
			return nil, err
		}
		recorded[name] = sum
	}

	return recorded, rows.Err()
}

type executor interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func (m *Migrations) record(ctx context.Context, on executor, migration Migration) error {
	if _, err := on.ExecContext(ctx,
		fmt.Sprintf(`INSERT INTO %q ("timestamp", "name") VALUES ($1, $2)`, m.table),
		migration.Stamp, migration.Name); err != nil {
		return fmt.Errorf("write the ledger: %w", err)
	}

	_, err := on.ExecContext(ctx,
		fmt.Sprintf(`INSERT INTO %q ("name", "checksum") VALUES ($1, $2)
			ON CONFLICT ("name") DO UPDATE SET "checksum" = EXCLUDED."checksum", "recorded_at" = now()`, m.table+"_checksum"),
		migration.Name, migration.Checksum())

	return err
}

func (m *Migrations) forget(ctx context.Context, on executor, name string) error {
	if _, err := on.ExecContext(ctx, fmt.Sprintf(`DELETE FROM %q WHERE "name" = $1`, m.table), name); err != nil {
		return fmt.Errorf("forget the migration: %w", err)
	}
	_, err := on.ExecContext(ctx, fmt.Sprintf(`DELETE FROM %q WHERE "name" = $1`, m.table+"_checksum"), name)

	return err
}
