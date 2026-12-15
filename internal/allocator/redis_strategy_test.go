package allocator

import (
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/git-treeline/cli/internal/registry"
)

// declareRedisStrategy sets redis.strategy on an already-loaded project
// config, as a `redis:` block in .treeline.yml would.
func declareRedisStrategy(al *Allocator, strategy string) {
	al.ProjectConfig.Data["redis"] = map[string]any{"strategy": strategy}
}

// prefixedWorktree allocates a worktree under the prefixed strategy with
// neither the user nor the project asking for a database: the state of every
// worktree made before its project declared one.
func prefixedWorktree(t *testing.T, al *Allocator, path, name string) *Allocation {
	t.Helper()
	al.PortFree = func(int) bool { return true }
	alloc, err := al.Allocate(path, name, false)
	if err != nil {
		t.Fatal(err)
	}
	if alloc.RedisDB != 0 || alloc.RedisPrefix == "" {
		t.Fatalf("fixture should hold a prefix and no database, got db=%d prefix=%q", alloc.RedisDB, alloc.RedisPrefix)
	}
	return alloc
}

func TestAllocate_ProjectStrategyOverridesUserStrategy(t *testing.T) {
	t.Run("project database over user prefixed", func(t *testing.T) {
		al, _ := redisDBAllocator(t, `,"strategy":"prefixed"`)
		declareRedisStrategy(al, "database")

		alloc, err := al.Allocate("/wt/a", "a", false)
		if err != nil {
			t.Fatal(err)
		}
		if alloc.RedisDB != 1 || alloc.RedisPrefix != "" {
			t.Errorf("expected db 1 and no prefix, got db=%d prefix=%q", alloc.RedisDB, alloc.RedisPrefix)
		}
		if got := al.BuildRedisURL(alloc); got != "redis://localhost:6379/1" {
			t.Errorf("expected the database in the URL, got %s", got)
		}
	})

	t.Run("project prefixed over user database", func(t *testing.T) {
		al, _ := redisDBAllocator(t, `,"strategy":"database"`)
		declareRedisStrategy(al, "prefixed")

		alloc, err := al.Allocate("/wt/a", "a", false)
		if err != nil {
			t.Fatal(err)
		}
		if alloc.RedisDB != 0 || alloc.RedisPrefix != "test:a" {
			t.Errorf("expected prefix test:a and no database, got db=%d prefix=%q", alloc.RedisDB, alloc.RedisPrefix)
		}
	})

	t.Run("no declaration follows the user", func(t *testing.T) {
		al, _ := redisDBAllocator(t, `,"strategy":"database"`)

		alloc, err := al.Allocate("/wt/a", "a", false)
		if err != nil {
			t.Fatal(err)
		}
		if alloc.RedisDB != 1 {
			t.Errorf("expected db 1 from the user strategy, got %d", alloc.RedisDB)
		}
	})
}

// A worktree made before its project declared `database` holds a prefix on the
// shared db0. Reuse keeps what is stored, so without the move the declaration
// would never reach it.
func TestReuse_ProjectDatabaseMovesPrefixedWorktreeOntoItsOwnDatabase(t *testing.T) {
	al, reg := redisDBAllocator(t, `,"strategy":"prefixed"`)
	seedRedisDBs(t, reg, 3)
	first := prefixedWorktree(t, al, "/wt/a", "a")
	if err := reg.SetLink("/wt/a", "api", "main"); err != nil {
		t.Fatal(err)
	}
	stamped := registry.GetString(reg.Find("/wt/a"), "allocated_at")

	declareRedisStrategy(al, "database")
	got, err := al.Allocate("/wt/a", "a", false)
	if err != nil {
		t.Fatal(err)
	}

	if !got.Reused || !got.RedisMoved {
		t.Errorf("expected a reused allocation flagged as moved, got Reused=%v RedisMoved=%v", got.Reused, got.RedisMoved)
	}
	if got.RedisDB != 4 || got.RedisPrefix != "" {
		t.Errorf("expected the lowest free database (4) and no prefix, got db=%d prefix=%q", got.RedisDB, got.RedisPrefix)
	}
	if got.Port != first.Port || len(got.Databases) != len(first.Databases) || got.Databases[0] != first.Databases[0] {
		t.Errorf("the move must keep ports and databases: before %+v, after %+v", first, got)
	}
	if url := al.BuildRedisURL(got); url != "redis://localhost:6379/4" {
		t.Errorf("expected REDIS_URL on db 4, got %s", url)
	}

	entry := reg.Find("/wt/a")
	if db, _ := entry["redis_db"].(float64); db != 4 {
		t.Errorf("registry should hold db 4, got %v", entry["redis_db"])
	}
	if entry["redis_prefix"] != nil {
		t.Errorf("registry should drop the prefix, got %v", entry["redis_prefix"])
	}
	if registry.GetString(entry, "allocated_at") != stamped {
		t.Error("the move must not restamp allocated_at")
	}
	if links := registry.LinksFromAllocation(entry); links["api"] != "main" {
		t.Errorf("the move must keep links, got %v", links)
	}

	again, err := al.Allocate("/wt/a", "a", false)
	if err != nil {
		t.Fatal(err)
	}
	if again.RedisDB != 4 || again.RedisMoved {
		t.Errorf("a second run should keep db 4 and report no move, got db=%d moved=%v", again.RedisDB, again.RedisMoved)
	}
}

// The user strategy is a default for new allocations. A worktree made under
// another default may belong to an app that applies its prefix, and the move
// would empty {redis_prefix} for it, so only the project's own declaration
// moves a worktree that already exists.
func TestReuse_UserDatabaseLeavesAnExistingPrefixedWorktreeAlone(t *testing.T) {
	al, reg := redisDBAllocator(t, `,"strategy":"prefixed"`)
	prefixedWorktree(t, al, "/wt/a", "a")
	before, err := os.ReadFile(reg.Path)
	if err != nil {
		t.Fatal(err)
	}

	database, _ := redisDBAllocator(t, `,"strategy":"database"`)
	al.UserConfig = database.UserConfig
	got, err := al.Allocate("/wt/a", "a", false)
	if err != nil {
		t.Fatal(err)
	}
	if got.RedisDB != 0 || got.RedisPrefix != "test:a" || got.RedisMoved {
		t.Errorf("expected the prefix kept, got db=%d prefix=%q moved=%v", got.RedisDB, got.RedisPrefix, got.RedisMoved)
	}
	after, err := os.ReadFile(reg.Path)
	if err != nil || string(before) != string(after) {
		t.Fatal("the user strategy changed an existing allocation", err)
	}

	// A new worktree does follow the user strategy.
	fresh, err := al.Allocate("/wt/b", "b", false)
	if err != nil {
		t.Fatal(err)
	}
	if fresh.RedisDB != 1 {
		t.Errorf("a new worktree should take db 1 under the user strategy, got %d", fresh.RedisDB)
	}
}

// Two runs can read the same worktree as prefixed. The one that loses the race
// adopts the database the other assigned instead of taking a second one.
func TestReuse_ARunThatLosesTheRaceAdoptsTheAssignedDatabase(t *testing.T) {
	al, reg := redisDBAllocator(t, `,"strategy":"prefixed"`)
	stale := prefixedWorktree(t, al, "/wt/a", "a")
	declareRedisStrategy(al, "database")

	winner, err := al.Allocate("/wt/a", "a", false)
	if err != nil || winner.RedisDB != 1 {
		t.Fatalf("fixture: the first run should move the worktree to db 1, got %+v (%v)", winner, err)
	}

	loser, err := al.requireRedisDatabase(stale, nil)
	if err != nil {
		t.Fatal(err)
	}
	if loser.RedisDB != 1 || loser.RedisPrefix != "" {
		t.Errorf("the second run should adopt db 1, got db=%d prefix=%q", loser.RedisDB, loser.RedisPrefix)
	}
	if used := reg.UsedRedisDbs(); len(used) != 1 {
		t.Errorf("one worktree should hold one database, registry holds %v", used)
	}
}

// Reuse only ever adds isolation: a worktree with its own database keeps it
// when the strategy is `prefixed`, rather than being moved onto the shared db0.
func TestReuse_PrefixedStrategyKeepsAnExistingDatabase(t *testing.T) {
	al, reg := redisDBAllocator(t, `,"strategy":"database"`)
	al.PortFree = func(int) bool { return true }
	if _, err := al.Allocate("/wt/a", "a", false); err != nil {
		t.Fatal(err)
	}

	declareRedisStrategy(al, "prefixed")
	got, err := al.Allocate("/wt/a", "a", false)
	if err != nil {
		t.Fatal(err)
	}
	if got.RedisDB != 1 || got.RedisPrefix != "" || got.RedisMoved {
		t.Errorf("expected db 1 kept, got db=%d prefix=%q moved=%v", got.RedisDB, got.RedisPrefix, got.RedisMoved)
	}
	if db, _ := reg.Find("/wt/a")["redis_db"].(float64); db != 1 {
		t.Errorf("registry should still hold db 1, got %v", reg.Find("/wt/a")["redis_db"])
	}
}

// A main checkout of a project that declares `database` gets its own number
// like any other worktree: two Sidekiq projects whose main checkouts shared
// db0 would still run each other's jobs. Without the declaration it stays on
// db0, also when the user strategy is `database`.
func TestAllocate_MainWorktreeRedisDatabase(t *testing.T) {
	cases := []struct {
		name     string
		user     string
		declared string
		wantDB   int
	}{
		{"project database over user prefixed", "prefixed", "database", 1},
		{"project database over user database", "database", "database", 1},
		{"user database without a declaration", "database", "", 0},
		{"project prefixed over user database", "database", "prefixed", 0},
		{"no declaration, user prefixed", "prefixed", "", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			al, reg := redisDBAllocator(t, `,"strategy":"`+tc.user+`"`)
			if tc.declared != "" {
				declareRedisStrategy(al, tc.declared)
			}
			al.PortFree = func(int) bool { return true }

			got, err := al.Allocate("/wt/main", "main", true)
			if err != nil {
				t.Fatal(err)
			}
			if got.RedisDB != tc.wantDB || got.RedisPrefix != "" || got.RedisMoved {
				t.Errorf("expected db %d, no prefix and no move, got db=%d prefix=%q moved=%v", tc.wantDB, got.RedisDB, got.RedisPrefix, got.RedisMoved)
			}
			db, has := reg.Find("/wt/main")["redis_db"].(float64)
			if tc.wantDB == 0 && has {
				t.Errorf("the registry entry must not hold a database, got %v", db)
			}
			if tc.wantDB > 0 && int(db) != tc.wantDB {
				t.Errorf("the registry entry should hold db %d, got %v", tc.wantDB, db)
			}
		})
	}
}

func TestAllocate_MainWorktreeDryRunAndExhaustedPool(t *testing.T) {
	t.Run("dry run previews the database without writing", func(t *testing.T) {
		al, reg := redisDBAllocator(t, `,"strategy":"prefixed"`)
		seedRedisDBs(t, reg, 2)
		before, err := os.ReadFile(reg.Path)
		if err != nil {
			t.Fatal(err)
		}
		declareRedisStrategy(al, "database")
		al.PortFree = func(int) bool { return true }
		al.DryRun = true

		got, err := al.Allocate("/wt/main", "main", true)
		if err != nil {
			t.Fatal(err)
		}
		if got.RedisDB != 3 {
			t.Errorf("a dry run should preview db 3, got %d", got.RedisDB)
		}
		after, err := os.ReadFile(reg.Path)
		if err != nil || string(before) != string(after) {
			t.Fatal("a dry run changed the registry", err)
		}
	})

	t.Run("a full pool fails loud", func(t *testing.T) {
		al, reg := redisDBAllocator(t, `,"strategy":"prefixed"`)
		seedRedisDBs(t, reg, 15)
		declareRedisStrategy(al, "database")
		al.PortFree = func(int) bool { return true }

		if _, err := al.Allocate("/wt/main", "main", true); err == nil || !strings.Contains(err.Error(), "no free Redis database") {
			t.Fatalf("expected the pool-exhausted error, got %v", err)
		}
		if reg.Find("/wt/main") != nil {
			t.Error("a failed allocation must not write the main worktree's entry")
		}
	})
}

// An existing main checkout takes the same move as any other worktree when
// its project declares `database`, including an entry written before the
// main_worktree flag existed. Without the declaration it keeps db0.
func TestReuse_MainWorktreeRedisDatabase(t *testing.T) {
	cases := []struct {
		name     string
		flagged  bool
		user     string
		declared string
		wantDB   int
	}{
		{"declared, flagged main_worktree", true, "prefixed", "database", 1},
		{"declared, older allocation without the flag", false, "prefixed", "database", 1},
		{"user database without a declaration", true, "database", "", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			al, reg := redisDBAllocator(t, `,"strategy":"prefixed"`)
			al.PortFree = func(int) bool { return true }
			first, err := al.Allocate("/wt/main", "main", true)
			if err != nil {
				t.Fatal(err)
			}
			if !tc.flagged {
				if err := reg.UpdateField("/wt/main", "main_worktree", ""); err != nil {
					t.Fatal(err)
				}
			}

			user, _ := redisDBAllocator(t, `,"strategy":"`+tc.user+`"`)
			al.UserConfig = user.UserConfig
			if tc.declared != "" {
				declareRedisStrategy(al, tc.declared)
			}
			got, err := al.Allocate("/wt/main", "main", true)
			if err != nil {
				t.Fatal(err)
			}
			if !got.Reused || got.Port != first.Port {
				t.Errorf("expected the allocation reused on port %d, got Reused=%v port=%d", first.Port, got.Reused, got.Port)
			}
			if got.RedisDB != tc.wantDB || got.RedisMoved != (tc.wantDB > 0) {
				t.Errorf("expected db %d (moved=%v), got db=%d moved=%v", tc.wantDB, tc.wantDB > 0, got.RedisDB, got.RedisMoved)
			}
			db, has := reg.Find("/wt/main")["redis_db"].(float64)
			if tc.wantDB == 0 && has {
				t.Errorf("the registry entry must not gain a database, got %v", db)
			}
			if tc.wantDB > 0 && int(db) != tc.wantDB {
				t.Errorf("the registry entry should hold db %d, got %v", tc.wantDB, db)
			}
		})
	}
}

func TestReuse_DryRunReportsTheMoveWithoutWriting(t *testing.T) {
	al, reg := redisDBAllocator(t, `,"strategy":"prefixed"`)
	prefixedWorktree(t, al, "/wt/a", "a")
	before, err := os.ReadFile(reg.Path)
	if err != nil {
		t.Fatal(err)
	}

	declareRedisStrategy(al, "database")
	al.DryRun = true
	got, err := al.Allocate("/wt/a", "a", false)
	if err != nil {
		t.Fatal(err)
	}
	if got.RedisDB != 1 || !got.RedisMoved {
		t.Errorf("a dry run should preview the move to db 1, got db=%d moved=%v", got.RedisDB, got.RedisMoved)
	}
	after, err := os.ReadFile(reg.Path)
	if err != nil || string(before) != string(after) {
		t.Fatal("a dry run changed the registry", err)
	}
}

func TestReuse_ExhaustedPoolFailsLoudAndWritesNothing(t *testing.T) {
	al, reg := redisDBAllocator(t, `,"strategy":"prefixed"`)
	prefixedWorktree(t, al, "/wt/a", "a")
	// Default cap of 16 → slots 1..15. Fill them all.
	seedRedisDBs(t, reg, 15)
	before, err := os.ReadFile(reg.Path)
	if err != nil {
		t.Fatal(err)
	}

	declareRedisStrategy(al, "database")
	_, err = al.Allocate("/wt/a", "a", false)
	if err == nil {
		t.Fatal("expected an exhaustion error, got nil (the worktree would stay on the shared db0 without a word)")
	}
	for _, want := range []string{"redis.databases", "gtl release", ".treeline.yml"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error should mention %q; got: %v", want, err)
		}
	}
	// The user-level way out does not apply to a project that declares its own.
	if strings.Contains(err.Error(), "redis.strategy prefixed") {
		t.Errorf("error should not suggest a user setting the project overrides; got: %v", err)
	}
	after, err := os.ReadFile(reg.Path)
	if err != nil || string(before) != string(after) {
		t.Fatal("a failed move changed the registry", err)
	}
}

// --complete-allocation finishes an enrollment without replacing resources, so
// it refuses the move the way it refuses every other mismatch.
func TestReuseOnly_RefusesTheMove(t *testing.T) {
	al, reg := redisDBAllocator(t, `,"strategy":"prefixed"`)
	prefixedWorktree(t, al, "/wt/a", "a")
	before, err := os.ReadFile(reg.Path)
	if err != nil {
		t.Fatal(err)
	}

	declareRedisStrategy(al, "database")
	al.ReuseOnly = true
	if _, err := al.Allocate("/wt/a", "a", false); err == nil {
		t.Fatal("reuse-only changed the allocation's Redis database")
	}
	after, err := os.ReadFile(reg.Path)
	if err != nil || string(before) != string(after) {
		t.Fatal("reuse-only changed the registry", err)
	}
}

// Two worktrees moving at once must not be handed the same database: the
// choice and the write share one registry lock.
func TestReuse_ConcurrentMovesTakeDistinctDatabases(t *testing.T) {
	al, reg := redisDBAllocator(t, `,"strategy":"prefixed","databases":64`)
	paths := []string{"/wt/a", "/wt/b", "/wt/c", "/wt/d", "/wt/e", "/wt/f"}
	for _, p := range paths {
		prefixedWorktree(t, al, p, p[len("/wt/"):])
	}
	declareRedisStrategy(al, "database")

	var wg sync.WaitGroup
	errs := make([]error, len(paths))
	for i, p := range paths {
		wg.Add(1)
		go func() {
			defer wg.Done()
			mover := New(al.UserConfig, al.ProjectConfig, reg)
			mover.PortFree = func(int) bool { return true }
			_, errs[i] = mover.Allocate(p, p[len("/wt/"):], false)
		}()
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("moving %s: %v", paths[i], err)
		}
	}

	seen := map[int]string{}
	for _, p := range paths {
		db, _ := reg.Find(p)["redis_db"].(float64)
		if db < 1 {
			t.Fatalf("%s was left without a database", p)
		}
		if other, taken := seen[int(db)]; taken {
			t.Fatalf("%s and %s share redis db %d", other, p, int(db))
		}
		seen[int(db)] = p
	}
}
