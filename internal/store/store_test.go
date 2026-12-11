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

// Upload status is per destination: success at one must not clear another's
// error, and a report for one must not show another's URL.
func TestUploadStatusScopedByDestination(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "inv.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	w := st.NewWriter(0)
	if err := w.Put(FileRecord{Path: "/a.svs", Size: 1, SHA256: "abc"}); err != nil {
		t.Fatal(err)
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	a, b := NewDest("https://a.example/", "slides"), NewDest("https://b.example", "slides")
	if a.Endpoint != "https://a.example" {
		t.Fatalf("endpoint not normalised: %q", a.Endpoint)
	}
	if err := st.RecordUploadError(ctx, "abc", a, "boom"); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordObject(ctx, "abc", 1, b.Endpoint, b.Bucket, "k", "http://b/k", "e"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		dest      Dest
		url, uerr string
		uploaded  int64
	}{
		{a, "", "boom", 0},
		{b, "http://b/k", "", 1},
		{Dest{}, "http://b/k", "boom", 1},
	} {
		var r Row
		if err := st.Rows(ctx, false, tc.dest, func(x Row) error { r = x; return nil }); err != nil {
			t.Fatal(err)
		}
		tot, err := st.Totals(ctx, tc.dest)
		if err != nil {
			t.Fatal(err)
		}
		if r.URL != tc.url || r.UploadError != tc.uerr || tot.UploadedUnique != tc.uploaded {
			t.Errorf("%+v: url=%q err=%q uploaded=%d", tc.dest, r.URL, r.UploadError, tot.UploadedUnique)
		}
	}
}

func TestMigrateLegacyUploadErrors(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "inv.db")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE upload_errors (sha256 TEXT PRIMARY KEY, error TEXT NOT NULL, at TEXT NOT NULL);
		INSERT INTO upload_errors VALUES ('abc','boom','2026-01-01T00:00:00Z');`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if tot, _ := st.Totals(ctx, Dest{}); tot.UploadErrors != 1 {
		t.Fatalf("legacy error lost: %d", tot.UploadErrors)
	}
	// A later success anywhere clears an error whose destination is unknown.
	if err := st.RecordObject(ctx, "abc", 1, "", "slides", "k", "u", "e"); err != nil {
		t.Fatal(err)
	}
	if tot, _ := st.Totals(ctx, Dest{}); tot.UploadErrors != 0 {
		t.Fatalf("legacy error not cleared: %d", tot.UploadErrors)
	}
}
