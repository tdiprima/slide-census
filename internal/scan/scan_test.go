package scan

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"slidecensus/internal/store"
)

// A directory the walk cannot read must not cause the slides recorded under it
// to be marked missing; slides that are really gone still must be.
func TestUnreadableDirKeepsInventory(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	ctx := context.Background()
	root := t.TempDir()
	locked := filepath.Join(root, "locked")
	if err := os.Mkdir(locked, 0o755); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(filepath.Join(t.TempDir(), "inv.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Seed the inventory as if an earlier scan had seen both files.
	id, err := st.StartScan([]string{root})
	if err != nil {
		t.Fatal(err)
	}
	w := st.NewWriter(id)
	hidden, gone := filepath.Join(locked, "a.svs"), filepath.Join(root, "gone.svs")
	for _, p := range []string{hidden, gone} {
		if err := w.Put(store.FileRecord{Path: p, Size: 1, SHA256: "x"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(locked, 0o755)

	stats, err := Run(ctx, st, Options{Roots: []string{root}, Extensions: DefaultExtensions})
	if err != nil {
		t.Fatal(err)
	}
	if stats.Unreadable != 1 || stats.Missing != 1 {
		t.Fatalf("unreadable=%d missing=%d, want 1 and 1", stats.Unreadable, stats.Missing)
	}
	missing := map[string]bool{}
	if err := st.Rows(ctx, true, store.Dest{}, func(r store.Row) error { missing[r.Path] = r.Missing; return nil }); err != nil {
		t.Fatal(err)
	}
	if missing[hidden] {
		t.Error("slide under unreadable directory was marked missing")
	}
	if !missing[gone] {
		t.Error("deleted slide was not marked missing")
	}
}

// A narrower rescan (--ext, excludes) must not mark files outside its scope
// missing; files really deleted still must be.
func TestNarrowScanKeepsOutOfScopeFiles(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	tif, snap, del := filepath.Join(root, "a.tif"), filepath.Join(root, "old", "b.svs"), filepath.Join(root, "gone.tif")
	for _, p := range []string{tif, snap, del} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("II*\x00"+p), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "inv.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := Run(ctx, st, Options{Roots: []string{root}, Extensions: DefaultExtensions}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(del); err != nil {
		t.Fatal(err)
	}

	stats, err := Run(ctx, st, Options{Roots: []string{root}, Extensions: []string{"svs"}, Excludes: []string{"old"}})
	if err != nil {
		t.Fatal(err)
	}
	if stats.Missing != 1 {
		t.Fatalf("missing=%d, want 1", stats.Missing)
	}
	missing := map[string]bool{}
	if err := st.Rows(ctx, true, store.Dest{}, func(r store.Row) error { missing[r.Path] = r.Missing; return nil }); err != nil {
		t.Fatal(err)
	}
	if missing[tif] || missing[snap] {
		t.Errorf("out-of-scope file marked missing: %v", missing)
	}
	if !missing[del] {
		t.Error("deleted file was not marked missing")
	}
}
