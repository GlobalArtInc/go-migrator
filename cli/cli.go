// Package cli is the hand-run side: what is left once the services apply their
// own migrations on the way up.
package cli

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"

	sqlmig "github.com/GlobalArtInc/go-migrator"
)

const usage = `sqlmig <command>

  status                  what the binary carries and what the database has (default)
  up [--to NAME]          apply everything pending, or stop after NAME
  down [--steps N]        take the last migration back, or the last N
  mark [NAME]             record as applied without running - for a schema that already has it
  mark --to NAME          the same, for everything pending up to and including NAME
  unmark NAME             drop the ledger row without running the down
  verify                  report files edited after the database ran them
  create SLUG             write a new .up.sql / .down.sql pair into the checkout

  --dry-run               with up or down: print the sql instead of running it
`

// Command is one invocation, read off the command line.
type Command struct {
	name   string
	target string
	// toward is set when the name came from --to rather than a bare argument;
	// only mark tells the two apart.
	toward bool
	steps  int
	dryRun bool
	slug   string
}

// Read parses the command line.
func Read() (Command, error) { return Parse(os.Args[1:]) }

func Parse(args []string) (Command, error) {
	command := Command{name: "status", steps: 1}
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		command.name, args = args[0], args[1:]
	}

	var positional []string
	for i := 0; i < len(args); i++ {
		switch argument := args[i]; argument {
		case "--dry-run":
			command.dryRun = true
		case "--all":
		case "--to":
			if i+1 >= len(args) {
				return command, fmt.Errorf("--to wants a name")
			}
			i++
			command.target, command.toward = args[i], true
		case "--steps":
			if i+1 >= len(args) {
				return command, fmt.Errorf("--steps wants a number")
			}
			i++
			steps, err := strconv.Atoi(args[i])
			if err != nil {
				return command, fmt.Errorf("%s is not a number", args[i])
			}
			command.steps = steps
		default:
			if strings.HasPrefix(argument, "-") {
				return command, fmt.Errorf("unknown option %s", argument)
			}
			positional = append(positional, argument)
		}
	}

	switch command.name {
	case "show":
		command.name = "status"
	case "new":
		command.name = "create"
	}

	switch command.name {
	case "status", "verify", "up", "down", "help", "--help", "-h":
		if command.name == "up" && command.target == "" && len(positional) > 0 {
			command.target = positional[0]
		}
	case "mark":
		if command.target == "" && len(positional) > 0 {
			command.target = positional[0]
		}
	case "unmark":
		if len(positional) == 0 {
			return command, fmt.Errorf("unmark wants the name of a migration")
		}
		command.target = positional[0]
	case "create":
		if len(positional) == 0 {
			return command, fmt.Errorf("create wants a slug, such as add-billing-plan")
		}
		command.slug = positional[0]
	default:
		return command, fmt.Errorf("unknown command %s\n\n%s", command.name, usage)
	}

	return command, nil
}

// NeedsDatabase reports whether the command has anything to ask a database.
// create and help are answered without one.
func (c Command) NeedsDatabase() bool {
	return c.name != "create" && c.name != "help" && c.name != "--help" && c.name != "-h"
}

// Marking is how mark was asked for, so a caller can act on it directly.
func (c Command) Marking() sqlmig.Marking {
	switch {
	case c.target == "":
		return sqlmig.All()
	case c.toward:
		return sqlmig.Through(c.target)
	default:
		return sqlmig.One(c.target)
	}
}

// Run does the command.
func (c Command) Run(ctx context.Context, migrations *sqlmig.Migrations, db *sql.DB) error {
	switch c.name {
	case "help", "--help", "-h":
		fmt.Print(usage)

		return nil
	case "create":
		written, err := migrations.Create(c.slug, time.Now().UnixMilli())
		if err != nil {
			return err
		}
		for _, path := range written {
			slog.Info("wrote a migration", "path", path)
		}

		return nil
	}

	if db == nil {
		return fmt.Errorf("this command needs a database connection")
	}

	switch c.name {
	case "status":
		return status(ctx, migrations, db)
	case "verify":
		return verify(ctx, migrations, db)
	case "up":
		if c.dryRun {
			return plan(ctx, migrations, db, c.target, true)
		}
		_, err := migrations.ApplyThrough(ctx, db, c.target)

		return err
	case "down":
		if c.dryRun {
			return plan(ctx, migrations, db, "", false)
		}
		_, err := migrations.Revert(ctx, db, c.steps)

		return err
	case "mark":
		_, err := migrations.Mark(ctx, db, c.Marking())

		return err
	case "unmark":
		if err := migrations.Unmark(ctx, db, c.target); err != nil {
			return err
		}
		slog.Info("dropped the ledger row", "migration", c.target)

		return nil
	}

	return fmt.Errorf("unknown command %s", c.name)
}

func status(ctx context.Context, migrations *sqlmig.Migrations, db *sql.DB) error {
	state, err := migrations.Status(ctx, db)
	if err != nil {
		return err
	}

	for _, entry := range state.Entries {
		which := "pending"
		if entry.Applied {
			which = "applied"
		}
		slog.Info("migration",
			"migration", entry.Name,
			"state", which,
			"checksum", string(entry.Checksum),
			"reversible", entry.Reversible)
	}
	for _, name := range state.Unknown {
		slog.Warn("recorded in the database but not carried by this build", "migration", name)
	}

	return nil
}

func verify(ctx context.Context, migrations *sqlmig.Migrations, db *sql.DB) error {
	state, err := migrations.Status(ctx, db)
	if err != nil {
		return err
	}

	var drifted []string
	for _, entry := range state.Entries {
		if entry.Checksum == sqlmig.Drift {
			drifted = append(drifted, entry.Name)
		}
	}
	if len(drifted) == 0 {
		slog.Info("every applied migration is the file that ran", "checked", len(state.Entries))

		return nil
	}

	return fmt.Errorf("edited after the database ran them, so the schema is not what these files describe: %s",
		strings.Join(drifted, ", "))
}

func plan(ctx context.Context, migrations *sqlmig.Migrations, db *sql.DB, target string, forward bool) error {
	state, err := migrations.Status(ctx, db)
	if err != nil {
		return err
	}
	carried, err := migrations.All()
	if err != nil {
		return err
	}

	if forward {
		for _, migration := range carried {
			if applied(state, migration.Name) {
				continue
			}
			slog.Info("would apply", "migration", migration.Name, "sql", strings.TrimSpace(migration.Up))
			if target == migration.Name {
				break
			}
		}

		return nil
	}

	for i := len(state.Entries) - 1; i >= 0; i-- {
		entry := state.Entries[i]
		if !entry.Applied {
			continue
		}
		migration, ok := findIn(carried, entry.Name)
		if !ok {
			continue
		}
		if !migration.Reversible() {
			return fmt.Errorf("%s carries no down, so it cannot be taken back", migration.Name)
		}
		slog.Info("would revert", "migration", migration.Name, "sql", strings.TrimSpace(migration.Down))

		break
	}

	return nil
}

func applied(state sqlmig.Status, name string) bool {
	for _, entry := range state.Entries {
		if entry.Name == name {
			return entry.Applied
		}
	}

	return false
}

func findIn(carried []sqlmig.Migration, name string) (sqlmig.Migration, bool) {
	for _, migration := range carried {
		if migration.Name == name {
			return migration, true
		}
	}

	return sqlmig.Migration{}, false
}

// Report turns the outcome into an exit code, saying what went wrong through the
// same handler as everything else: a job's output is read by a machine, and one
// plain line in the middle of a stream of json is a line nobody sees.
func Report(err error) int {
	if err == nil {
		return 0
	}
	slog.Error("the migrator stopped", "error", err.Error())

	return 1
}
