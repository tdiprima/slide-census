package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
)

func TestObjectsScopedByEndpoint(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "inv.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.RecordObject(ctx, "abc", 1, "https://old.example", "slides", "k", "u", "e"); err != nil {
		t.Fatal(err)
	}
	if ok, _ := st.HasObject(ctx, "https://old.example", "slides", "k", "abc"); !ok {
		t.Fatal("object not found on its own endpoint")
	}
	if ok, _ := st.HasObject(ctx, "https://new.example", "slides", "k", "abc"); ok {
		t.Fatal("same bucket on another endpoint must not count as uploaded")
	}
	// Same bucket/key on a second endpoint is a separate record, not an overwrite.
	if err := st.RecordObject(ctx, "abc", 1, "https://new.example", "slides", "k", "u2", "e"); err != nil {
		t.Fatal(err)
	}
	if ok, _ := st.HasObject(ctx, "https://old.example", "slides", "k", "abc"); !ok {
		t.Fatal("recording on new endpoint clobbered old endpoint's record")
	}
}

func TestMigrateLegacyObjects(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "inv.db")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE objects (bucket TEXT NOT NULL, key TEXT NOT NULL, sha256 TEXT NOT NULL,
		size INTEGER NOT NULL, url TEXT NOT NULL, etag TEXT, uploaded_at TEXT NOT NULL, PRIMARY KEY (bucket, key));
		CREATE INDEX objects_sha256 ON objects(sha256);
		INSERT INTO objects VALUES ('slides','k','abc',1,'http://x/k','e','2026-01-01T00:00:00Z');`); err != nil {
		t.Fatal(err)
	}
	db.Close()

	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if ok, _ := st.HasObject(ctx, "", "slides", "k", "abc"); ok {
		t.Fatal("legacy record must not match any real endpoint")
	}
	if ok, _ := st.HasObject(ctx, LegacyEndpoint, "slides", "k", "abc"); !ok {
		t.Fatal("legacy record lost in migration")
	}
	var url string
	if err := st.db.QueryRow(`SELECT url FROM objects WHERE sha256 = 'abc'`).Scan(&url); err != nil || url != "http://x/k" {
		t.Fatalf("url not preserved: %q %v", url, err)
	}
	st.Close()
	if st, err = Open(path); err != nil { // second open: migration must be a no-op
		t.Fatal(err)
	}
}

// Content recorded under an older extension is found by its extension-less key base.
func TestHasObjectMatchesAnyExtension(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "inv.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.RecordObject(ctx, "abc", 1, "", "b", "p/ab/abc.tif", "u", "e"); err != nil {
		t.Fatal(err)
	}
	for base, want := range map[string]bool{"p/ab/abc": true, "p/ab/ab": false, "q/ab/abc": false} {
		if ok, _ := st.HasObject(ctx, "", "b", base, "abc"); ok != want {
			t.Errorf("HasObject(%q) = %v, want %v", base, ok, want)
		}
	}
}
