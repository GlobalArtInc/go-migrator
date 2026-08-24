package sqlmig_test

// Runs against a real postgres, because the whole point is what the ledger holds
// afterwards. Set SQLMIG_TEST_DATABASE_URL to a database it may own outright:
//
//	docker run --rm -d -p 5433:5432 -e POSTGRES_PASSWORD=postgres --name sqlmig-test postgres:17
//	SQLMIG_TEST_DATABASE_URL=postgres://postgres:postgres@localhost:5433/postgres go test ./...
//
// Without the variable they pass without touching anything.

import (
	"context"
	"database/sql"
	"embed"
	"os"
	"testing"

	sqlmig "github.com/GlobalArtInc/go-migrator"
	_ "github.com/jackc/pgx/v5/stdlib"
)

//go:embed testdata/migrations/*.sql
var files embed.FS

func carried() *sqlmig.Migrations { return sqlmig.Embed(files, "testdata/migrations") }

func database(t *testing.T) *sql.DB {
	t.Helper()

	dsn := os.Getenv("SQLMIG_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SQLMIG_TEST_DATABASE_URL is not set")
	}

	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatalf("the test database is reachable: %v", err)
	}
	t.Cleanup(func() { db.Close() })

	if _, err := db.Exec(`DROP TABLE IF EXISTS "widget", "migrations", "migrations_checksum", "mine", "mine_checksum"`); err != nil {
		t.Fatalf("the test database can be emptied: %v", err)
	}

	return db
}

func columns(t *testing.T, db *sql.DB, table string) []string {
	t.Helper()

	rows, err := db.Query(
		`SELECT column_name FROM information_schema.columns WHERE table_name = $1 ORDER BY column_name`, table)
	if err != nil {
		t.Fatalf("the columns are readable: %v", err)
	}
	defer rows.Close()

	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		names = append(names, name)
	}

	return names
}

func TestASchemaGoesUpAndComesBackDown(t *testing.T) {
	ctx, db := context.Background(), database(t)

	applied, err := carried().Apply(ctx, db)
	if err != nil {
		t.Fatalf("the schema goes up: %v", err)
	}
	if len(applied) != 5 {
		t.Fatalf("applied %d, want 5", len(applied))
	}
	if got := columns(t, db, "widget"); len(got) != 2 {
		t.Fatalf("widget has %v, want id and name", got)
	}

	// the second run finds nothing left, which is what every replica after the
	// first one does on the way up
	again, err := carried().Apply(ctx, db)
	if err != nil || len(again) != 0 {
		t.Fatalf("a second run is quiet: %v %v", again, err)
	}

	reverted, err := carried().Revert(ctx, db, 4)
	if err != nil {
		t.Fatalf("four come back down: %v", err)
	}
	if len(reverted) != 4 || reverted[0] != "Db91000000000003" {
		t.Fatalf("reverted %v", reverted)
	}
	if got := columns(t, db, "widget"); len(got) != 1 {
		t.Fatalf("widget has %v, want id alone", got)
	}
}

func TestTheLedgerIsTheTableTypeormWrote(t *testing.T) {
	ctx, db := context.Background(), database(t)

	if _, err := carried().Apply(ctx, db); err != nil {
		t.Fatalf("the schema goes up: %v", err)
	}

	var id int
	var stamp int64
	var name string
	if err := db.QueryRow(
		`SELECT "id", "timestamp", "name" FROM "migrations" ORDER BY "timestamp" LIMIT 1`).
		Scan(&id, &stamp, &name); err != nil {
		t.Fatalf("the ledger is readable: %v", err)
	}
	if stamp != 1000000000000 || name != "Init1000000000000" {
		t.Fatalf("the ledger holds %d %s", stamp, name)
	}
}

func TestASchemaThatAlreadyHasTheChangeIsMarkedRatherThanRun(t *testing.T) {
	ctx, db := context.Background(), database(t)

	// the change is here already, put in by a hand that left no ledger row
	if _, err := db.Exec(`CREATE TABLE "widget" ("id" SERIAL PRIMARY KEY)`); err != nil {
		t.Fatalf("the table is created by hand: %v", err)
	}

	marked, err := carried().Mark(ctx, db, sqlmig.One("Init1000000000000"))
	if err != nil || len(marked) != 1 {
		t.Fatalf("the first is marked: %v %v", marked, err)
	}

	applied, err := carried().Apply(ctx, db)
	if err != nil {
		t.Fatalf("the rest go up: %v", err)
	}
	if len(applied) != 4 {
		t.Fatalf("applied %d, want 4", len(applied))
	}
}

func TestAHistoryThatWasNeverWrittenDownIsMarkedUpToAPoint(t *testing.T) {
	ctx, db := context.Background(), database(t)

	marked, err := carried().Mark(ctx, db, sqlmig.Through("AddWidgetName1000000000001"))
	if err != nil {
		t.Fatalf("the first two are marked: %v", err)
	}
	if len(marked) != 2 || marked[1] != "AddWidgetName1000000000001" {
		t.Fatalf("marked %v", marked)
	}

	state, err := carried().Status(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	left := 0
	for _, entry := range state.Entries {
		if !entry.Applied {
			left++
		}
	}
	if left != 3 {
		t.Fatalf("%d left to apply, want 3", left)
	}
}

func TestAnEditedFileIsReportedAndAMissingOneIsToo(t *testing.T) {
	ctx, db := context.Background(), database(t)

	if _, err := carried().Apply(ctx, db); err != nil {
		t.Fatalf("the schema goes up: %v", err)
	}

	state, err := carried().Status(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range state.Entries {
		if entry.Checksum != sqlmig.Match {
			t.Fatalf("%s is %s, want a match", entry.Name, entry.Checksum)
		}
	}

	if _, err := db.Exec(`UPDATE "migrations_checksum" SET "checksum" = repeat('0', 64) WHERE "name" = 'Init1000000000000';
		INSERT INTO "migrations" ("timestamp", "name") VALUES (900000000000, 'FromAnOlderBuild900000000000')`); err != nil {
		t.Fatalf("the ledger can be disturbed: %v", err)
	}

	state, err = carried().Status(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if state.Entries[0].Checksum != sqlmig.Drift {
		t.Errorf("an edited file has to be visible, got %s", state.Entries[0].Checksum)
	}
	if len(state.Unknown) != 1 || state.Unknown[0] != "FromAnOlderBuild900000000000" {
		t.Errorf("unknown is %v", state.Unknown)
	}
}

func TestTheLedgerCanBeToldToLiveSomewhereElse(t *testing.T) {
	ctx, db := context.Background(), database(t)

	if _, err := carried().Table("mine").Apply(ctx, db); err != nil {
		t.Fatalf("the schema goes up: %v", err)
	}

	var rows int
	if err := db.QueryRow(`SELECT count(*) FROM "mine"`).Scan(&rows); err != nil {
		t.Fatalf("the named ledger is readable: %v", err)
	}
	if rows != 5 {
		t.Fatalf("the named ledger holds %d rows, want 5", rows)
	}
}
