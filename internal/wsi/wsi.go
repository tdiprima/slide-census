// Package wsi identifies whole-slide image files and extracts inventory
// metadata (format, scanner, dimensions, resolution, magnification) by
// parsing file headers directly. It never decodes pixel data and has no
// C dependencies.
package wsi

import (
	"bytes"
	"errors"
	"io"
	"math"
	"os"
)

// ErrNotWSI is returned for files that are not a recognized slide format
// (e.g. non-TIFF files, or DICOM objects that are not slide microscopy).
var ErrNotWSI = errors.New("not a recognized whole-slide image")

// Info is the metadata extracted from one slide file.
type Info struct {
	Format        string            `json:"format"` // aperio-svs, hamamatsu-ndpi, ome-tiff, philips-tiff, ventana-bif, generic-tiff, dicom-wsi
	Vendor        string            `json:"vendor,omitempty"`
	ScannerModel  string            `json:"scanner_model,omitempty"`
	ScannerSerial string            `json:"scanner_serial,omitempty"`
	Software      string            `json:"software,omitempty"`
	Width         int64             `json:"width,omitempty"`
	Height        int64             `json:"height,omitempty"`
	Levels        int               `json:"levels,omitempty"`
	MPPX          float64           `json:"mpp_x,omitempty"` // microns per pixel at full resolution
	MPPY          float64           `json:"mpp_y,omitempty"`
	Magnification float64           `json:"magnification,omitempty"`
	MagEstimated  bool              `json:"mag_estimated,omitempty"` // true when derived from MPP, not stated by the scanner
	Compression   string            `json:"compression,omitempty"`
	Tiled         bool              `json:"tiled,omitempty"`
	AcquiredAt    string            `json:"acquired_at,omitempty"`
	StudyUID      string            `json:"study_uid,omitempty"`  // DICOM only
	SeriesUID     string            `json:"series_uid,omitempty"` // DICOM only: groups the files of one slide
	Extra         map[string]string `json:"extra,omitempty"`
}

// InspectFile identifies the slide format of f (size bytes long) by its
// content and extracts metadata.
func InspectFile(f *os.File, size int64) (*Info, error) {
	return Inspect(f, size)
}

// Inspect is InspectFile for any io.ReaderAt.
func Inspect(r io.ReaderAt, size int64) (*Info, error) {
	head := make([]byte, 132)
	n, err := r.ReadAt(head, 0)
	if n < 8 {
		if err == nil || err == io.EOF {
			return nil, ErrNotWSI
		}
		return nil, err
	}
	head = head[:n]

	var info *Info
	switch {
	case isTIFF(head):
		t, err := parseTIFF(r, size)
		if err != nil {
			return nil, err
		}
		info = fromTIFF(t)
	case n >= 132 && bytes.Equal(head[128:132], []byte("DICM")):
		info, err = parseDICOM(io.NewSectionReader(r, 0, size))
		if err != nil {
			return nil, err
		}
	default:
		return nil, ErrNotWSI
	}
	finalize(info)
	return info, nil
}

func isTIFF(h []byte) bool {
	return bytes.HasPrefix(h, []byte("II*\x00")) || bytes.HasPrefix(h, []byte("MM\x00*")) ||
		bytes.HasPrefix(h, []byte("II+\x00")) || bytes.HasPrefix(h, []byte("MM\x00+"))
}

func finalize(info *Info) {
	if info.MPPY == 0 {
		info.MPPY = info.MPPX
	}
	if info.Magnification <= 0 && info.MPPX > 0 {
		info.Magnification = EstimateMagnification(info.MPPX)
		info.MagEstimated = info.Magnification > 0
	}
	if len(info.Extra) == 0 {
		info.Extra = nil
	}
}

var standardMags = []float64{1.25, 2.5, 5, 10, 20, 40, 60, 63, 80, 100}

// EstimateMagnification maps microns-per-pixel to the nearest conventional
// objective power, assuming ~10 µm per pixel at 1x (0.25 µm/px ≈ 40x,
// 0.5 µm/px ≈ 20x). Returns 0 for implausible values.
func EstimateMagnification(mpp float64) float64 {
	if mpp < 0.05 || mpp > 20 {
		return 0
	}
	raw := 10 / mpp
	best, bestDist := 0.0, math.Inf(1)
	for _, m := range standardMags {
		if d := math.Abs(math.Log(raw / m)); d < bestDist {
			best, bestDist = m, d
		}
	}
	return best
}

func plausibleMPP(v float64) bool { return v > 0.01 && v < 100 }
