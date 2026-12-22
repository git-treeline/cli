package database

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestDropIdle_DropsWithoutForceWhenIdle(t *testing.T) {
	pg, calls := testPg(t, "0\n", "")
	if err := pg.DropIdle("app_feat_test-3"); err != nil {
		t.Fatalf("DropIdle: %v", err)
	}
	last := (*calls)[len(*calls)-1]
	if last.name != "dropdb" || !slices.Equal(last.args, []string{"--if-exists", "--", "app_feat_test-3"}) {
		t.Fatalf("drop call = %v", last)
	}
	for _, c := range *calls {
		joined := strings.Join(c.args, " ")
		if strings.Contains(joined, "--force") || strings.Contains(joined, "pg_terminate_backend") {
			t.Fatalf("DropIdle must never force: %v", c)
		}
	}
}

func TestDropIdle_SkipsDatabaseWithConnections(t *testing.T) {
	pg, calls := testPg(t, "2\n", "")
	err := pg.DropIdle("app_feat_test_0")
	if !errors.Is(err, ErrDatabaseInUse) {
		t.Fatalf("err = %v, want ErrDatabaseInUse", err)
	}
	for _, c := range *calls {
		if c.name == "dropdb" {
			t.Fatalf("dropdb ran for a connected database: %v", c)
		}
	}
}

func TestDropIdle_RefusesUnsafeNames(t *testing.T) {
	pg, calls := testPg(t, "0\n", "")
	for _, name := range []string{"", "x'; DROP", "postgres", "template1", "1abc", "a b"} {
		if err := pg.DropIdle(name); err == nil {
			t.Errorf("DropIdle(%q) accepted", name)
		}
	}
	if len(*calls) != 0 {
		t.Fatalf("unsafe names reached the server: %v", *calls)
	}
}

func TestParseDatabaseSizes(t *testing.T) {
	got := parseDatabaseSizes("a|100\nb_test-1|2048\n\nbad\nc|x\n")
	if got["a"] != 100 || got["b_test-1"] != 2048 || len(got) != 2 {
		t.Fatalf("sizes = %v", got)
	}
}
