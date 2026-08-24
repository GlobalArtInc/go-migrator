// Command sqlmig is the migrator on its own, for the image that carries no
// schema of its own.
//
// One image runs every schema: the files come off a mount rather than from
// inside the binary, so the same tag migrates every database there is.
//
//	MIGRATIONS_DIR    where the .up.sql / .down.sql pairs are (/migrations)
//	MIGRATIONS_TABLE  the ledger (migrations)
//	DATABASE_URL      the whole connection, or the DB_* below
//	DB_HOST DB_PORT DB_USER DB_PASS|DB_PASSWORD DB_NAME|DB_DATABASE DB_SCHEMA DB_SSL_MODE
package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"

	sqlmig "github.com/GlobalArtInc/go-migrator"
	"github.com/GlobalArtInc/go-migrator/cli"
	_ "github.com/jackc/pgx/v5/stdlib"
)

func main() {
	// the same handler the go services here use, so a job's output reads like
	// everything else in the collector
	level := slog.LevelInfo
	if err := level.UnmarshalText([]byte(env("LOG_LEVEL", "info"))); err != nil {
		level = slog.LevelInfo
	}
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: level})).
		With("service", "migrator"))

	os.Exit(cli.Report(run()))
}

func run() error {
	ctx := context.Background()

	command, err := cli.Read()
	if err != nil {
		return err
	}

	directory := env("MIGRATIONS_DIR", "/migrations")
	migrations := sqlmig.FromDir(directory)
	if table := os.Getenv("MIGRATIONS_TABLE"); table != "" {
		migrations = migrations.Table(table)
	}

	var db *sql.DB
	if command.NeedsDatabase() {
		dsn, err := connection()
		if err != nil {
			return err
		}
		if db, err = sql.Open("pgx", dsn); err != nil {
			return fmt.Errorf("open the database: %w", err)
		}
		defer db.Close()

		db.SetMaxOpenConns(2)
		if err := db.PingContext(ctx); err != nil {
			return fmt.Errorf("reach the database: %w", err)
		}

		// a schema-scoped service is the one case where there may be nothing to
		// put the ledger in yet; the dsn already points at it, so all that is
		// left is for it to exist
		if schema := os.Getenv("DB_SCHEMA"); schema != "" {
			if _, err := db.ExecContext(ctx, fmt.Sprintf("CREATE SCHEMA IF NOT EXISTS %q", schema)); err != nil {
				return fmt.Errorf("create the schema %s: %w", schema, err)
			}
		}
	}

	carried, err := migrations.All()
	if err != nil {
		return err
	}
	slog.Info("starting", "migrations", directory, "ledger", migrations.Ledger(), "carried", len(carried))

	return command.Run(ctx, migrations, db)
}

// connection is DATABASE_URL if it is there, otherwise the pieces. The names
// differ between the services this has to run for, so both spellings of the two
// that differ are read.
func connection() (string, error) {
	if dsn := os.Getenv("DATABASE_URL"); dsn != "" {
		return dsn, nil
	}

	host := os.Getenv("DB_HOST")
	if host == "" {
		return "", errors.New("neither DATABASE_URL nor DB_HOST is set")
	}
	user := os.Getenv("DB_USER")
	if user == "" {
		return "", errors.New("DB_USER is not set")
	}
	password := either("DB_PASS", "DB_PASSWORD")
	if password == "" {
		return "", errors.New("neither DB_PASS nor DB_PASSWORD is set")
	}
	name := either("DB_NAME", "DB_DATABASE")
	if name == "" {
		return "", errors.New("neither DB_NAME nor DB_DATABASE is set")
	}

	dsn := url.URL{
		Scheme: "postgres",
		User:   url.UserPassword(user, password),
		Host:   host + ":" + env("DB_PORT", "5432"),
		Path:   "/" + name,
	}

	query := url.Values{}
	if mode := os.Getenv("DB_SSL_MODE"); mode != "" {
		query.Set("sslmode", mode)
	}
	if schema := os.Getenv("DB_SCHEMA"); schema != "" {
		query.Set("search_path", schema)
	}
	dsn.RawQuery = query.Encode()

	return dsn.String(), nil
}

func env(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}

	return fallback
}

func either(first, second string) string {
	if value := os.Getenv(first); value != "" {
		return value
	}

	return os.Getenv(second)
}
