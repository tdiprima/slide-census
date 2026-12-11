// Package report writes the inventory as CSV, JSON Lines, a duplicates list
// and a Markdown summary.
package report

import (
	"bufio"
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"slidecensus/internal/human"
	"slidecensus/internal/store"
)

type Options struct {
	OutDir         string
	IncludeMissing bool
	Dest           store.Dest // URLs and upload status are for this destination; zero = any
}

// Files written by Write, relative to OutDir.
const (
	InventoryCSV   = "inventory.csv"
	InventoryJSONL = "inventory.jsonl"
	DuplicatesCSV  = "duplicates.csv"
	SummaryMD      = "summary.md"
)

var header = []string{
	"path", "size_bytes", "mtime", "sha256", "format", "vendor", "scanner_model", "scanner_serial", "software",
	"width", "height", "levels", "mpp_x", "mpp_y", "magnification", "magnification_estimated", "compression",
	"tiled", "acquired_at", "dicom_study_uid", "dicom_series_uid", "duplicate_count", "url", "upload_error",
	"warning", "error", "missing",
}

type jsonRow struct {
	Path                   string            `json:"path"`
	SizeBytes              int64             `json:"size_bytes"`
	Mtime                  time.Time         `json:"mtime"`
	SHA256                 string            `json:"sha256,omitempty"`
	Format                 string            `json:"format,omitempty"`
	Vendor                 string            `json:"vendor,omitempty"`
	ScannerModel           string            `json:"scanner_model,omitempty"`
	ScannerSerial          string            `json:"scanner_serial,omitempty"`
	Software               string            `json:"software,omitempty"`
	Width                  int64             `json:"width,omitempty"`
	Height                 int64             `json:"height,omitempty"`
	Levels                 int               `json:"levels,omitempty"`
	MPPX                   float64           `json:"mpp_x,omitempty"`
	MPPY                   float64           `json:"mpp_y,omitempty"`
	Magnification          float64           `json:"magnification,omitempty"`
	MagnificationEstimated bool              `json:"magnification_estimated,omitempty"`
	Compression            string            `json:"compression,omitempty"`
	Tiled                  bool              `json:"tiled,omitempty"`
	AcquiredAt             string            `json:"acquired_at,omitempty"`
	DicomStudyUID          string            `json:"dicom_study_uid,omitempty"`
	DicomSeriesUID         string            `json:"dicom_series_uid,omitempty"`
	DuplicateCount         int               `json:"duplicate_count,omitempty"`
	URL                    string            `json:"url,omitempty"`
	UploadError            string            `json:"upload_error,omitempty"`
	Warning                string            `json:"warning,omitempty"`
	Error                  string            `json:"error,omitempty"`
	Missing                bool              `json:"missing,omitempty"`
	Extra                  map[string]string `json:"extra,omitempty"`
}

func ftoa(v float64) string {
	if v == 0 {
		return ""
	}
	return strconv.FormatFloat(v, 'f', -1, 64)
}

func itoa(v int64) string {
	if v == 0 {
		return ""
	}
	return strconv.FormatInt(v, 10)
}

func btoa(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

// Write generates all report files and returns their paths.
func Write(ctx context.Context, st *store.Store, opt Options) ([]string, error) {
	if err := os.MkdirAll(opt.OutDir, 0o755); err != nil {
		return nil, err
	}
	var written []string
	steps := []struct {
		name string
		fn   func(context.Context, *store.Store, Options, *bufio.Writer) error
	}{
		{InventoryCSV, writeCSV},
		{InventoryJSONL, writeJSONL},
		{DuplicatesCSV, writeDuplicates},
		{SummaryMD, writeSummary},
	}
	for _, s := range steps {
		p := filepath.Join(opt.OutDir, s.name)
		if err := writeAtomic(p, func(w *bufio.Writer) error { return s.fn(ctx, st, opt, w) }); err != nil {
			return written, fmt.Errorf("%s: %w", s.name, err)
		}
		written = append(written, p)
	}
	return written, nil
}

func writeAtomic(path string, fn func(*bufio.Writer) error) error {
	tmp := path + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	bw := bufio.NewWriterSize(f, 1<<20)
	if err := fn(bw); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := bw.Flush(); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}

func writeCSV(ctx context.Context, st *store.Store, opt Options, w *bufio.Writer) error {
	cw := csv.NewWriter(w)
	if err := cw.Write(header); err != nil {
		return err
	}
	err := st.Rows(ctx, opt.IncludeMissing, opt.Dest, func(r store.Row) error {
		return cw.Write([]string{
			r.Path, strconv.FormatInt(r.Size, 10), r.Mtime.Format(time.RFC3339), r.SHA256, r.Format, r.Vendor,
			r.ScannerModel, r.ScannerSerial, r.Software, itoa(r.Width), itoa(r.Height), itoa(int64(r.Levels)),
			ftoa(r.MPPX), ftoa(r.MPPY), ftoa(r.Magnification), btoa(r.MagEstimated), r.Compression, btoa(r.Tiled),
			r.AcquiredAt, r.StudyUID, r.SeriesUID, itoa(int64(r.DupCount)), r.URL, r.UploadError, r.Warning,
			r.Error, btoa(r.Missing),
		})
	})
	if err != nil {
		return err
	}
	cw.Flush()
	return cw.Error()
}

func writeJSONL(ctx context.Context, st *store.Store, opt Options, w *bufio.Writer) error {
	enc := json.NewEncoder(w)
	return st.Rows(ctx, opt.IncludeMissing, opt.Dest, func(r store.Row) error {
		return enc.Encode(jsonRow{
			Path: r.Path, SizeBytes: r.Size, Mtime: r.Mtime, SHA256: r.SHA256, Format: r.Format, Vendor: r.Vendor,
			ScannerModel: r.ScannerModel, ScannerSerial: r.ScannerSerial, Software: r.Software, Width: r.Width,
			Height: r.Height, Levels: r.Levels, MPPX: r.MPPX, MPPY: r.MPPY, Magnification: r.Magnification,
			MagnificationEstimated: r.MagEstimated, Compression: r.Compression, Tiled: r.Tiled,
			AcquiredAt: r.AcquiredAt, DicomStudyUID: r.StudyUID, DicomSeriesUID: r.SeriesUID,
			DuplicateCount: r.DupCount, URL: r.URL, UploadError: r.UploadError, Warning: r.Warning,
			Error: r.Error, Missing: r.Missing, Extra: r.Extra,
		})
	})
}

func writeDuplicates(ctx context.Context, st *store.Store, _ Options, w *bufio.Writer) error {
	groups, err := st.Duplicates(ctx)
	if err != nil {
		return err
	}
	cw := csv.NewWriter(w)
	if err := cw.Write([]string{"sha256", "size_bytes", "copies", "reclaimable_bytes", "path"}); err != nil {
		return err
	}
	for _, g := range groups {
		for _, p := range g.Paths {
			if err := cw.Write([]string{g.SHA256, strconv.FormatInt(g.Size, 10), strconv.Itoa(len(g.Paths)),
				strconv.FormatInt(g.Size*int64(len(g.Paths)-1), 10), p}); err != nil {
				return err
			}
		}
	}
	cw.Flush()
	return cw.Error()
}

func writeSummary(ctx context.Context, st *store.Store, opt Options, w *bufio.Writer) error {
	t, err := st.Totals(ctx, opt.Dest)
	if err != nil {
		return err
	}
	groups, err := st.Duplicates(ctx)
	if err != nil {
		return err
	}
	var dupFiles, dupBytes int64
	for _, g := range groups {
		dupFiles += int64(len(g.Paths) - 1)
		dupBytes += g.Size * int64(len(g.Paths)-1)
	}

	fmt.Fprintf(w, "# Whole-slide image inventory\n\nGenerated %s\n\n", time.Now().Format("2006-01-02 15:04 MST"))
	switch {
	case opt.Dest.Bucket == "":
		fmt.Fprintf(w, "Upload status: any destination\n\n")
	case opt.Dest.Endpoint == "":
		fmt.Fprintf(w, "Upload status: bucket `%s` on AWS S3\n\n", opt.Dest.Bucket)
	default:
		fmt.Fprintf(w, "Upload status: bucket `%s` at %s\n\n", opt.Dest.Bucket, opt.Dest.Endpoint)
	}
	fmt.Fprintf(w, "| | Files | Size |\n|---|---:|---:|\n")
	fmt.Fprintf(w, "| Total on storage | %d | %s |\n", t.Files, human.Bytes(t.Bytes))
	fmt.Fprintf(w, "| Unique content (by SHA-256) | %d | %s |\n", t.UniqueFiles, human.Bytes(t.UniqueBytes))
	fmt.Fprintf(w, "| Redundant duplicate copies | %d | %s |\n", dupFiles, human.Bytes(dupBytes))
	fmt.Fprintf(w, "| Uploaded (unique) | %d | |\n", t.UploadedUnique)
	fmt.Fprintf(w, "| Upload errors | %d | |\n", t.UploadErrors)
	fmt.Fprintf(w, "| Read errors (not hashed) | %d | |\n", t.Errors)
	fmt.Fprintf(w, "| Metadata warnings | %d | |\n", t.Warnings)
	fmt.Fprintf(w, "| Previously seen, now missing | %d | |\n\n", t.Missing)

	for _, sec := range []struct{ title, by string }{
		{"By format", "format"}, {"By scanner", "scanner"}, {"By magnification", "magnification"},
	} {
		counts, err := st.GroupCounts(ctx, sec.by)
		if err != nil {
			return err
		}
		fmt.Fprintf(w, "## %s\n\n| %s | Files | Size |\n|---|---:|---:|\n", sec.title, strings.TrimPrefix(sec.title, "By "))
		for _, c := range counts {
			fmt.Fprintf(w, "| %s | %d | %s |\n", strings.ReplaceAll(c.Label, "|", `\|`), c.Files, human.Bytes(c.Bytes))
		}
		fmt.Fprintln(w)
	}

	if len(groups) > 0 {
		fmt.Fprintf(w, "## Largest duplicate groups\n\n| SHA-256 | Size | Copies | Example path |\n|---|---:|---:|---|\n")
		for i, g := range groups {
			if i == 20 {
				fmt.Fprintf(w, "\n%d more groups in %s.\n", len(groups)-20, DuplicatesCSV)
				break
			}
			fmt.Fprintf(w, "| `%s…` | %s | %d | %s |\n", g.SHA256[:12], human.Bytes(g.Size), len(g.Paths), g.Paths[0])
		}
		fmt.Fprintln(w)
	}
	return nil
}
