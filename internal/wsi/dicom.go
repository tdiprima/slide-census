package wsi

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
)

// Minimal DICOM header walker for whole-slide microscopy (Modality SM).
// It reads elements, descending into sequences, until Pixel Data, and keeps
// the first value seen for a small set of tags.

const (
	dcmItem        uint32 = 0xFFFEE000
	dcmItemDelim   uint32 = 0xFFFEE00D
	dcmSeqDelim    uint32 = 0xFFFEE0DD
	dcmPixelData   uint32 = 0x7FE00010
	dcmUndefined   uint32 = 0xFFFFFFFF
	dcmMaxDepth           = 16
	dcmMaxValueLen        = 4096

	tsImplicitLE = "1.2.840.10008.1.2"
	tsExplicitBE = "1.2.840.10008.1.2.2"
	tsDeflated   = "1.2.840.10008.1.2.1.99"
)

// Tags we keep, with their VR (needed for implicit-VR files).
var dcmWanted = map[uint32]string{
	0x00020010: "UI", // TransferSyntaxUID
	0x00080008: "CS", // ImageType
	0x00080018: "UI", // SOPInstanceUID
	0x00080022: "DA", // AcquisitionDate
	0x0008002A: "DT", // AcquisitionDateTime
	0x00080060: "CS", // Modality
	0x00080070: "LO", // Manufacturer
	0x00081090: "LO", // ManufacturerModelName
	0x00181000: "LO", // DeviceSerialNumber
	0x00181020: "LO", // SoftwareVersions
	0x0020000D: "UI", // StudyInstanceUID
	0x0020000E: "UI", // SeriesInstanceUID
	0x00280030: "DS", // PixelSpacing (mm), in SharedFunctionalGroups > PixelMeasures
	0x00400512: "LO", // ContainerIdentifier (slide barcode/ID)
	0x00480001: "FL", // ImagedVolumeWidth (mm)
	0x00480002: "FL", // ImagedVolumeHeight (mm)
	0x00480006: "UL", // TotalPixelMatrixColumns
	0x00480007: "UL", // TotalPixelMatrixRows
	0x00480112: "DS", // ObjectiveLensPower, in OpticalPathSequence
}

// Sequences that matter, so implicit-VR files with defined-length sequences are still walked.
var dcmKnownSQ = map[uint32]bool{
	0x52009229: true, // SharedFunctionalGroupsSequence
	0x52009230: true, // PerFrameFunctionalGroupsSequence
	0x00289110: true, // PixelMeasuresSequence
	0x00480105: true, // OpticalPathSequence
}

var dcmLongVR = map[string]bool{
	"OB": true, "OD": true, "OF": true, "OL": true, "OV": true, "OW": true, "SQ": true,
	"SV": true, "UC": true, "UN": true, "UR": true, "UT": true, "UV": true,
}

var errDcmStop = errors.New("stop")

type dcmReader struct {
	r        *bufio.Reader
	pos      int64
	implicit bool
	vals     map[uint32]string
}

func (d *dcmReader) read(n int) ([]byte, error) {
	b := make([]byte, n)
	got, err := io.ReadFull(d.r, b)
	d.pos += int64(got)
	return b, err
}

func (d *dcmReader) skip(n int64) error {
	got, err := d.r.Discard(int(n))
	d.pos += int64(got)
	return err
}

func (d *dcmReader) u16() (uint16, error) {
	b, err := d.read(2)
	if err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint16(b), nil
}

func (d *dcmReader) u32() (uint32, error) {
	b, err := d.read(4)
	if err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint32(b), nil
}

func (d *dcmReader) tag() (uint32, error) {
	g, err := d.u16()
	if err != nil {
		return 0, err
	}
	e, err := d.u16()
	if err != nil {
		return 0, err
	}
	return uint32(g)<<16 | uint32(e), nil
}

// header reads VR and length following a tag.
func (d *dcmReader) header(tag uint32) (string, uint32, error) {
	if d.implicit && tag>>16 != 0x0002 {
		l, err := d.u32()
		vr := dcmWanted[tag]
		if dcmKnownSQ[tag] {
			vr = "SQ"
		}
		return vr, l, err
	}
	vb, err := d.read(2)
	if err != nil {
		return "", 0, err
	}
	vr := string(vb)
	if dcmLongVR[vr] {
		if err := d.skip(2); err != nil {
			return "", 0, err
		}
		l, err := d.u32()
		return vr, l, err
	}
	l, err := d.u16()
	return vr, uint32(l), err
}

func parseDICOM(r io.Reader) (*Info, error) {
	d := &dcmReader{r: bufio.NewReaderSize(r, 64<<10), vals: map[uint32]string{}}
	pre, err := d.read(132)
	if err != nil || string(pre[128:]) != "DICM" {
		return nil, ErrNotWSI
	}
	// File meta group (0002) is always explicit VR little endian.
	for {
		peek, err := d.r.Peek(2)
		if err != nil || binary.LittleEndian.Uint16(peek) != 0x0002 {
			break
		}
		if err := d.element(0); err != nil {
			return nil, fmt.Errorf("dicom meta: %w", err)
		}
	}
	switch ts := d.vals[0x00020010]; ts {
	case tsImplicitLE:
		d.implicit = true
	case tsExplicitBE, tsDeflated:
		return nil, fmt.Errorf("dicom: unsupported transfer syntax %s", ts)
	}
	if err := d.dataset(-1, 0); err != nil && !errors.Is(err, errDcmStop) {
		// Keep what we have if the core identification made it through.
		if d.vals[0x00080060] == "" {
			return nil, fmt.Errorf("dicom: %w", err)
		}
	}
	if d.vals[0x00080060] != "SM" {
		return nil, ErrNotWSI
	}
	return dicomInfo(d.vals), nil
}

// dataset reads elements until limit bytes are consumed (limit >= 0), or an
// item delimiter / EOF (limit < 0).
func (d *dcmReader) dataset(limit int64, depth int) error {
	start := d.pos
	for limit < 0 || d.pos-start < limit {
		peek, err := d.r.Peek(4)
		if err != nil {
			if depth == 0 && len(peek) == 0 {
				return nil // clean EOF
			}
			return err
		}
		t := uint32(binary.LittleEndian.Uint16(peek))<<16 | uint32(binary.LittleEndian.Uint16(peek[2:]))
		if t == dcmItemDelim {
			_ = d.skip(8)
			return nil
		}
		if err := d.element(depth); err != nil {
			return err
		}
	}
	return nil
}

func (d *dcmReader) element(depth int) error {
	tag, err := d.tag()
	if err != nil {
		return err
	}
	if tag == dcmPixelData {
		return errDcmStop
	}
	vr, length, err := d.header(tag)
	if err != nil {
		return err
	}
	if vr == "SQ" || (length == dcmUndefined && (vr == "UN" || vr == "")) {
		// UN with undefined length is an implicit-VR encoded sequence.
		saved := d.implicit
		if vr == "UN" {
			d.implicit = true
		}
		err := d.sequence(length, depth+1)
		d.implicit = saved
		return err
	}
	if length == dcmUndefined {
		return errDcmStop // encapsulated data we cannot skip safely
	}
	if wantVR, ok := dcmWanted[tag]; ok && length <= dcmMaxValueLen {
		b, err := d.read(int(length))
		if err != nil {
			return err
		}
		if _, seen := d.vals[tag]; !seen {
			if vr == "" || d.implicit {
				vr = wantVR
			}
			d.vals[tag] = dcmDecode(vr, b)
		}
		return nil
	}
	return d.skip(int64(length))
}

func (d *dcmReader) sequence(length uint32, depth int) error {
	if depth > dcmMaxDepth {
		return errors.New("sequence nesting too deep")
	}
	start := d.pos
	for length == dcmUndefined || d.pos-start < int64(length) {
		t, err := d.tag()
		if err != nil {
			return err
		}
		l, err := d.u32()
		if err != nil {
			return err
		}
		switch t {
		case dcmSeqDelim:
			return nil
		case dcmItem:
			lim := int64(-1)
			if l != dcmUndefined {
				lim = int64(l)
			}
			if err := d.dataset(lim, depth); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unexpected tag %08X in sequence", t)
		}
	}
	return nil
}

func dcmDecode(vr string, b []byte) string {
	switch vr {
	case "UL":
		if len(b) >= 4 {
			return fmt.Sprint(binary.LittleEndian.Uint32(b))
		}
	case "US":
		if len(b) >= 2 {
			return fmt.Sprint(binary.LittleEndian.Uint16(b))
		}
	case "FL":
		if len(b) >= 4 {
			return fmt.Sprint(math.Float32frombits(binary.LittleEndian.Uint32(b)))
		}
	case "FD":
		if len(b) >= 8 {
			return fmt.Sprint(math.Float64frombits(binary.LittleEndian.Uint64(b)))
		}
	}
	return strings.TrimRight(string(b), " \x00")
}

var dicomCompression = map[string]string{
	"1.2.840.10008.1.2":       "none",
	"1.2.840.10008.1.2.1":     "none",
	"1.2.840.10008.1.2.4.50":  "jpeg",
	"1.2.840.10008.1.2.4.51":  "jpeg",
	"1.2.840.10008.1.2.4.57":  "jpeg-lossless",
	"1.2.840.10008.1.2.4.70":  "jpeg-lossless",
	"1.2.840.10008.1.2.4.80":  "jpeg-ls",
	"1.2.840.10008.1.2.4.81":  "jpeg-ls",
	"1.2.840.10008.1.2.4.90":  "jpeg2000",
	"1.2.840.10008.1.2.4.91":  "jpeg2000",
	"1.2.840.10008.1.2.4.201": "htj2k",
	"1.2.840.10008.1.2.4.202": "htj2k",
	"1.2.840.10008.1.2.4.203": "htj2k",
	"1.2.840.10008.1.2.4.110": "jpegxl",
	"1.2.840.10008.1.2.4.111": "jpegxl",
	"1.2.840.10008.1.2.4.112": "jpegxl",
	"1.2.840.10008.1.2.5":     "rle",
}

func dicomInfo(v map[uint32]string) *Info {
	info := &Info{
		Format:        "dicom-wsi",
		Vendor:        v[0x00080070],
		ScannerModel:  v[0x00081090],
		ScannerSerial: v[0x00181000],
		Software:      v[0x00181020],
		Width:         int64(parseFloat(v[0x00480006])),
		Height:        int64(parseFloat(v[0x00480007])),
		Levels:        1, // each DICOM file is one level; group by SeriesUID for the slide
		Tiled:         true,
		StudyUID:      v[0x0020000D],
		SeriesUID:     v[0x0020000E],
		Extra:         map[string]string{},
	}
	ts := v[0x00020010]
	info.Compression = dicomCompression[ts]
	if info.Compression == "" && ts != "" {
		info.Compression = ts
	}
	if dt := v[0x0008002A]; dt != "" {
		info.AcquiredAt = dt
	} else {
		info.AcquiredAt = v[0x00080022]
	}
	// PixelSpacing is "row\column" spacing in mm.
	if ps := v[0x00280030]; ps != "" {
		parts := strings.Split(ps, `\`)
		y := parseFloat(parts[0]) * 1000
		x := y
		if len(parts) > 1 {
			x = parseFloat(parts[1]) * 1000
		}
		if plausibleMPP(x) && plausibleMPP(y) {
			info.MPPX, info.MPPY = x, y
		}
	}
	if info.MPPX == 0 && info.Width > 0 && info.Height > 0 {
		x := parseFloat(v[0x00480001]) * 1000 / float64(info.Width)
		y := parseFloat(v[0x00480002]) * 1000 / float64(info.Height)
		if plausibleMPP(x) {
			info.MPPX, info.MPPY = x, y
		}
	}
	if m := parseFloat(v[0x00480112]); m > 0 {
		info.Magnification = m
	}
	for tag, key := range map[uint32]string{
		0x00080008: "image_type", 0x00080018: "sop_instance_uid", 0x00400512: "container_id",
		0x00020010: "transfer_syntax",
	} {
		if s := v[tag]; s != "" {
			info.Extra["dicom."+key] = s
		}
	}
	return info
}
