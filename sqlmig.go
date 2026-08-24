// Package sqlmig applies SQL migrations to services that were node services
// first.
//
// The .up.sql / .down.sql files travel inside the binary or come off a mount,
// and the ledger stays the table typeorm wrote - the rows a rewritten service
// finds in production are the rows it keeps.
package sqlmig

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Migrations points a directory of file pairs at a database.
type Migrations struct {
	files fs.FS
	root  string
	// source is where the files live in a checkout, when they live anywhere.
	source   string
	table    string
	lockKey  int64
	lockWait time.Duration
}

// lockKey is taken by every service on a database, so replicas starting together
// migrate once: the first one through does the work, the rest wait and then find
// nothing left to do.
const lockKey int64 = 6113251907444282112

// lockWait is long enough for the slowest migration somebody else is running,
// short enough that a lock nobody will release ends the start with a message
// instead of leaving the service silent behind a port that never opens.
const lockWait = 150 * time.Second

// Embed carries a directory the binary was built with.
//
//	//go:embed migrations/*.sql
//	var files embed.FS
//
//	var migrations = sqlmig.Embed(files, "migrations")
func Embed(files fs.FS, root string) *Migrations {
	return &Migrations{files: files, root: root, table: "migrations", lockKey: lockKey, lockWait: lockWait}
}

// FromDir reads the files off disk instead of carrying them. This is for the
// image that runs nothing but the migrator: it is one image for every schema and
// cannot have been built with any of them.
func FromDir(directory string) *Migrations {
	return &Migrations{
		files:    os.DirFS(directory),
		root:     ".",
		source:   directory,
		table:    "migrations",
		lockKey:  lockKey,
		lockWait: lockWait,
	}
}

// Table names the ledger. "migrations" unless typeorm was told otherwise.
func (m *Migrations) Table(table string) *Migrations {
	m.table = table

	return m
}

// LockKey is only worth changing when two schemas share one database and should
// not wait on each other.
func (m *Migrations) LockKey(key int64) *Migrations {
	m.lockKey = key

	return m
}

// LockWait is how long a start will wait behind another one before giving up.
func (m *Migrations) LockWait(wait time.Duration) *Migrations {
	m.lockWait = wait

	return m
}

// Ledger is the name of the table this build keeps, so it can be checked against
// the one the database actually has.
func (m *Migrations) Ledger() string { return m.table }

// Source is where the files live in a checkout. Only meaningful on the machine
// the binary was built on, which is where new migrations get written.
func (m *Migrations) Source() string { return m.source }

// All is everything this build carries, oldest first.
func (m *Migrations) All() ([]Migration, error) {
	// os.DirFS roots the paths at ".", which is no help to whoever has to go
	// and look; the directory it was opened on is
	where := m.root
	if m.source != "" {
		where = m.source
	}

	return all(m.files, m.root, where)
}

// Apply brings the schema up. This is what a service calls before it serves
// anything: a service against a half-built schema answers wrongly rather than
// not at all, so a migration that fails takes the start with it.
func (m *Migrations) Apply(ctx context.Context, db *sql.DB) ([]string, error) {
	return m.ApplyThrough(ctx, db, "")
}

// ApplyThrough is the same, stopping after the named migration.
func (m *Migrations) ApplyThrough(ctx context.Context, db *sql.DB, target string) ([]string, error) {
	var ran []string
	err := m.locked(ctx, db, func() error {
		carried, err := m.All()
		if err != nil {
			return err
		}
		if target != "" && !holds(carried, target) {
			return fmt.Errorf("%s is recorded as applied but is not part of this build", target)
		}

		done, err := m.applied(ctx, db)
		if err != nil {
			return err
		}

		for _, migration := range pending(carried, done) {
			if err := m.run(ctx, db, migration, migration.Up, true); err != nil {
				return err
			}
			slog.Info("applied a migration", "migration", migration.Name)
			ran = append(ran, migration.Name)

			if target == migration.Name {
				break
			}
		}

		slog.Info("the schema is up to date", "applied", len(ran))

		return nil
	})

	return ran, err
}

// Revert takes the last steps applied migrations back, newest first.
func (m *Migrations) Revert(ctx context.Context, db *sql.DB, steps int) ([]string, error) {
	var reverted []string
	err := m.locked(ctx, db, func() error {
		done, err := m.applied(ctx, db)
		if err != nil {
			return err
		}
		carried, err := m.All()
		if err != nil {
			return err
		}

		for range steps {
			if len(done) == 0 {
				break
			}
			name := done[len(done)-1]
			done = done[:len(done)-1]

			migration, ok := find(carried, name)
			if !ok {
				return fmt.Errorf("%s is recorded as applied but is not part of this build", name)
			}
			if !migration.Reversible() {
				return fmt.Errorf("%s carries no down, so it cannot be taken back", name)
			}

			if err := m.run(ctx, db, migration, migration.Down, false); err != nil {
				return err
			}
			slog.Info("reverted a migration", "migration", name)
			reverted = append(reverted, name)
		}

		return nil
	})

	return reverted, err
}

// Marking says which of the pending migrations Mark should record.
type Marking struct {
	name    string
	through bool
}

// All records every pending migration.
func All() Marking { return Marking{} }

// One records just the named migration.
func One(name string) Marking { return Marking{name: name} }

// Through records everything pending up to and including the named migration,
// which is what a schema built before the history was written usually needs.
func Through(name string) Marking { return Marking{name: name, through: true} }

// Mark records migrations as applied without running them. This is for a schema
// that already has the change - a database somebody built by hand, or one where
// the history was lost while the rows stayed.
func (m *Migrations) Mark(ctx context.Context, db *sql.DB, marking Marking) ([]string, error) {
	var marked []string
	err := m.locked(ctx, db, func() error {
		carried, err := m.All()
		if err != nil {
			return err
		}
		if marking.name != "" && !holds(carried, marking.name) {
			return fmt.Errorf("%s is not part of this build", marking.name)
		}

		done, err := m.applied(ctx, db)
		if err != nil {
			return err
		}

		for _, migration := range pending(carried, done) {
			if marking.name != "" && !marking.through && marking.name != migration.Name {
				continue
			}

			transaction, err := db.BeginTx(ctx, nil)
			if err != nil {
				return err
			}
			if err := m.record(ctx, transaction, migration); err != nil {
				_ = transaction.Rollback()

				return err
			}
			if err := transaction.Commit(); err != nil {
				return err
			}

			slog.Info("marked as applied without running it", "migration", migration.Name)
			marked = append(marked, migration.Name)

			if marking.name == migration.Name {
				break
			}
		}

		slog.Info("recorded without running them", "marked", len(marked))

		return nil
	})

	return marked, err
}

// Unmark drops the ledger row for a migration without running its down.
func (m *Migrations) Unmark(ctx context.Context, db *sql.DB, name string) error {
	done, err := m.applied(ctx, db)
	if err != nil {
		return err
	}
	if !contains(done, name) {
		return fmt.Errorf("%s is not recorded as applied", name)
	}

	transaction, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := m.forget(ctx, transaction, name); err != nil {
		_ = transaction.Rollback()

		return err
	}

	return transaction.Commit()
}

// Checksum says what the database knows about the file that ran.
type Checksum string

const (
	// Match means the file is the one that ran.
	Match Checksum = "match"
	// Drift means the file was edited after the database ran it, so the schema
	// in front of you is not the schema this file describes.
	Drift Checksum = "edited since it ran"
	// Unrecorded means it was applied before anything wrote checksums - typeorm,
	// or a hand.
	Unrecorded Checksum = "applied before this tool"
	// NotApplied means the database does not have it yet.
	NotApplied Checksum = "not applied"
)

// Entry is one migration with what the database has to say about it.
type Entry struct {
	Name       string
	Stamp      int64
	Applied    bool
	Reversible bool
	Checksum   Checksum
}

// Status is every migration this build carries, and whatever the database has
// that the build does not.
type Status struct {
	Entries []Entry
	// Unknown is recorded in the database and not carried by this build. An
	// older service is still running, or a migration was deleted after it had
	// been applied.
	Unknown []string
}

func (m *Migrations) Status(ctx context.Context, db *sql.DB) (Status, error) {
	done, err := m.applied(ctx, db)
	if err != nil {
		return Status{}, err
	}
	recorded, err := m.checksums(ctx, db)
	if err != nil {
		return Status{}, err
	}
	carried, err := m.All()
	if err != nil {
		return Status{}, err
	}

	status := Status{Entries: make([]Entry, 0, len(carried))}
	for _, migration := range carried {
		applied := contains(done, migration.Name)
		state := NotApplied
		if applied {
			switch sum, ok := recorded[migration.Name]; {
			case !ok:
				state = Unrecorded
			case sum == migration.Checksum():
				state = Match
			default:
				state = Drift
			}
		}

		status.Entries = append(status.Entries, Entry{
			Name:       migration.Name,
			Stamp:      migration.Stamp,
			Applied:    applied,
			Reversible: migration.Reversible(),
			Checksum:   state,
		})
	}

	for _, name := range done {
		if !holds(carried, name) {
			status.Unknown = append(status.Unknown, name)
		}
	}

	return status, nil
}

// run applies one migration and writes the ledger for it.
func (m *Migrations) run(ctx context.Context, db *sql.DB, migration Migration, statements string, forward bool) error {
	write := func(on executor) error {
		if forward {
			return m.record(ctx, on, migration)
		}

		return m.forget(ctx, on, migration.Name)
	}

	// a file that asks for it runs on its own: CREATE INDEX CONCURRENTLY and its
	// like refuse to be wrapped
	if !migration.Transactional() {
		if _, err := db.ExecContext(ctx, statements); err != nil {
			return fmt.Errorf("%s failed: %w", migration.Name, err)
		}
		if err := write(db); err != nil {
			slog.Error("the migration ran but the ledger was not written; record it with mark",
				"migration", migration.Name)

			return err
		}

		return nil
	}

	// each one stands or falls on its own, the way typeorm ran them
	transaction, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if _, err := transaction.ExecContext(ctx, statements); err != nil {
		_ = transaction.Rollback()

		return fmt.Errorf("%s failed: %w", migration.Name, err)
	}
	if err := write(transaction); err != nil {
		_ = transaction.Rollback()

		return err
	}

	return transaction.Commit()
}

// locked holds the migration lock on a connection of its own, taken out of the
// pool and kept until the work is done.
//
// It has to be a connection rather than a transaction. A transaction would do
// for the lock, but it also holds a snapshot open, and CREATE INDEX
// CONCURRENTLY waits for every transaction older than itself before it will
// build - so the migration that most needs to run outside a transaction would
// wait on the lock that is letting it run, for as long as the deadline allows.
// It also has to be a pinned connection rather than the pool: the pool hands
// each statement to whichever connection is free, and a lock released on a
// different connection than it was taken on releases nothing.
func (m *Migrations) locked(ctx context.Context, db *sql.DB, work func() error) error {
	if err := m.ensure(ctx, db); err != nil {
		return err
	}

	guard, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer guard.Close()

	// long enough for the slowest migration somebody else is running, short
	// enough that a lock nobody will release ends the start with a message
	// instead of leaving the service silent behind a port that never opens
	waiting, stop := context.WithTimeout(ctx, m.lockWait)
	defer stop()

	if _, err := guard.ExecContext(waiting, "SELECT pg_advisory_lock($1)", m.lockKey); err != nil {
		return fmt.Errorf("take the migration lock: %w", err)
	}
	defer func() {
		_, _ = guard.ExecContext(context.WithoutCancel(ctx), "SELECT pg_advisory_unlock($1)", m.lockKey)
	}()

	return work()
}

// Create writes an empty .up.sql / .down.sql pair into the checkout, stamped
// with the time, so the pair is never half-made or out of order.
func (m *Migrations) Create(slug string, stamp int64) ([]string, error) {
	if m.source == "" {
		return nil, errors.New("this build carries its migrations; create only works in a checkout")
	}
	if info, err := os.Stat(m.source); err != nil || !info.IsDir() {
		return nil, fmt.Errorf("the migrations directory is not on disk at %s", m.source)
	}

	slug = strings.Trim(strings.ToLower(strings.ReplaceAll(strings.ReplaceAll(strings.TrimSpace(slug), " ", "-"), "_", "-")), "-")
	if slug == "" || strings.IndexFunc(slug, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-')
	}) >= 0 {
		return nil, errors.New("a slug is letters, digits and dashes")
	}

	bodies := map[string]string{
		"up":   "-- write the change here\n",
		"down": "-- write what takes the change back here\n",
	}

	var written []string
	for _, side := range []string{"up", "down"} {
		name := filepath.Join(m.source, fmt.Sprintf("%d-%s.%s.sql", stamp, slug, side))
		if _, err := os.Stat(name); err == nil {
			return nil, fmt.Errorf("%s already exists", name)
		}
		if err := os.WriteFile(name, []byte(bodies[side]), 0o644); err != nil {
			return nil, fmt.Errorf("write %s: %w", name, err)
		}
		written = append(written, name)
	}

	return written, nil
}

func pending(carried []Migration, done []string) []Migration {
	left := make([]Migration, 0, len(carried))
	for _, migration := range carried {
		if !contains(done, migration.Name) {
			left = append(left, migration)
		}
	}

	return left
}

func find(carried []Migration, name string) (Migration, bool) {
	for _, migration := range carried {
		if migration.Name == name {
			return migration, true
		}
	}

	return Migration{}, false
}

func holds(carried []Migration, name string) bool {
	_, ok := find(carried, name)

	return ok
}

func contains(names []string, name string) bool {
	for _, each := range names {
		if each == name {
			return true
		}
	}

	return false
}
