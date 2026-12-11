package push_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/csv"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"slidecensus/internal/push"
	"slidecensus/internal/report"
	"slidecensus/internal/scan"
	"slidecensus/internal/store"
)

// fakeS3 implements just enough of the S3 API (path-style) for single-part
// and multipart uploads.
type fakeS3 struct {
	mu      sync.Mutex
	objects map[string][]byte
	meta    map[string]string // key -> sha256 metadata
	puts    int
	parts   map[int][]byte // the one multipart upload in flight
	mpMeta  string
	aborts  int
}

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	parts := strings.SplitN(strings.TrimPrefix(r.URL.Path, "/"), "/", 2)
	if len(parts) == 1 { // bucket-level
		w.WriteHeader(http.StatusOK)
		return
	}
	key := parts[1]
	q := r.URL.Query()
	switch {
	case r.Method == http.MethodPost && q.Has("uploads"):
		f.parts, f.mpMeta = map[int][]byte{}, r.Header.Get("x-amz-meta-sha256")
		fmt.Fprintf(w, `<InitiateMultipartUploadResult><Bucket>slides</Bucket><Key>%s</Key><UploadId>u1</UploadId></InitiateMultipartUploadResult>`, key)
		return
	case r.Method == http.MethodPut && q.Has("partNumber"):
		n, _ := strconv.Atoi(q.Get("partNumber"))
		f.parts[n], _ = io.ReadAll(r.Body)
		w.Header().Set("ETag", `"p"`)
		return
	case r.Method == http.MethodPost && q.Has("uploadId"):
		var b []byte
		for n := 1; n <= len(f.parts); n++ {
			b = append(b, f.parts[n]...)
		}
		f.objects[key], f.meta[key], f.parts = b, f.mpMeta, nil
		fmt.Fprintf(w, `<CompleteMultipartUploadResult><Key>%s</Key><ETag>"etag"</ETag></CompleteMultipartUploadResult>`, key)
		return
	case r.Method == http.MethodDelete && q.Has("uploadId"):
		f.parts = nil
		f.aborts++
		w.WriteHeader(http.StatusNoContent)
		return
	}
	switch r.Method {
	case http.MethodHead:
		b, ok := f.objects[key]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(b)))
		w.Header().Set("x-amz-meta-sha256", f.meta[key])
		w.Header().Set("ETag", `"etag"`)
		w.WriteHeader(http.StatusOK)
	case http.MethodPut:
		b, _ := io.ReadAll(r.Body)
		f.objects[key] = b
		f.meta[key] = r.Header.Get("x-amz-meta-sha256")
		f.puts++
		w.Header().Set("ETag", `"etag"`)
		w.WriteHeader(http.StatusOK)
	case http.MethodDelete:
		delete(f.objects, key)
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusNotImplemented)
	}
}

// tinySVS builds a one-directory Aperio TIFF.
func tinySVS(serial string) []byte {
	desc := []byte("Aperio Image Library v12.0.15\r\n1000x800 (256x256) JPEG/RGB Q=70|AppMag = 20|MPP = 0.499|ScanScope ID = " + serial + "\x00")
	le := binary.LittleEndian
	b := []byte("II*\x00")
	b = le.AppendUint32(b, 8)
	b = le.AppendUint16(b, 4)
	descOff := uint32(8 + 2 + 4*12 + 4)
	entry := func(tag, typ uint16, count, val uint32) {
		b = le.AppendUint16(b, tag)
		b = le.AppendUint16(b, typ)
		b = le.AppendUint32(b, count)
		b = le.AppendUint32(b, val)
	}
	entry(256, 4, 1, 1000)
	entry(257, 4, 1, 800)
	entry(270, 2, uint32(len(desc)), descOff)
	entry(322, 3, 1, 256)
	b = le.AppendUint32(b, 0)
	return append(b, desc...)
}

func write(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestScanPushReport(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "test")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test")
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(t.TempDir(), "none"))
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(t.TempDir(), "none"))
	ctx := context.Background()

	root := t.TempDir()
	a := tinySVS("SS1")
	write(t, filepath.Join(root, "labA", "case1.svs"), a)
	write(t, filepath.Join(root, "labB", "copy-of-case1.svs"), a) // duplicate
	write(t, filepath.Join(root, "labA", "case2.svs"), tinySVS("SS2"))
	write(t, filepath.Join(root, "labA", "broken.svs"), []byte("II*\x00garbage")) // unparseable header: warn, still push
	write(t, filepath.Join(root, "labA", "notes.txt"), []byte("ignored"))
	write(t, filepath.Join(root, "labA", "._case1.svs"), []byte("appledouble")) // excluded
	write(t, filepath.Join(root, ".snapshot", "hourly", "case1.svs"), a)        // excluded

	st, err := store.Open(filepath.Join(t.TempDir(), "inv.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	so := scan.Options{Roots: []string{root}, Workers: 3, Extensions: scan.DefaultExtensions, Excludes: scan.DefaultExcludes}
	stats, err := scan.Run(ctx, st, so)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Hashed != 4 || stats.Warnings != 1 || stats.Errors != 0 {
		t.Fatalf("scan stats: %s", stats)
	}

	s3 := &fakeS3{objects: map[string][]byte{}, meta: map[string]string{}}
	srv := httptest.NewServer(s3)
	defer srv.Close()
	p, err := push.New(ctx, push.Options{Endpoint: srv.URL, Bucket: "slides", Prefix: "wsi", PathStyle: true, Workers: 2})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Check(ctx); err != nil {
		t.Fatal(err)
	}
	ps, err := p.Run(ctx, st)
	if err != nil {
		t.Fatal(err)
	}
	if ps.Uploaded != 3 || ps.Failed != 0 || s3.puts != 3 { // 4 files, 3 unique
		t.Fatalf("push stats: %s, puts=%d", ps, s3.puts)
	}
	for k, body := range s3.objects {
		if !strings.HasPrefix(k, "wsi/") || !strings.HasSuffix(k, ".svs") {
			t.Errorf("unexpected key %q", k)
		}
		if bytes.Equal(body, a) && !strings.Contains(k, s3.meta[k]) {
			t.Errorf("key %q does not contain its sha256 %q", k, s3.meta[k])
		}
	}

	// Second run: nothing changes, nothing re-hashed, nothing re-uploaded.
	stats2, err := scan.Run(ctx, st, so)
	if err != nil {
		t.Fatal(err)
	}
	if stats2.Hashed != 0 || stats2.Unchanged != 4 {
		t.Fatalf("rescan stats: %s", stats2)
	}
	ps2, err := p.Run(ctx, st)
	if err != nil {
		t.Fatal(err)
	}
	if ps2.Pending != 0 || s3.puts != 3 {
		t.Fatalf("second push: %s puts=%d", ps2, s3.puts)
	}

	// A deleted file is marked missing on the next scan.
	os.Remove(filepath.Join(root, "labA", "case2.svs"))
	stats3, err := scan.Run(ctx, st, so)
	if err != nil {
		t.Fatal(err)
	}
	if stats3.Missing != 1 {
		t.Fatalf("missing = %d", stats3.Missing)
	}

	out := t.TempDir()
	if _, err := report.Write(ctx, st, report.Options{OutDir: out}); err != nil {
		t.Fatal(err)
	}
	f, _ := os.Open(filepath.Join(out, report.InventoryCSV))
	recs, err := csv.NewReader(f).ReadAll()
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 4 { // header + 3 present files
		t.Fatalf("inventory rows = %d", len(recs)-1)
	}
	col := map[string]int{}
	for i, h := range recs[0] {
		col[h] = i
	}
	for _, r := range recs[1:] {
		if r[col["url"]] == "" || !strings.HasPrefix(r[col["url"]], srv.URL+"/slides/wsi/") {
			t.Errorf("%s: url = %q", r[0], r[col["url"]])
		}
		switch filepath.Base(r[0]) {
		case "case1.svs", "copy-of-case1.svs":
			if r[col["duplicate_count"]] != "2" || r[col["format"]] != "aperio-svs" || r[col["magnification"]] != "20" {
				t.Errorf("%s: dup=%s format=%s mag=%s", r[0], r[col["duplicate_count"]], r[col["format"]], r[col["magnification"]])
			}
		case "broken.svs":
			if r[col["warning"]] == "" || r[col["format"]] != "unknown.svs" {
				t.Errorf("broken.svs: warning=%q format=%q", r[col["warning"]], r[col["format"]])
			}
		}
	}
	dups, _ := os.ReadFile(filepath.Join(out, report.DuplicatesCSV))
	if strings.Count(string(dups), "\n") != 3 {
		t.Errorf("duplicates.csv:\n%s", dups)
	}
	summary, _ := os.ReadFile(filepath.Join(out, report.SummaryMD))
	if !strings.Contains(string(summary), "| aperio-svs | 2 |") {
		t.Errorf("summary:\n%s", summary)
	}
}

// A file changed since the scan must never become visible in the bucket, so no
// HEAD (from any machine or database) can adopt it by its sha256 metadata.
func TestChangedContentNeverPublished(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "test")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test")
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(t.TempDir(), "none"))
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(t.TempDir(), "none"))
	t.Setenv("AWS_MAX_ATTEMPTS", "1")
	big := append([]byte("II*\x00"), bytes.Repeat([]byte("slide"), 6<<20/5)...) // > one 5 MiB part: multipart
	bigChanged := bytes.Clone(big)
	bigChanged[len(bigChanged)-1] ^= 1
	for _, tc := range []struct {
		name          string
		before, after []byte
		aborts        int
	}{
		{"single-part", tinySVS("SS1"), tinySVS("SS2"), 0}, // same size, different bytes
		{"multipart", big, bigChanged, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			root := t.TempDir()
			path := filepath.Join(root, "case.svs")
			write(t, path, tc.before)
			st, err := store.Open(filepath.Join(t.TempDir(), "inv.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			if _, err := scan.Run(ctx, st, scan.Options{Roots: []string{root}, Extensions: scan.DefaultExtensions}); err != nil {
				t.Fatal(err)
			}
			write(t, path, tc.after)

			s3 := &fakeS3{objects: map[string][]byte{}, meta: map[string]string{}}
			srv := httptest.NewServer(s3)
			defer srv.Close()
			p, err := push.New(ctx, push.Options{Endpoint: srv.URL, Bucket: "slides", PathStyle: true, Workers: 1, PartSize: 5 << 20})
			if err != nil {
				t.Fatal(err)
			}
			ps, err := p.Run(ctx, st)
			if err != nil {
				t.Fatal(err)
			}
			if ps.Failed != 1 || ps.Uploaded != 0 || len(s3.objects) != 0 || s3.aborts != tc.aborts {
				t.Fatalf("%s objects=%d aborts=%d", ps, len(s3.objects), s3.aborts)
			}
			var url, uerr string
			if err := st.Rows(ctx, false, store.Dest{}, func(r store.Row) error { url, uerr = r.URL, r.UploadError; return nil }); err != nil {
				t.Fatal(err)
			}
			if url != "" {
				t.Errorf("bad object recorded as uploaded: %s", url)
			}
			if !strings.Contains(uerr, "content changed since scan") {
				t.Errorf("mismatch not surfaced: %q", uerr)
			}
		})
	}
}

// Identical content named .tif and .tiff is one object, even when the file the
// push picked as the source is deleted and the other one is picked next time.
func TestSourceRenameDoesNotReupload(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "test")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test")
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(t.TempDir(), "none"))
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(t.TempDir(), "none"))
	ctx := context.Background()

	root := t.TempDir()
	a := tinySVS("SS1")
	write(t, filepath.Join(root, "a.tif"), a)
	write(t, filepath.Join(root, "b.tiff"), a)
	st, err := store.Open(filepath.Join(t.TempDir(), "inv.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	so := scan.Options{Roots: []string{root}, Extensions: scan.DefaultExtensions}

	s3 := &fakeS3{objects: map[string][]byte{}, meta: map[string]string{}}
	srv := httptest.NewServer(s3)
	defer srv.Close()
	p, err := push.New(ctx, push.Options{Endpoint: srv.URL, Bucket: "slides", PathStyle: true, Workers: 1})
	if err != nil {
		t.Fatal(err)
	}
	for i, remove := range []string{"", "a.tif"} {
		if remove != "" {
			os.Remove(filepath.Join(root, remove))
		}
		if _, err := scan.Run(ctx, st, so); err != nil {
			t.Fatal(err)
		}
		ps, err := p.Run(ctx, st)
		if err != nil {
			t.Fatal(err)
		}
		if s3.puts != 1 || ps.Failed != 0 {
			t.Fatalf("run %d: %s puts=%d", i+1, ps, s3.puts)
		}
	}
	for k := range s3.objects {
		if !strings.HasSuffix(k, ".svs") { // extension follows the detected format
			t.Errorf("key %q", k)
		}
	}
}
