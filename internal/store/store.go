// Package store keeps the inventory in a SQLite database so scans are
// incremental (unchanged files are not re-hashed) and pushes are resumable.
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite" // pure-Go SQLite driver: no cgo
)

const schema = `
CREATE TABLE IF NOT EXISTS scans (
  id INTEGER PRIMARY KEY,
  started_at TEXT NOT NULL,
  finished_at TEXT,
  roots TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS files (
  path TEXT PRIMARY KEY,
  size INTEGER NOT NULL,
  mtime_ns INTEGER NOT NULL,
  sha256 TEXT,
  format TEXT,
  vendor TEXT,
  scanner_model TEXT,
  scanner_serial TEXT,
  software TEXT,
  width INTEGER,
  height INTEGER,
  levels INTEGER,
  mpp_x REAL,
  mpp_y REAL,
  magnification REAL,
  mag_estimated INTEGER,
  compression TEXT,
  tiled INTEGER,
  acquired_at TEXT,
  study_uid TEXT,
  series_uid TEXT,
  extra TEXT,
  warning TEXT,
  error TEXT,
  hashed_at TEXT,
  last_seen_scan INTEGER,
  missing INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS files_sha256 ON files(sha256);
CREATE TABLE IF NOT EXISTS objects (
  endpoint TEXT NOT NULL,
  bucket TEXT NOT NULL,
  key TEXT NOT NULL,
  sha256 TEXT NOT NULL,
  size INTEGER NOT NULL,
  url TEXT NOT NULL,
  etag TEXT,
  uploaded_at TEXT NOT NULL,
  PRIMARY KEY (endpoint, bucket, key)
);
CREATE INDEX IF NOT EXISTS objects_sha256 ON objects(sha256);
CREATE TABLE IF NOT EXISTS bad_objects (
  endpoint TEXT NOT NULL,
  bucket TEXT NOT NULL,
  key TEXT NOT NULL,
  at TEXT NOT NULL,
  PRIMARY KEY (endpoint, bucket, key)
);
CREATE TABLE IF NOT EXISTS upload_errors (
  sha256 TEXT NOT NULL,
  endpoint TEXT NOT NULL,
  bucket TEXT NOT NULL,
  error TEXT NOT NULL,
  at TEXT NOT NULL,
  PRIMARY KEY (sha256, endpoint, bucket)
);
`

type Store struct {
	db *sql.DB
}

func Open(path string) (*Store, error) {
	dsn := "file:" + path + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(30000)&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(ON)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(8)
	if err := migrate(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("init schema: %w", err)
	}
	return &Store{db: db}, nil
}

// LegacyEndpoint marks objects recorded before uploads were scoped by
// endpoint. It never matches a real endpoint, so those objects are re-checked
// with a HEAD request on the next push instead of being trusted blindly.
const LegacyEndpoint = "legacy"

// migrate creates the schema, upgrades an objects table keyed only by
// (bucket, key) to one keyed by (endpoint, bucket, key), and an upload_errors
// table keyed only by sha256 to one keyed by (sha256, endpoint, bucket).
func migrate(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var hasObjects, hasEndpoint int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'objects'`).Scan(&hasObjects); err != nil {
		return err
	}
	if err := tx.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('objects') WHERE name = 'endpoint'`).Scan(&hasEndpoint); err != nil {
		return err
	}
	legacy := hasObjects > 0 && hasEndpoint == 0
	if legacy {
		if _, err := tx.Exec(`DROP INDEX IF EXISTS objects_sha256; ALTER TABLE objects RENAME TO objects_v1`); err != nil {
			return err
		}
	}
	var hasErrors, errorsHaveEndpoint int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'upload_errors'`).Scan(&hasErrors); err != nil {
		return err
	}
	if err := tx.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('upload_errors') WHERE name = 'endpoint'`).Scan(&errorsHaveEndpoint); err != nil {
		return err
	}
	legacyErrors := hasErrors > 0 && errorsHaveEndpoint == 0
	if legacyErrors {
		if _, err := tx.Exec(`ALTER TABLE upload_errors RENAME TO upload_errors_v1`); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(schema); err != nil {
		return err
	}
	if legacy {
		if _, err := tx.Exec(`INSERT INTO objects(endpoint, bucket, key, sha256, size, url, etag, uploaded_at)
			SELECT ?, bucket, key, sha256, size, url, etag, uploaded_at FROM objects_v1; DROP TABLE objects_v1`, LegacyEndpoint); err != nil {
			return err
		}
	}
	if legacyErrors {
		// The destination of these errors is unknown; any later success clears them.
		if _, err := tx.Exec(`INSERT INTO upload_errors(sha256, endpoint, bucket, error, at)
			SELECT sha256, ?, '', error, at FROM upload_errors_v1; DROP TABLE upload_errors_v1`, LegacyEndpoint); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) Close() error { return s.db.Close() }

// Dest is an upload destination: an S3 endpoint (empty for AWS) and a bucket.
// The zero Dest (no bucket) means every destination.
type Dest struct {
	Endpoint, Bucket string
}

// NewDest normalises endpoint so the same service always gets the same identity.
func NewDest(endpoint, bucket string) Dest {
	return Dest{Endpoint: strings.TrimRight(endpoint, "/"), Bucket: bucket}
}

// destArgs are the arguments for destSQL(alias).
func (d Dest) args() []any { return []any{d.Bucket, d.Endpoint, d.Bucket} }

// destSQL filters table alias t to dest; pass dest.args() for its placeholders.
func destSQL(t string) string {
	return `(? = '' OR (` + t + `.endpoint = ? AND ` + t + `.bucket = ?))`
}

func now() string { return time.Now().UTC().Format(time.RFC3339) }

// FileRecord is one row of the inventory.
type FileRecord struct {
	Path          string
	Size          int64
	MtimeNs       int64
	SHA256        string
	Format        string
	Vendor        string
	ScannerModel  string
	ScannerSerial string
	Software      string
	Width         int64
	Height        int64
	Levels        int
	MPPX          float64
	MPPY          float64
	Magnification float64
	MagEstimated  bool
	Compression   string
	Tiled         bool
	AcquiredAt    string
	StudyUID      string
	SeriesUID     string
	Extra         map[string]string
	Warning       string // metadata could not be fully parsed; file is still hashed and pushed
	Error         string // file could not be read; not hashed, not pushed
}

// Prior is what an earlier scan recorded for a path.
type Prior struct {
	Size, MtimeNs int64
	SHA256        string
	HadError      bool
}

func (s *Store) Lookup(ctx context.Context, path string) (Prior, bool, error) {
	var p Prior
	var sha, errStr sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT size, mtime_ns, sha256, error FROM files WHERE path = ?`, path).
		Scan(&p.Size, &p.MtimeNs, &sha, &errStr)
	if err == sql.ErrNoRows {
		return p, false, nil
	}
	if err != nil {
		return p, false, err
	}
	p.SHA256, p.HadError = sha.String, errStr.Valid && errStr.String != ""
	return p, true, nil
}

func (s *Store) StartScan(roots []string) (int64, error) {
	res, err := s.db.Exec(`INSERT INTO scans(started_at, roots) VALUES(?, ?)`, now(), strings.Join(roots, "\n"))
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// FinishScan marks files under roots that this scan did not see as missing,
// and returns how many were marked. Files at or under an unreadable path are
// left alone: the scan could not see them, which does not mean they are gone.
// So are unseen files for which gone returns false: they were out of this
// scan's scope (extension filter, exclusions), not absent.
func (s *Store) FinishScan(scanID int64, roots, unreadable []string, gone func(path string) bool) (int64, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var unseen []string
	for _, root := range roots {
		prefix := strings.TrimSuffix(root, "/") + "/"
		rows, err := tx.Query(`SELECT path FROM files
			WHERE missing = 0 AND (last_seen_scan IS NULL OR last_seen_scan <> ?)
			AND (path = ? OR substr(path, 1, length(?)) = ?)`, scanID, root, prefix, prefix)
		if err != nil {
			return 0, err
		}
		for rows.Next() {
			var p string
			if err := rows.Scan(&p); err != nil {
				rows.Close()
				return 0, err
			}
			if !under(p, unreadable) && gone(p) {
				unseen = append(unseen, p)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return 0, err
		}
	}
	for _, p := range unseen {
		if _, err := tx.Exec(`UPDATE files SET missing = 1 WHERE path = ?`, p); err != nil {
			return 0, err
		}
	}
	if _, err := tx.Exec(`UPDATE scans SET finished_at = ? WHERE id = ?`, now(), scanID); err != nil {
		return 0, err
	}
	return int64(len(unseen)), tx.Commit()
}

// under reports whether path is one of dirs or inside one of them.
func under(path string, dirs []string) bool {
	for _, d := range dirs {
		if path == d || strings.HasPrefix(path, strings.TrimSuffix(d, "/")+"/") {
			return true
		}
	}
	return false
}

// Writer batches inventory writes into transactions. Safe for concurrent use.
type Writer struct {
	s      *Store
	scanID int64
	mu     sync.Mutex
	puts   []FileRecord
	touch  []string
}

const batchSize = 500

func (s *Store) NewWriter(scanID int64) *Writer { return &Writer{s: s, scanID: scanID} }

func (w *Writer) Put(r FileRecord) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.puts = append(w.puts, r)
	if len(w.puts)+len(w.touch) >= batchSize {
		return w.flushLocked()
	}
	return nil
}

// Touch records that an unchanged file was seen in this scan.
func (w *Writer) Touch(path string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.touch = append(w.touch, path)
	if len(w.puts)+len(w.touch) >= batchSize {
		return w.flushLocked()
	}
	return nil
}

func (w *Writer) Flush() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.flushLocked()
}

const upsertSQL = `INSERT INTO files (path, size, mtime_ns, sha256, format, vendor, scanner_model, scanner_serial,
  software, width, height, levels, mpp_x, mpp_y, magnification, mag_estimated, compression, tiled, acquired_at,
  study_uid, series_uid, extra, warning, error, hashed_at, last_seen_scan, missing)
VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,0)
ON CONFLICT(path) DO UPDATE SET size=excluded.size, mtime_ns=excluded.mtime_ns, sha256=excluded.sha256,
  format=excluded.format, vendor=excluded.vendor, scanner_model=excluded.scanner_model,
  scanner_serial=excluded.scanner_serial, software=excluded.software, width=excluded.width,
  height=excluded.height, levels=excluded.levels, mpp_x=excluded.mpp_x, mpp_y=excluded.mpp_y,
  magnification=excluded.magnification, mag_estimated=excluded.mag_estimated,
  compression=excluded.compression, tiled=excluded.tiled, acquired_at=excluded.acquired_at,
  study_uid=excluded.study_uid, series_uid=excluded.series_uid, extra=excluded.extra,
  warning=excluded.warning, error=excluded.error, hashed_at=excluded.hashed_at,
  last_seen_scan=excluded.last_seen_scan, missing=0`

func (w *Writer) flushLocked() error {
	if len(w.puts) == 0 && len(w.touch) == 0 {
		return nil
	}
	tx, err := w.s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	up, err := tx.Prepare(upsertSQL)
	if err != nil {
		return err
	}
	defer up.Close()
	ts := now()
	for _, r := range w.puts {
		var extra any
		if len(r.Extra) > 0 {
			b, _ := json.Marshal(r.Extra)
			extra = string(b)
		}
		var hashedAt any
		if r.SHA256 != "" {
			hashedAt = ts
		}
		if _, err := up.Exec(r.Path, r.Size, r.MtimeNs, nullStr(r.SHA256), nullStr(r.Format), nullStr(r.Vendor),
			nullStr(r.ScannerModel), nullStr(r.ScannerSerial), nullStr(r.Software), nullInt(r.Width), nullInt(r.Height),
			nullInt(int64(r.Levels)), nullFloat(r.MPPX), nullFloat(r.MPPY), nullFloat(r.Magnification), boolInt(r.MagEstimated),
			nullStr(r.Compression), boolInt(r.Tiled), nullStr(r.AcquiredAt), nullStr(r.StudyUID), nullStr(r.SeriesUID),
			extra, nullStr(r.Warning), nullStr(r.Error), hashedAt, w.scanID); err != nil {
			return fmt.Errorf("upsert %s: %w", r.Path, err)
		}
	}
	if len(w.touch) > 0 {
		tc, err := tx.Prepare(`UPDATE files SET last_seen_scan = ?, missing = 0 WHERE path = ?`)
		if err != nil {
			return err
		}
		defer tc.Close()
		for _, p := range w.touch {
			if _, err := tc.Exec(w.scanID, p); err != nil {
				return err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	w.puts, w.touch = w.puts[:0], w.touch[:0]
	return nil
}

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}
func nullInt(v int64) any {
	if v == 0 {
		return nil
	}
	return v
}
func nullFloat(v float64) any {
	if v == 0 {
		return nil
	}
	return v
}
func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// Candidate is one unique piece of content (by SHA-256) that can be uploaded.
type Candidate struct {
	SHA256 string
	Size   int64
	Format string
	Path   string // a present file holding this content
}

// UploadCandidates returns one readable, present file per unique checksum.
func (s *Store) UploadCandidates(ctx context.Context) ([]Candidate, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT sha256, size, COALESCE(MIN(format), ''), MIN(path)
		FROM files WHERE sha256 IS NOT NULL AND missing = 0 AND error IS NULL
		GROUP BY sha256 ORDER BY MIN(path)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Candidate
	for rows.Next() {
		var c Candidate
		if err := rows.Scan(&c.SHA256, &c.Size, &c.Format, &c.Path); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// HasObject reports whether sha was recorded in bucket on endpoint at keyBase,
// with or without an extension ("p/ab/abc" matches "p/ab/abc.svs"). Matching
// any extension keeps content uploaded under an older naming rule from being
// uploaded again. The same bucket name on another endpoint is a different
// destination.
func (s *Store) HasObject(ctx context.Context, endpoint, bucket, keyBase, sha string) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM objects WHERE endpoint = ? AND bucket = ? AND sha256 = ?
		AND (key = ? OR substr(key, 1, length(?) + 1) = ? || '.')`,
		endpoint, bucket, sha, keyBase, keyBase, keyBase).Scan(&n)
	return n > 0, err
}

func (s *Store) RecordObject(ctx context.Context, sha string, size int64, endpoint, bucket, key, url, etag string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO objects(endpoint, bucket, key, sha256, size, url, etag, uploaded_at) VALUES (?,?,?,?,?,?,?,?)
		ON CONFLICT(endpoint, bucket, key) DO UPDATE SET sha256=excluded.sha256, size=excluded.size, url=excluded.url,
		etag=excluded.etag, uploaded_at=excluded.uploaded_at`, endpoint, bucket, key, sha, size, url, etag, now()); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM upload_errors WHERE sha256 = ? AND ((endpoint = ? AND bucket = ?) OR endpoint = ?)`,
		sha, endpoint, bucket, LegacyEndpoint); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM bad_objects WHERE endpoint = ? AND bucket = ? AND key = ?`, endpoint, bucket, key); err != nil {
		return err
	}
	return tx.Commit()
}

// IsBadObject reports whether an older version recorded the object at key as
// failing verification. Its metadata cannot be trusted until RecordObject
// records a verified copy.
func (s *Store) IsBadObject(ctx context.Context, endpoint, bucket, key string) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM bad_objects WHERE endpoint = ? AND bucket = ? AND key = ?`,
		endpoint, bucket, key).Scan(&n)
	return n > 0, err
}

func (s *Store) RecordUploadError(ctx context.Context, sha string, dest Dest, msg string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO upload_errors(sha256, endpoint, bucket, error, at) VALUES (?,?,?,?,?)
		ON CONFLICT(sha256, endpoint, bucket) DO UPDATE SET error=excluded.error, at=excluded.at`, sha, dest.Endpoint, dest.Bucket, msg, now())
	return err
}

// Row is one inventory row joined with duplicate count and upload state.
type Row struct {
	FileRecord
	Mtime       time.Time
	Missing     bool
	DupCount    int
	URL         string
	UploadError string
}

// Rows streams every inventory row (present files first, by path), with the
// URL and upload error for dest.
func (s *Store) Rows(ctx context.Context, includeMissing bool, dest Dest, fn func(Row) error) error {
	q := `SELECT f.path, f.size, f.mtime_ns, COALESCE(f.sha256,''), COALESCE(f.format,''), COALESCE(f.vendor,''),
	  COALESCE(f.scanner_model,''), COALESCE(f.scanner_serial,''), COALESCE(f.software,''), COALESCE(f.width,0),
	  COALESCE(f.height,0), COALESCE(f.levels,0), COALESCE(f.mpp_x,0), COALESCE(f.mpp_y,0), COALESCE(f.magnification,0),
	  COALESCE(f.mag_estimated,0), COALESCE(f.compression,''), COALESCE(f.tiled,0), COALESCE(f.acquired_at,''),
	  COALESCE(f.study_uid,''), COALESCE(f.series_uid,''), COALESCE(f.extra,''), COALESCE(f.warning,''),
	  COALESCE(f.error,''), f.missing,
	  CASE WHEN f.sha256 IS NULL THEN 0 ELSE (SELECT COUNT(*) FROM files g WHERE g.sha256 = f.sha256 AND g.missing = 0) END,
	  COALESCE((SELECT o.url FROM objects o WHERE o.sha256 = f.sha256 AND ` + destSQL("o") + ` ORDER BY o.uploaded_at DESC LIMIT 1), ''),
	  COALESCE((SELECT e.error FROM upload_errors e WHERE e.sha256 = f.sha256 AND ` + destSQL("e") + ` ORDER BY e.at DESC LIMIT 1), '')
	FROM files f`
	if !includeMissing {
		q += ` WHERE f.missing = 0`
	}
	q += ` ORDER BY f.missing, f.path`
	rows, err := s.db.QueryContext(ctx, q, append(dest.args(), dest.args()...)...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var r Row
		var magEst, tiled, missing int
		var extra string
		if err := rows.Scan(&r.Path, &r.Size, &r.MtimeNs, &r.SHA256, &r.Format, &r.Vendor, &r.ScannerModel,
			&r.ScannerSerial, &r.Software, &r.Width, &r.Height, &r.Levels, &r.MPPX, &r.MPPY, &r.Magnification,
			&magEst, &r.Compression, &tiled, &r.AcquiredAt, &r.StudyUID, &r.SeriesUID, &extra, &r.Warning,
			&r.Error, &missing, &r.DupCount, &r.URL, &r.UploadError); err != nil {
			return err
		}
		r.MagEstimated, r.Tiled, r.Missing = magEst == 1, tiled == 1, missing == 1
		r.Mtime = time.Unix(0, r.MtimeNs).UTC()
		if extra != "" {
			_ = json.Unmarshal([]byte(extra), &r.Extra)
		}
		if err := fn(r); err != nil {
			return err
		}
	}
	return rows.Err()
}

// DupGroup is a set of present files with identical content.
type DupGroup struct {
	SHA256 string
	Size   int64
	Paths  []string
}

func (s *Store) Duplicates(ctx context.Context) ([]DupGroup, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT f.sha256, f.size, f.path FROM files f
		JOIN (SELECT sha256 FROM files WHERE sha256 IS NOT NULL AND missing = 0
		      GROUP BY sha256 HAVING COUNT(*) > 1) d ON d.sha256 = f.sha256
		WHERE f.missing = 0 ORDER BY f.size DESC, f.sha256, f.path`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DupGroup
	for rows.Next() {
		var sha, path string
		var size int64
		if err := rows.Scan(&sha, &size, &path); err != nil {
			return nil, err
		}
		if n := len(out); n == 0 || out[n-1].SHA256 != sha {
			out = append(out, DupGroup{SHA256: sha, Size: size})
		}
		out[len(out)-1].Paths = append(out[len(out)-1].Paths, path)
	}
	return out, rows.Err()
}

// Count is a labelled aggregate for the summary report.
type Count struct {
	Label string
	Files int64
	Bytes int64
}

// GroupCounts aggregates present files by a whitelisted expression.
func (s *Store) GroupCounts(ctx context.Context, by string) ([]Count, error) {
	exprs := map[string]string{
		"format":        `COALESCE(format, '(unknown)')`,
		"scanner":       `TRIM(COALESCE(vendor, '') || ' ' || COALESCE(scanner_model, ''))`,
		"magnification": `CASE WHEN magnification IS NULL THEN '(unknown)' ELSE printf('%gx', magnification) || CASE WHEN mag_estimated = 1 THEN ' (est.)' ELSE '' END END`,
	}
	expr, ok := exprs[by]
	if !ok {
		return nil, fmt.Errorf("unknown grouping %q", by)
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+expr+` AS label, COUNT(*), SUM(size) FROM files
		WHERE missing = 0 GROUP BY label ORDER BY SUM(size) DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Count
	for rows.Next() {
		var c Count
		if err := rows.Scan(&c.Label, &c.Files, &c.Bytes); err != nil {
			return nil, err
		}
		if c.Label == "" {
			c.Label = "(unknown)"
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// Totals summarises the present inventory.
type Totals struct {
	Files, Bytes             int64
	UniqueFiles, UniqueBytes int64
	Errors, Warnings         int64
	Missing                  int64
	UploadedUnique           int64
	UploadErrors             int64
}

// Totals summarises the present inventory; upload counts are for dest.
func (s *Store) Totals(ctx context.Context, dest Dest) (Totals, error) {
	var t Totals
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(size),0),
		COALESCE(SUM(error IS NOT NULL),0), COALESCE(SUM(warning IS NOT NULL),0) FROM files WHERE missing = 0`).
		Scan(&t.Files, &t.Bytes, &t.Errors, &t.Warnings)
	if err != nil {
		return t, err
	}
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(size),0) FROM
		(SELECT sha256, MAX(size) AS size FROM files WHERE sha256 IS NOT NULL AND missing = 0 GROUP BY sha256)`).
		Scan(&t.UniqueFiles, &t.UniqueBytes); err != nil {
		return t, err
	}
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM files WHERE missing = 1`).Scan(&t.Missing); err != nil {
		return t, err
	}
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(DISTINCT o.sha256) FROM objects o
		WHERE o.sha256 IN (SELECT sha256 FROM files WHERE missing = 0) AND `+destSQL("o"), dest.args()...).Scan(&t.UploadedUnique); err != nil {
		return t, err
	}
	err = s.db.QueryRowContext(ctx, `SELECT COUNT(DISTINCT e.sha256) FROM upload_errors e WHERE `+destSQL("e"), dest.args()...).Scan(&t.UploadErrors)
	return t, err
}
