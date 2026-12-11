// Package push uploads unique slide content to an S3-compatible object store
// (AWS S3, VAST, MinIO, Ceph...) and records the HTTP URL of each object.
//
// Objects are content-addressed: <prefix>/<sha[0:2]>/<sha><ext>. Identical
// files across storage are therefore uploaded once, and re-runs skip
// anything already in the bucket.
package push

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"log"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/feature/s3/manager"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"slidecensus/internal/human"
	"slidecensus/internal/store"
)

type Options struct {
	Endpoint        string // e.g. https://vast-s3.example.edu; empty for AWS
	Region          string
	Bucket          string
	Prefix          string
	PublicBaseURL   string // base for recorded URLs; defaults to endpoint/bucket
	PathStyle       bool   // VAST, MinIO and most on-prem S3 need path-style addressing
	Workers         int    // files uploaded in parallel
	PartConcurrency int    // parts in flight per file
	PartSize        int64  // bytes; raised automatically for very large files
	DryRun          bool
	ProgressEvery   time.Duration
	Log             *log.Logger
}

type Stats struct {
	Pending       int64
	Uploaded      int64
	BytesUploaded int64
	AlreadyThere  int64 // object found in the bucket with matching checksum
	Failed        int64
}

func (s *Stats) String() string {
	return fmt.Sprintf("pending=%d uploaded=%d (%s) already-in-bucket=%d failed=%d",
		atomic.LoadInt64(&s.Pending), atomic.LoadInt64(&s.Uploaded), human.Bytes(atomic.LoadInt64(&s.BytesUploaded)),
		atomic.LoadInt64(&s.AlreadyThere), atomic.LoadInt64(&s.Failed))
}

type Pusher struct {
	opt    Options
	client *s3.Client
}

const metaSHA = "sha256"

// New builds the S3 client. Credentials come from the standard AWS chain
// (AWS_ACCESS_KEY_ID/AWS_SECRET_ACCESS_KEY, AWS_PROFILE, ~/.aws/credentials).
func New(ctx context.Context, opt Options) (*Pusher, error) {
	if opt.Bucket == "" {
		return nil, errors.New("bucket is required")
	}
	if opt.Region == "" {
		opt.Region = "us-east-1"
	}
	if opt.Workers < 1 {
		opt.Workers = 4
	}
	if opt.PartConcurrency < 1 {
		opt.PartConcurrency = 4
	}
	if opt.PartSize < manager.MinUploadPartSize {
		opt.PartSize = 64 << 20
	}
	if opt.Log == nil {
		opt.Log = log.New(io.Discard, "", 0)
	}
	opt.Prefix = strings.Trim(opt.Prefix, "/")
	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion(opt.Region))
	if err != nil {
		return nil, fmt.Errorf("aws config: %w", err)
	}
	client := s3.NewFromConfig(cfg, func(o *s3.Options) {
		if opt.Endpoint != "" {
			o.BaseEndpoint = aws.String(opt.Endpoint)
		}
		o.UsePathStyle = opt.PathStyle
		// Many S3-compatible stores reject the SDK's default CRC trailers.
		o.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
		o.ResponseChecksumValidation = aws.ResponseChecksumValidationWhenRequired
	})
	return &Pusher{opt: opt, client: client}, nil
}

// Check verifies the bucket is reachable with the configured credentials.
func (p *Pusher) Check(ctx context.Context) error {
	if _, err := p.client.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String(p.opt.Bucket)}); err != nil {
		return fmt.Errorf("cannot access bucket %q: %w", p.opt.Bucket, err)
	}
	return nil
}

// Key returns the object key for a piece of content.
func (p *Pusher) Key(c store.Candidate) string { return p.keyBase(c) + objectExt(c) }

// keyBase is the key without its extension; content is addressed by checksum.
func (p *Pusher) keyBase(c store.Candidate) string {
	return path.Join(p.opt.Prefix, c.SHA256[:2], c.SHA256)
}

// formatExt maps detected formats to one extension each, so identical content
// gets one key whatever its files are named (".tif" vs ".tiff").
var formatExt = map[string]string{
	"aperio-svs":     ".svs",
	"hamamatsu-ndpi": ".ndpi",
	"ome-tiff":       ".ome.tiff",
	"dicom-wsi":      ".dcm",
	"generic-tiff":   ".tiff",
	"philips-tiff":   ".tiff",
	"ventana-bif":    ".bif",
}

func objectExt(c store.Candidate) string {
	if e, ok := formatExt[c.Format]; ok {
		return e
	}
	// Unparseable header: scan records the format as "unknown.<ext>".
	if e, ok := strings.CutPrefix(c.Format, "unknown"); ok && e != "" {
		return e
	}
	return strings.ToLower(filepath.Ext(c.Path))
}

// Dest is where this pusher records objects and upload errors.
func (p *Pusher) Dest() store.Dest { return store.NewDest(p.opt.Endpoint, p.opt.Bucket) }

// endpointID names the S3 service objects are recorded against; empty means AWS.
func (p *Pusher) endpointID() string { return p.Dest().Endpoint }

// URL returns the HTTP reference recorded for a key.
func (p *Pusher) URL(key string) string {
	segs := strings.Split(key, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	esc := strings.Join(segs, "/")
	if p.opt.PublicBaseURL != "" {
		return strings.TrimRight(p.opt.PublicBaseURL, "/") + "/" + esc
	}
	if p.opt.Endpoint != "" {
		ep := strings.TrimRight(p.opt.Endpoint, "/")
		if p.opt.PathStyle {
			return ep + "/" + url.PathEscape(p.opt.Bucket) + "/" + esc
		}
		if u, err := url.Parse(ep); err == nil {
			u.Host = p.opt.Bucket + "." + u.Host
			return u.String() + "/" + esc
		}
	}
	return fmt.Sprintf("https://%s.s3.%s.amazonaws.com/%s", p.opt.Bucket, p.opt.Region, esc)
}

func contentType(key string) string {
	switch strings.ToLower(filepath.Ext(key)) {
	case ".tif", ".tiff", ".bif":
		return "image/tiff"
	case ".dcm":
		return "application/dicom"
	}
	return "application/octet-stream"
}

// Run uploads every unique, not-yet-uploaded checksum in the inventory.
func (p *Pusher) Run(ctx context.Context, st *store.Store) (*Stats, error) {
	cands, err := st.UploadCandidates(ctx)
	if err != nil {
		return nil, err
	}
	stats := &Stats{}
	var todo []store.Candidate
	for _, c := range cands {
		ok, err := st.HasObject(ctx, p.endpointID(), p.opt.Bucket, p.keyBase(c), c.SHA256)
		if err != nil {
			return nil, err
		}
		if !ok {
			todo = append(todo, c)
		}
	}
	stats.Pending = int64(len(todo))
	p.opt.Log.Printf("push: %d unique files to upload to bucket %q (%d already recorded)",
		len(todo), p.opt.Bucket, len(cands)-len(todo))

	if p.opt.DryRun {
		for _, c := range todo {
			p.opt.Log.Printf("dry-run: %s -> %s", c.Path, p.URL(p.Key(c)))
		}
		return stats, nil
	}

	done := make(chan struct{})
	defer close(done)
	if p.opt.ProgressEvery > 0 {
		go func() {
			t := time.NewTicker(p.opt.ProgressEvery)
			defer t.Stop()
			for {
				select {
				case <-done:
					return
				case <-t.C:
					p.opt.Log.Printf("push progress: %s", stats)
				}
			}
		}()
	}

	work := make(chan store.Candidate)
	var wg sync.WaitGroup
	for i := 0; i < p.opt.Workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for c := range work {
				if err := p.one(ctx, st, c, stats); err != nil {
					if ctx.Err() != nil {
						return
					}
					atomic.AddInt64(&stats.Failed, 1)
					p.opt.Log.Printf("upload error: %s: %v", c.Path, err)
					if rerr := st.RecordUploadError(context.WithoutCancel(ctx), c.SHA256, p.Dest(), err.Error()); rerr != nil {
						p.opt.Log.Printf("cannot record upload error: %v", rerr)
					}
				}
			}
		}()
	}
loop:
	for _, c := range todo {
		select {
		case work <- c:
		case <-ctx.Done():
			break loop
		}
	}
	close(work)
	wg.Wait()
	return stats, ctx.Err()
}

func (p *Pusher) one(ctx context.Context, st *store.Store, c store.Candidate, stats *Stats) error {
	key := p.Key(c)
	u := p.URL(key)

	// Already in the bucket (e.g. uploaded by another run or another machine)?
	// Not if an older version recorded a failed verification there: its metadata lies.
	bad, err := st.IsBadObject(ctx, p.endpointID(), p.opt.Bucket, key)
	if err != nil {
		return err
	}
	if !bad {
		if h, err := p.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(p.opt.Bucket), Key: aws.String(key)}); err == nil {
			if aws.ToInt64(h.ContentLength) == c.Size && h.Metadata[metaSHA] == c.SHA256 {
				atomic.AddInt64(&stats.AlreadyThere, 1)
				return st.RecordObject(ctx, c.SHA256, c.Size, p.endpointID(), p.opt.Bucket, key, u, strings.Trim(aws.ToString(h.ETag), `"`))
			}
		}
	}

	f, err := os.Open(c.Path)
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if fi.Size() != c.Size {
		return fmt.Errorf("size changed since scan (%d -> %d); re-run the scan", c.Size, fi.Size())
	}

	partSize := p.opt.PartSize
	if need := c.Size/int64(manager.MaxUploadParts-100) + 1; need > partSize {
		partSize = need
	}
	up := manager.NewUploader(p.client, func(u *manager.Uploader) {
		u.PartSize = partSize
		u.Concurrency = p.opt.PartConcurrency
		u.LeavePartsOnError = false
	})

	// Hash what we actually send and refuse to finish the upload on a mismatch:
	// the uploader then aborts, so wrong bytes are never published under this
	// key with sha256 metadata that a later HEAD (any machine, any DB) would trust.
	body := &verifyReader{r: f, h: sha256.New(), want: c.SHA256}
	out, err := up.Upload(ctx, &s3.PutObjectInput{
		Bucket:      aws.String(p.opt.Bucket),
		Key:         aws.String(key),
		Body:        body,
		ContentType: aws.String(contentType(key)),
		Metadata: map[string]string{
			metaSHA:       c.SHA256,
			"source-name": filepath.Base(c.Path),
			"wsi-format":  c.Format,
		},
	})
	if body.mismatch != nil {
		return fmt.Errorf("%w; nothing uploaded, re-run the scan", body.mismatch)
	}
	if err != nil {
		return err
	}
	atomic.AddInt64(&stats.Uploaded, 1)
	atomic.AddInt64(&stats.BytesUploaded, c.Size)
	return st.RecordObject(context.WithoutCancel(ctx), c.SHA256, c.Size, p.endpointID(), p.opt.Bucket, key, u, strings.Trim(aws.ToString(out.ETag), `"`))
}

// verifyReader hashes everything read through it and, at EOF, returns an error
// instead of io.EOF if the hash is not want. The uploader reads the body to EOF
// before it sends the last PutObject or CompleteMultipartUpload, so a mismatch
// aborts the upload before any object becomes visible.
type verifyReader struct {
	r        io.Reader
	h        hash.Hash
	want     string
	mismatch error
}

func (v *verifyReader) Read(b []byte) (int, error) {
	n, err := v.r.Read(b)
	v.h.Write(b[:n])
	if err == io.EOF {
		if got := hex.EncodeToString(v.h.Sum(nil)); got != v.want {
			v.mismatch = fmt.Errorf("content changed since scan (sha256 %s, expected %s)", got, v.want)
			return n, v.mismatch
		}
	}
	return n, err
}
