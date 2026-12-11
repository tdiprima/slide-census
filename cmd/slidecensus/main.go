// Command slidecensus inventories whole-slide images across lab storage
// (format, size, scanner, magnification, duplicates by SHA-256) and pushes
// unique slides to S3-compatible object storage (AWS S3, VAST, MinIO...),
// recording an HTTP URL for every file.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"slidecensus/internal/push"
	"slidecensus/internal/report"
	"slidecensus/internal/scan"
	"slidecensus/internal/store"
)

var version = "dev"

const usage = `slidecensus — whole-slide image inventory and S3/VAST push

Usage:
  slidecensus [run] [flags] ROOT...   scan ROOTs, push unique slides, write reports (default)
  slidecensus run --report-only ROOT...
                                      scan and write reports; upload nothing
  slidecensus push [flags]            upload anything in the inventory not yet pushed
  slidecensus report [flags]          rewrite reports from the inventory database
  slidecensus version

Flags may appear before or after ROOTs. Run "slidecensus <command> -h" for flags.

S3 credentials come from the standard AWS chain: AWS_ACCESS_KEY_ID /
AWS_SECRET_ACCESS_KEY, AWS_PROFILE or ~/.aws/credentials. Push flags can also
be set with SLIDECENSUS_ENDPOINT, SLIDECENSUS_BUCKET, SLIDECENSUS_PREFIX,
SLIDECENSUS_REGION and SLIDECENSUS_PUBLIC_URL.
`

func main() {
	log.SetFlags(log.LstdFlags)
	log.SetPrefix("")
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// After the first Ctrl-C, restore default handling so a second one exits at once
	// (partial reports are written atomically, so a kill mid-write leaves old ones intact).
	go func() { <-ctx.Done(); stop() }()

	args := os.Args[1:]
	cmd := "run"
	if len(args) > 0 {
		switch args[0] {
		case "run", "push", "report":
			cmd, args = args[0], args[1:]
		case "version", "--version", "-version":
			fmt.Println("slidecensus", version)
			return
		case "help", "-h", "--help":
			fmt.Print(usage)
			return
		}
	}
	if len(os.Args) == 1 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}

	var err error
	switch cmd {
	case "run":
		err = cmdRun(ctx, args)
	case "push":
		err = cmdPush(ctx, args)
	case "report":
		err = cmdReport(ctx, args)
	}
	if err != nil {
		if errors.Is(err, context.Canceled) {
			log.Print("interrupted; progress so far is saved — re-run the same command to resume")
			os.Exit(130)
		}
		log.Printf("error: %v", err)
		os.Exit(1)
	}
}

type listFlag []string

func (l *listFlag) String() string { return strings.Join(*l, ",") }
func (l *listFlag) Set(v string) error {
	for _, s := range strings.Split(v, ",") {
		if s = strings.TrimSpace(s); s != "" {
			*l = append(*l, s)
		}
	}
	return nil
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

type common struct {
	db       string
	out      string
	missing  bool
	progress time.Duration
}

func (c *common) register(fs *flag.FlagSet) {
	fs.StringVar(&c.db, "db", nextToBinary("slidecensus.db"), "inventory database (SQLite); keep it between runs for incremental scans")
	fs.StringVar(&c.out, "out", nextToBinary("slidecensus-report"), "directory for inventory.csv, inventory.jsonl, duplicates.csv, summary.md")
	fs.BoolVar(&c.missing, "include-missing", false, "include files no longer found on storage in reports")
	fs.DurationVar(&c.progress, "progress", 30*time.Second, "progress log interval (0 disables)")
}

// nextToBinary puts the database and reports beside the binary, not in
// whatever directory (often a slide share) the command was run from.
func nextToBinary(name string) string {
	exe, err := os.Executable()
	if err != nil {
		return name
	}
	if real, err := filepath.EvalSymlinks(exe); err == nil {
		exe = real
	}
	return filepath.Join(filepath.Dir(exe), name)
}

// registerPush adds push flags and returns the part size flag (MiB).
func registerPush(fs *flag.FlagSet, o *push.Options) *int64 {
	fs.StringVar(&o.Endpoint, "endpoint", env("SLIDECENSUS_ENDPOINT", ""), "S3 endpoint URL, e.g. https://s3.vast.example.edu (empty = AWS)")
	fs.StringVar(&o.Bucket, "bucket", env("SLIDECENSUS_BUCKET", ""), "destination bucket")
	fs.StringVar(&o.Prefix, "prefix", env("SLIDECENSUS_PREFIX", "wsi"), "key prefix; objects are <prefix>/<sha[:2]>/<sha256><ext>")
	fs.StringVar(&o.Region, "region", env("SLIDECENSUS_REGION", env("AWS_REGION", "us-east-1")), "S3 region")
	fs.StringVar(&o.PublicBaseURL, "public-url", env("SLIDECENSUS_PUBLIC_URL", ""), "base URL recorded for objects (default: endpoint/bucket)")
	fs.BoolVar(&o.PathStyle, "path-style", true, "path-style S3 addressing (needed by VAST/MinIO; use -path-style=false for AWS virtual-host style)")
	fs.IntVar(&o.Workers, "upload-workers", 4, "files uploaded in parallel")
	fs.IntVar(&o.PartConcurrency, "part-concurrency", 4, "multipart parts in flight per file")
	partMB := fs.Int64("part-size-mb", 64, "multipart part size in MiB (raised automatically for huge files)")
	fs.BoolVar(&o.DryRun, "dry-run", false, "list what would be uploaded without uploading")
	return partMB
}

// parseInterleaved lets flags appear before or after positional arguments.
func parseInterleaved(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		if fs.NArg() == 0 {
			return pos, nil
		}
		pos = append(pos, fs.Arg(0))
		args = fs.Args()[1:]
	}
}

func cmdRun(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	var c common
	c.register(fs)
	var so scan.Options
	exts := listFlag{}
	excludes := listFlag{}
	reportOnly := fs.Bool("report-only", false, "scan and write reports only; do not upload")
	fs.IntVar(&so.Workers, "workers", min(runtime.NumCPU(), 8), "files read/hashed in parallel")
	fs.Var(&exts, "ext", "slide extensions to scan (comma-separated; default "+strings.Join(scan.DefaultExtensions, ",")+")")
	fs.Var(&excludes, "exclude", "extra file/dir name glob to skip (repeatable); always skipped: "+strings.Join(scan.DefaultExcludes, " "))
	fs.BoolVar(&so.SniffAll, "sniff-all", false, "inspect every file regardless of extension (finds extensionless DICOM; slower)")
	fs.BoolVar(&so.Rehash, "rehash", false, "re-hash every file even if size and mtime are unchanged")
	var po push.Options
	partMB := registerPush(fs, &po)
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "Usage: slidecensus run [flags] ROOT...\n\nScans ROOTs and pushes unique slides to S3/VAST (unless --report-only).\n\n")
		fs.PrintDefaults()
	}
	roots, err := parseInterleaved(fs, args)
	if err != nil {
		return err
	}
	if len(roots) == 0 {
		fs.Usage()
		return errors.New("at least one ROOT directory is required")
	}
	po.PartSize = *partMB << 20
	po.ProgressEvery, po.Log = c.progress, log.Default()

	// Validate the push target before spending hours scanning.
	var pusher *push.Pusher
	if !*reportOnly {
		if po.Bucket == "" {
			return errors.New("--bucket (or SLIDECENSUS_BUCKET) is required to push; use --report-only to only inventory")
		}
		pusher, err = push.New(ctx, po)
		if err != nil {
			return err
		}
		if err := pusher.Check(ctx); err != nil {
			return err
		}
	}

	st, err := store.Open(c.db)
	if err != nil {
		return err
	}
	defer st.Close()

	so.Roots = roots
	so.Extensions = exts
	if len(so.Extensions) == 0 {
		so.Extensions = scan.DefaultExtensions
	}
	so.Excludes = append(append([]string{}, scan.DefaultExcludes...), excludes...)
	so.ProgressEvery, so.Log = c.progress, log.Default()

	dest := store.NewDest(po.Endpoint, po.Bucket)
	start := time.Now()
	log.Printf("scanning %s", strings.Join(roots, ", "))
	sstats, err := scan.Run(ctx, st, so)
	if sstats != nil {
		log.Printf("scan finished in %s: %s", time.Since(start).Round(time.Second), sstats)
	}
	if err != nil {
		return reportIfInterrupted(ctx, st, c, dest, err)
	}

	if pusher != nil {
		pstart := time.Now()
		pstats, err := pusher.Run(ctx, st)
		if pstats != nil {
			log.Printf("push finished in %s: %s", time.Since(pstart).Round(time.Second), pstats)
		}
		if err != nil {
			return reportIfInterrupted(ctx, st, c, dest, err)
		}
		if err := writeReports(ctx, st, c, dest); err != nil {
			return err
		}
		if pstats.Failed > 0 {
			return fmt.Errorf("%d uploads failed (see upload_error in the report); re-run to retry", pstats.Failed)
		}
		return nil
	}
	return writeReports(ctx, st, c, dest)
}

func cmdPush(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("push", flag.ExitOnError)
	var c common
	c.register(fs)
	var po push.Options
	partMB := registerPush(fs, &po)
	if _, err := parseInterleaved(fs, args); err != nil {
		return err
	}
	if po.Bucket == "" {
		return errors.New("--bucket (or SLIDECENSUS_BUCKET) is required")
	}
	po.PartSize = *partMB << 20
	po.ProgressEvery, po.Log = c.progress, log.Default()
	st, err := store.Open(c.db)
	if err != nil {
		return err
	}
	defer st.Close()
	p, err := push.New(ctx, po)
	if err != nil {
		return err
	}
	if err := p.Check(ctx); err != nil {
		return err
	}
	start := time.Now()
	stats, err := p.Run(ctx, st)
	if stats != nil {
		log.Printf("push finished in %s: %s", time.Since(start).Round(time.Second), stats)
	}
	if err != nil {
		return reportIfInterrupted(ctx, st, c, p.Dest(), err)
	}
	if err := writeReports(ctx, st, c, p.Dest()); err != nil {
		return err
	}
	if stats.Failed > 0 {
		return fmt.Errorf("%d uploads failed; re-run to retry", stats.Failed)
	}
	return nil
}

func cmdReport(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("report", flag.ExitOnError)
	var c common
	c.register(fs)
	endpoint := fs.String("endpoint", env("SLIDECENSUS_ENDPOINT", ""), "S3 endpoint whose upload status to report (empty = AWS)")
	bucket := fs.String("bucket", env("SLIDECENSUS_BUCKET", ""), "bucket whose upload status to report (empty = any destination)")
	if _, err := parseInterleaved(fs, args); err != nil {
		return err
	}
	if _, err := os.Stat(c.db); err != nil {
		return fmt.Errorf("inventory database: %w", err)
	}
	st, err := store.Open(c.db)
	if err != nil {
		return err
	}
	defer st.Close()
	return writeReports(ctx, st, c, store.NewDest(*endpoint, *bucket))
}

// reportIfInterrupted writes partial reports when the run was stopped by
// Ctrl-C or SIGTERM, then returns err unchanged.
func reportIfInterrupted(ctx context.Context, st *store.Store, c common, dest store.Dest, err error) error {
	if ctx.Err() == nil {
		return err
	}
	log.Print("interrupted; writing partial reports (Ctrl-C again to skip)")
	if rerr := writeReports(ctx, st, c, dest); rerr != nil {
		log.Printf("error: partial reports: %v", rerr)
	}
	return err
}

func writeReports(ctx context.Context, st *store.Store, c common, dest store.Dest) error {
	// Reports should still be written after an interrupted push.
	files, err := report.Write(context.WithoutCancel(ctx), st, report.Options{OutDir: c.out, IncludeMissing: c.missing, Dest: dest})
	if err != nil {
		return err
	}
	log.Printf("reports: %s", strings.Join(files, ", "))
	if b, err := os.ReadFile(files[len(files)-1]); err == nil {
		// Echo the headline table of the summary.
		if i := strings.Index(string(b), "\n## "); i > 0 {
			b = b[:i]
		}
		_, _ = io.WriteString(os.Stderr, "\n"+string(b)+"\n")
	}
	return nil
}
