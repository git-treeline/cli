package cmd

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/git-treeline/cli/internal/registry"
	"github.com/git-treeline/cli/internal/runtimeowner"
	"github.com/google/uuid"
)

func TestRuntimeStartRegistersBeforeLaunchAndReplacesInterruptedHandoff(t *testing.T) {
	e, intent := releaseExecutorFixture(t)
	dir, err := os.MkdirTemp("/tmp", "gtl-runtime-start-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	store := runtimeowner.New(filepath.Join(dir, "outcomes.json"))
	ctx := context.Background()
	locks, err := registry.AcquireLifecycleLocks(ctx, []string{intent.Target.Path})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := locks.Close(); err != nil {
			t.Error(err)
		}
	}()
	h, err := prepareRuntimeStart(ctx, e.Registry, locks, store, intent.Target, nil, 12345, intent.DatabaseConfigRevision)
	if err != nil {
		t.Fatal(err)
	}
	allocation, err := e.Registry.FindForRelease(intent.Target.Path)
	if err != nil {
		t.Fatal(err)
	}
	binding, err := registry.AllocationRuntimeBinding(allocation)
	if err != nil || binding.Generation != h.Binding.Generation {
		t.Fatal(binding, err)
	}
	if record, err := store.Query(ctx, h.Binding); err != nil || record.State != runtimeowner.Prepared {
		t.Fatal(record, err)
	}
	living, err := runtimeowner.ObserveOwner(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	dead := living
	dead.BootID = uuid.NewString()
	for _, left := range []string{"prepared", "dead", "living", "uncertain", "completed", "lost"} {
		t.Run(left, func(t *testing.T) {
			operation := uuid.NewString()
			owner := dead
			if left == "living" {
				owner = living
			}
			if left != "prepared" {
				if _, err := store.RegisterOwner(ctx, h.Binding, owner); err != nil {
					t.Fatal(err)
				}
			}
			switch left {
			case "uncertain":
				if _, err := store.MarkUncertain(ctx, h.Binding, &owner, "", "child_failed"); err != nil {
					t.Fatal(err)
				}
			case "completed":
				if _, _, err := store.BeginStop(ctx, h.Binding, owner, operation); err != nil {
					t.Fatal(err)
				}
				if _, err := store.Complete(ctx, h.Binding, owner, operation); err != nil {
					t.Fatal(err)
				}
			case "lost":
				if err := os.Remove(store.Path); err != nil {
					t.Fatal(err)
				}
			}
			next, err := prepareRuntimeStart(ctx, e.Registry, locks, store, intent.Target, nil, 12345, intent.DatabaseConfigRevision)
			if left == "living" {
				if err == nil {
					t.Fatal("started beside a living supervisor")
				}
				record, err := store.Query(ctx, h.Binding)
				if err != nil || record.State != runtimeowner.Owned {
					t.Fatal("refusal changed the record", record, err)
				}
				// Let the next case begin with an unfinished record of its own.
				if err := os.Remove(store.Path); err != nil {
					t.Fatal(err)
				}
				next, err = prepareRuntimeStart(ctx, e.Registry, locks, store, intent.Target, nil, 12345, intent.DatabaseConfigRevision)
				if err != nil {
					t.Fatal(err)
				}
			} else if err != nil || next.Binding.Generation == h.Binding.Generation {
				t.Fatal(next, err)
			}
			if _, err := store.Get(ctx, h.Binding.Generation); !errors.Is(err, runtimeowner.ErrUnknown) {
				t.Fatal("replaced record was kept", err)
			}
			h = next
		})
	}
}

func TestRuntimeStartNamesWhatHoldsThePort(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	err = requirePortFree(port)
	if err == nil || !strings.Contains(err.Error(), strconv.Itoa(port)) {
		t.Fatal("occupied port accepted", err)
	}
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	if err := requirePortFree(port); err != nil {
		t.Fatal(err)
	}
	if err := requirePortFree(0); err != nil {
		t.Fatal(err)
	}
}

func TestRuntimeStartRefusesChangedConfigAndUnknownLegacyOwnership(t *testing.T) {
	for _, kind := range []string{"changed config", "legacy", "missing lock"} {
		t.Run(kind, func(t *testing.T) {
			e, intent := releaseExecutorFixture(t)
			dir, err := os.MkdirTemp("/tmp", "gtl-runtime-start-refusal-")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(dir) })
			store := runtimeowner.New(filepath.Join(dir, "outcomes.json"))
			ctx := context.Background()
			locks, err := registry.AcquireLifecycleLocks(ctx, []string{intent.Target.Path})
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := locks.Close(); err != nil {
					t.Error(err)
				}
			}()
			switch kind {
			case "changed config":
				if err := os.WriteFile(filepath.Join(intent.Target.Path, ".treeline.yml"), []byte("project: changed\n"), 0600); err != nil {
					t.Fatal(err)
				}
			case "legacy":
				if _, err := e.Registry.Release(intent.Target.Path); err != nil {
					t.Fatal(err)
				}
				if err := e.Registry.Allocate(registry.Allocation{"worktree": intent.Target.Path}); err != nil {
					t.Fatal(err)
				}
			case "missing lock":
				_ = locks.Close()
			}
			if _, err := prepareRuntimeStart(ctx, e.Registry, locks, store, intent.Target, nil, 12345, intent.DatabaseConfigRevision); err == nil {
				t.Fatal("uncertain start accepted")
			}
		})
	}
}
