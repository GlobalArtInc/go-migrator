package sqlmig

import (
	"embed"
	"strings"
	"testing"
)

//go:embed testdata/migrations/*.sql
var carried embed.FS

func migrations(t *testing.T) []Migration {
	t.Helper()

	found, err := Embed(carried, "testdata/migrations").All()
	if err != nil {
		t.Fatalf("the migrations are readable: %v", err)
	}

	return found
}

func TestASlugIsReadAsTheClassTypeormWrote(t *testing.T) {
	for slug, class := range map[string]string{
		"init":                        "Init",
		"workspace-member":            "WorkspaceMember",
		"plan-external-price-ids":     "PlanExternalPriceIds",
		"AddEventStore":               "AddEventStore",
		"AlignGuildIdsWithProduction": "AlignGuildIdsWithProduction",
	} {
		if got := classOf(slug); got != class {
			t.Errorf("classOf(%q) = %q, want %q", slug, got, class)
		}
	}
}

func TestThePairsAreReadInOrderOfTheirStamp(t *testing.T) {
	want := []string{
		"Init1000000000000",
		"AddWidgetName1000000000001",
		"WidgetNameIndex1000000000002",
		"Db101000000000003",
		"Db91000000000003",
	}

	found := migrations(t)
	if len(found) != len(want) {
		t.Fatalf("carried %d migrations, want %d", len(found), len(want))
	}
	for i, name := range want {
		if found[i].Name != name {
			t.Errorf("migration %d is %s, want %s", i, found[i].Name, name)
		}
	}
}

func TestOnlyTheFileThatAsksRunsOutsideATransaction(t *testing.T) {
	found := migrations(t)

	for i, migration := range found {
		want := i != 2
		if migration.Transactional() != want {
			t.Errorf("%s transactional = %v, want %v", migration.Name, migration.Transactional(), want)
		}
	}
}

func TestEveryPairCanBeTakenBack(t *testing.T) {
	for _, migration := range migrations(t) {
		if !migration.Reversible() {
			t.Errorf("%s has no down, so a bad release cannot be undone", migration.Name)
		}
	}
}

func TestTheChecksumFollowsTheFileItWasTakenFrom(t *testing.T) {
	found := migrations(t)

	if len(found[0].Checksum()) != 64 {
		t.Errorf("the checksum is %d characters, want 64", len(found[0].Checksum()))
	}
	if found[0].Checksum() == found[1].Checksum() {
		t.Error("two different files hash the same")
	}
}

func TestTheLedgerCarriesTypeormsNameOnlyOnTypeormsTable(t *testing.T) {
	// constraint names are unique across the schema, so two ledgers in one
	// database cannot both be typeorm's
	if !strings.Contains(createLedger("migrations"), "PK_8c82d7f526340ab734260ea46be") {
		t.Error("the default ledger has to look like the one typeorm wrote")
	}
	if strings.Contains(createLedger("migration"), "PK_8c82d7f526340ab734260ea46be") {
		t.Error("a ledger under another name cannot take typeorm's constraint name")
	}
}
