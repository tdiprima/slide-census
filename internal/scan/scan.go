// Package scan walks storage roots, identifies whole-slide images, extracts
// their metadata and SHA-256 checksums, and records them in the store.
package scan

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"slidecensus/internal/human"
	"slidecensus/internal/store"
	"slidecensus/internal/wsi"
)

// DefaultExtensions are the file extensions considered slides.
var DefaultExtensions = []string{"svs", "ndpi", "tif", "tiff", "dcm"}

// DefaultExcludes skip snapshot directories (which would double-count every
// slide), OS metadata and macOS AppleDouble files ("._slide.svs").
var DefaultExcludes = []string{".snapshot", ".snapshots", ".zfs", "@eaDir", "$RECYCLE.BIN", ".Trash*", "._*", ".DS_Store"}

type Options struct {
	Roots         []string
	Workers       int
	Extensions    []string
	SniffAll      bool     // also inspect files with other or no extension (e.g. extensionless DICOM)
	Excludes      []string // glob patterns matched against base names
	Rehash        bool     // re-hash files even if size and mtime are unchanged
	ProgressEvery time.Duration
	Log           *log.Logger
}

type Stats struct {
	Candidates  int64 // files considered
	Unchanged   int64 // skipped: same size+mtime as last scan
	Hashed      int64
	BytesHashed int64
	NotSlides   int64 // inspected but not a slide format
	Warnings    int64
	Errors      int64
	Missing     int64 // previously inventoried files not found this time
	Unreadable  int64 // directories or entries the walk could not read
}

func (s *Stats) String() string {
	return fmt.Sprintf("candidates=%d hashed=%d (%s) unchanged=%d not-slides=%d warnings=%d errors=%d missing=%d unreadable=%d",
		atomic.LoadInt64(&s.Candidates), atomic.LoadInt64(&s.Hashed), human.Bytes(atomic.LoadInt64(&s.BytesHashed)),
		atomic.LoadInt64(&s.Unchanged), atomic.LoadInt64(&s.NotSlides), atomic.LoadInt64(&s.Warnings),
		atomic.LoadInt64(&s.Errors), atomic.LoadInt64(&s.Missing), atomic.LoadInt64(&s.Unreadable))
}

type job struct {
	path    string
	size    int64
	mtimeNs int64
	byExt   bool
}

// Run scans all roots and records results in st.
func Run(ctx context.Context, st *store.Store, opt Options) (*Stats, error) {
	if opt.Workers < 1 {
		opt.Workers = 4
	}
	if opt.Log == nil {
		opt.Log = log.New(io.Discard, "", 0)
	}
	exts := map[string]bool{}
	for _, e := range opt.Extensions {
		exts["."+strings.ToLower(strings.TrimPrefix(strings.TrimSpace(e), "."))] = true
	}
	roots := make([]string, 0, len(opt.Roots))
	for _, r := range opt.Roots {
		abs, err := filepath.Abs(r)
		if err != nil {
			return nil, err
		}
		if _, err := os.Stat(abs); err != nil {
			return nil, fmt.Errorf("root %s: %w", r, err)
		}
		roots = append(roots, filepath.Clean(abs))
	}

	scanID, err := st.StartScan(roots)
	if err != nil {
		return nil, err
	}
	w := st.NewWriter(scanID)
	stats := &Stats{}
	jobs := make(chan job, opt.Workers*4)

	done := make(chan struct{})
	if opt.ProgressEvery > 0 {
		go func() {
			t := time.NewTicker(opt.ProgressEvery)
			defer t.Stop()
			for {
				select {
				case <-done:
					return
				case <-t.C:
					opt.Log.Printf("scan progress: %s", stats)
				}
			}
		}()
	}

	var wg sync.WaitGroup
	var firstErr atomic.Value
	for i := 0; i < opt.Workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			buf := make([]byte, 4<<20)
			for j := range jobs {
				if err := processFile(ctx, st, w, j, opt, stats, buf); err != nil {
					firstErr.CompareAndSwap(nil, err)
				}
			}
		}()
	}

	unreadable, walkErr := walk(ctx, roots, exts, opt, stats, jobs)
	close(jobs)
	wg.Wait()
	close(done)

	if err := w.Flush(); err != nil {
		return stats, err
	}
	if e, _ := firstErr.Load().(error); e != nil {
		return stats, e
	}
	if walkErr != nil {
		return stats, walkErr // interrupted: do not mark unseen files missing
	}
	if err := ctx.Err(); err != nil {
		return stats, err // cancelled after the walk: workers skipped queued files
	}
	if len(unreadable) > 0 {
		opt.Log.Printf("warning: %d paths could not be read; inventory under them is kept, not marked missing", len(unreadable))
	}
	missing, err := st.FinishScan(scanID, roots, unreadable, gone)
	stats.Missing = missing
	return stats, err
}

// gone reports whether an inventoried file the walk did not see is really
// absent. A file still there was only outside this scan's scope (--ext,
// excludes); a stat error other than not-exist means we cannot tell, so keep it.
func gone(path string) bool {
	fi, err := os.Lstat(path)
	if err != nil {
		return errors.Is(err, fs.ErrNotExist)
	}
	return !fi.Mode().IsRegular()
}

func excluded(name string, patterns []string) bool {
	for _, p := range patterns {
		if ok, _ := filepath.Match(p, name); ok {
			return true
		}
	}
	return false
}

// walk feeds candidate files to jobs and returns the paths it could not read,
// so missing-file reconciliation can skip them.
func walk(ctx context.Context, roots []string, exts map[string]bool, opt Options, stats *Stats, jobs chan<- job) ([]string, error) {
	var unreadable []string
	for _, root := range roots {
		err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			if err != nil {
				opt.Log.Printf("warning: %s: %v", p, err)
				atomic.AddInt64(&stats.Unreadable, 1)
				unreadable = append(unreadable, p)
				if d != nil && d.IsDir() && p != root {
					return fs.SkipDir
				}
				return nil
			}
			if p != root && excluded(d.Name(), opt.Excludes) {
				if d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			if !d.Type().IsRegular() { // directories, symlinks (not followed), devices
				return nil
			}
			byExt := exts[strings.ToLower(filepath.Ext(p))]
			if !byExt && !opt.SniffAll {
				return nil
			}
			fi, err := d.Info()
			if err != nil {
				opt.Log.Printf("warning: %s: %v", p, err)
				atomic.AddInt64(&stats.Unreadable, 1)
				unreadable = append(unreadable, p)
				return nil
			}
			atomic.AddInt64(&stats.Candidates, 1)
			select {
			case jobs <- job{path: p, size: fi.Size(), mtimeNs: fi.ModTime().UnixNano(), byExt: byExt}:
			case <-ctx.Done():
				return ctx.Err()
			}
			return nil
		})
		if err != nil {
			return unreadable, err
		}
	}
	return unreadable, nil
}

func processFile(ctx context.Context, st *store.Store, w *store.Writer, j job, opt Options, stats *Stats, buf []byte) error {
	if ctx.Err() != nil {
		return nil
	}
	if !opt.Rehash {
		prior, ok, err := st.Lookup(ctx, j.path)
		if err != nil {
			return err
		}
		if ok && !prior.HadError && prior.SHA256 != "" && prior.Size == j.size && prior.MtimeNs == j.mtimeNs {
			atomic.AddInt64(&stats.Unchanged, 1)
			return w.Touch(j.path)
		}
	}

	rec := store.FileRecord{Path: j.path, Size: j.size, MtimeNs: j.mtimeNs}
	f, err := os.Open(j.path)
	if err != nil {
		atomic.AddInt64(&stats.Errors, 1)
		rec.Error = err.Error()
		opt.Log.Printf("error: %s: %v", j.path, err)
		return w.Put(rec)
	}
	defer f.Close()

	info, err := wsi.InspectFile(f, j.size)
	switch {
	case errors.Is(err, wsi.ErrNotWSI):
		atomic.AddInt64(&stats.NotSlides, 1)
		return nil
	case err != nil:
		// Unparseable header in a slide-named file: still inventory, hash and push it.
		atomic.AddInt64(&stats.Warnings, 1)
		rec.Format = "unknown" + strings.ToLower(filepath.Ext(j.path))
		rec.Warning = "metadata: " + err.Error()
		opt.Log.Printf("warning: %s: %v", j.path, err)
	default:
		applyInfo(&rec, info)
	}

	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return recordReadError(w, &rec, stats, opt, err)
	}
	h := sha256.New()
	n, err := io.CopyBuffer(h, readerOnly{f, ctx}, buf)
	atomic.AddInt64(&stats.BytesHashed, n)
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return recordReadError(w, &rec, stats, opt, err)
	}
	if n != j.size {
		return recordReadError(w, &rec, stats, opt, fmt.Errorf("file changed while hashing (read %d of %d bytes)", n, j.size))
	}
	rec.SHA256 = hex.EncodeToString(h.Sum(nil))
	atomic.AddInt64(&stats.Hashed, 1)
	return w.Put(rec)
}

func recordReadError(w *store.Writer, rec *store.FileRecord, stats *Stats, opt Options, err error) error {
	atomic.AddInt64(&stats.Errors, 1)
	rec.Error = err.Error()
	opt.Log.Printf("error: %s: %v", rec.Path, err)
	return w.Put(*rec)
}

// readerOnly hides os.File's WriteTo/ReadFrom so CopyBuffer uses our large
// buffer, and stops promptly on cancellation.
type readerOnly struct {
	f   *os.File
	ctx context.Context
}

func (r readerOnly) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.f.Read(p)
}

func applyInfo(rec *store.FileRecord, i *wsi.Info) {
	rec.Format, rec.Vendor, rec.ScannerModel, rec.ScannerSerial = i.Format, i.Vendor, i.ScannerModel, i.ScannerSerial
	rec.Software, rec.Width, rec.Height, rec.Levels = i.Software, i.Width, i.Height, i.Levels
	rec.MPPX, rec.MPPY, rec.Magnification, rec.MagEstimated = i.MPPX, i.MPPY, i.Magnification, i.MagEstimated
	rec.Compression, rec.Tiled, rec.AcquiredAt = i.Compression, i.Tiled, i.AcquiredAt
	rec.StudyUID, rec.SeriesUID, rec.Extra = i.StudyUID, i.SeriesUID, i.Extra
}
