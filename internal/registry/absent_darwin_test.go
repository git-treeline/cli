package registry

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// A real disk image, mounted inside the test's own folder.
func TestPruneKeepsWorktreeOnAnUnmountedDiskImage(t *testing.T) {
	r, dir := absentRegistry(t)
	image, volume := filepath.Join(dir, "disk.dmg"), filepath.Join(dir, "volume")
	hdiutil := func(args ...string) error { return exec.Command("/usr/bin/hdiutil", args...).Run() }
	if err := hdiutil("create", "-quiet", "-size", "8m", "-fs", "HFS+", "-volname", "gtl-fixture", image); err != nil {
		t.Skipf("no disk image: %v", err)
	}
	if err := os.Mkdir(volume, 0o700); err != nil {
		t.Fatal(err)
	}
	attach := func() {
		t.Helper()
		if err := hdiutil("attach", "-quiet", "-nobrowse", "-mountpoint", volume, image); err != nil {
			t.Skipf("no disk image: %v", err)
		}
	}
	attach()
	t.Cleanup(func() { _ = hdiutil("detach", "-quiet", "-force", volume) })
	wt := filepath.Join(volume, "wt")
	if err := os.Mkdir(wt, 0o700); err != nil {
		t.Fatal(err)
	}
	absentAllocate(t, r, wt, "b")
	if err := hdiutil("detach", "-quiet", "-force", volume); err != nil {
		t.Fatal(err)
	}
	if count, _, err := r.Prune(); err != nil || count != 0 || len(r.MissingButKept()) != 1 {
		t.Fatalf("pruned %d %v", count, err)
	}
	attach()
	if err := os.Remove(wt); err != nil {
		t.Fatal(err)
	}
	if count, _, err := r.Prune(); err != nil || count != 1 {
		t.Fatalf("pruned %d %v", count, err)
	}
}
