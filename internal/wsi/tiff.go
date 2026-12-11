package wsi

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
)

// Minimal TIFF / BigTIFF directory reader. It reads only IFD entries and the
// tag values we ask for, so it is cheap even on 10+ GB files.

const (
	maxIFDs       = 512
	maxIFDEntries = 4096
	maxValueBytes = 64 << 20 // OME-XML descriptions can be large
)

const (
	tagNewSubfileType = 254
	tagImageWidth     = 256
	tagImageLength    = 257
	tagCompression    = 259
	tagImageDesc      = 270
	tagMake           = 271
	tagModel          = 272
	tagXResolution    = 282
	tagYResolution    = 283
	tagResolutionUnit = 296
	tagSoftware       = 305
	tagDateTime       = 306
	tagTileWidth      = 322
	tagSubIFDs        = 330
	tagXMP            = 700
	tagNDPIFormat     = 65420
	tagNDPIMag        = 65421 // objective magnification; -1 for macro image
	tagNDPISerial     = 65442
)

var tiffTypeSize = map[uint16]uint64{
	1: 1, 2: 1, 3: 2, 4: 4, 5: 8, 6: 1, 7: 1, 8: 2, 9: 4, 10: 8, 11: 4, 12: 8, 13: 4, 16: 8, 17: 8, 18: 8,
}

type tiffFile struct {
	r    io.ReaderAt
	size int64
	bo   binary.ByteOrder
	big  bool
	ndpi bool // Hamamatsu NDPI: classic TIFF with 64-bit offset extensions
	ifds []*ifd
}

type tiffEntry struct {
	typ    uint16
	count  uint64
	inline []byte // the raw 4- or 8-byte value/offset field
}

type ifd struct {
	t       *tiffFile
	offset  uint64
	entries map[uint16]tiffEntry
}

func readFull(r io.ReaderAt, off int64, n int) ([]byte, error) {
	b := make([]byte, n)
	got, err := r.ReadAt(b, off)
	if got == n {
		return b, nil
	}
	if err == nil || err == io.EOF {
		err = io.ErrUnexpectedEOF
	}
	return nil, err
}

func parseTIFF(r io.ReaderAt, size int64) (*tiffFile, error) {
	hdr, err := readFull(r, 0, 8)
	if err != nil {
		return nil, err
	}
	t := &tiffFile{r: r, size: size}
	switch string(hdr[:2]) {
	case "II":
		t.bo = binary.LittleEndian
	case "MM":
		t.bo = binary.BigEndian
	default:
		return nil, ErrNotWSI
	}
	var first uint64
	switch t.bo.Uint16(hdr[2:]) {
	case 42:
		first = uint64(t.bo.Uint32(hdr[4:]))
	case 43:
		t.big = true
		h2, err := readFull(r, 8, 8)
		if err != nil {
			return nil, err
		}
		first = t.bo.Uint64(h2)
	default:
		return nil, ErrNotWSI
	}

	seen := map[uint64]bool{}
	for off := first; off != 0 && len(t.ifds) < maxIFDs && !seen[off]; {
		seen[off] = true
		d, next, err := t.readIFD(off)
		if err != nil {
			if len(t.ifds) == 0 {
				return nil, fmt.Errorf("tiff: first IFD: %w", err)
			}
			break // tolerate a damaged chain after the first directory
		}
		t.ifds = append(t.ifds, d)
		off = next
	}
	if len(t.ifds) == 0 {
		return nil, errors.New("tiff: no image directories")
	}
	return t, nil
}

func (t *tiffFile) readIFD(off uint64) (*ifd, uint64, error) {
	if off >= uint64(t.size) {
		return nil, 0, fmt.Errorf("IFD offset %d beyond end of file", off)
	}
	countSize, entrySize, valSize := 2, 12, 4
	if t.big {
		countSize, entrySize, valSize = 8, 20, 8
	}
	cb, err := readFull(t.r, int64(off), countSize)
	if err != nil {
		return nil, 0, err
	}
	var n uint64
	if t.big {
		n = t.bo.Uint64(cb)
	} else {
		n = uint64(t.bo.Uint16(cb))
	}
	if n == 0 || n > maxIFDEntries {
		return nil, 0, fmt.Errorf("implausible IFD entry count %d", n)
	}
	body, err := readFull(t.r, int64(off)+int64(countSize), int(n)*entrySize)
	if err != nil {
		return nil, 0, err
	}
	d := &ifd{t: t, offset: off, entries: make(map[uint16]tiffEntry, n)}
	for i := 0; i < int(n); i++ {
		e := body[i*entrySize : (i+1)*entrySize]
		tag := t.bo.Uint16(e[0:])
		te := tiffEntry{typ: t.bo.Uint16(e[2:])}
		if t.big {
			te.count = t.bo.Uint64(e[4:])
			te.inline = e[12:20]
		} else {
			te.count = uint64(t.bo.Uint32(e[4:]))
			te.inline = e[8:12]
		}
		d.entries[tag] = te
	}
	if _, ok := d.entries[tagNDPIFormat]; ok && !t.big {
		t.ndpi = true
	}

	nextPos := int64(off) + int64(countSize) + int64(n)*int64(entrySize)
	var next uint64
	if nb, err := readFull(t.r, nextPos, valSize); err == nil {
		if t.big {
			next = t.bo.Uint64(nb)
		} else {
			next = uint64(t.bo.Uint32(nb))
		}
	}
	// NDPI stores the high 32 bits of the next-IFD offset after the classic
	// 4-byte field. Use them only when the result lands inside the file.
	if t.ndpi {
		if hb, err := readFull(t.r, nextPos+4, 4); err == nil {
			if cand := next | uint64(t.bo.Uint32(hb))<<32; cand != next && cand < uint64(t.size) {
				next = cand
			}
		}
	}
	return d, next, nil
}

func (d *ifd) has(tag uint16) bool { _, ok := d.entries[tag]; return ok }

// value returns the raw bytes of a tag's value.
func (d *ifd) value(tag uint16) ([]byte, tiffEntry, bool) {
	e, ok := d.entries[tag]
	if !ok {
		return nil, e, false
	}
	ts := tiffTypeSize[e.typ]
	if ts == 0 || e.count == 0 {
		return nil, e, false
	}
	if e.count > maxValueBytes/ts { // check before multiplying: a huge BigTIFF count wraps to a small n
		return nil, e, false
	}
	n := e.count * ts
	if n <= uint64(len(e.inline)) {
		return e.inline[:n], e, true
	}
	t := d.t
	var off uint64
	if t.big {
		off = t.bo.Uint64(e.inline)
	} else {
		off = uint64(t.bo.Uint32(e.inline))
		// NDPI files over 4 GB keep only the low 32 bits of value offsets;
		// borrow the high bits from the directory's own offset.
		if t.ndpi && d.offset > math.MaxUint32 {
			cand := off | d.offset&^uint64(math.MaxUint32)
			if cand+n > uint64(t.size) && cand >= 1<<32 {
				cand -= 1 << 32
			}
			off = cand
		}
	}
	if n > uint64(t.size) || off > uint64(t.size)-n { // off+n could wrap
		return nil, e, false
	}
	b, err := readFull(t.r, int64(off), int(n))
	if err != nil {
		return nil, e, false
	}
	return b, e, true
}

func (d *ifd) str(tag uint16) string {
	b, _, ok := d.value(tag)
	if !ok {
		return ""
	}
	return strings.TrimSpace(strings.TrimRight(string(b), "\x00"))
}

// num returns the first value of a numeric tag as float64.
func (d *ifd) num(tag uint16) (float64, bool) {
	b, e, ok := d.value(tag)
	if !ok {
		return 0, false
	}
	bo := d.t.bo
	switch e.typ {
	case 1, 7:
		return float64(b[0]), true
	case 6:
		return float64(int8(b[0])), true
	case 3:
		return float64(bo.Uint16(b)), true
	case 8:
		return float64(int16(bo.Uint16(b))), true
	case 4, 13:
		return float64(bo.Uint32(b)), true
	case 9:
		return float64(int32(bo.Uint32(b))), true
	case 16, 18:
		return float64(bo.Uint64(b)), true
	case 17:
		return float64(int64(bo.Uint64(b))), true
	case 5:
		den := bo.Uint32(b[4:])
		if den == 0 {
			return 0, false
		}
		return float64(bo.Uint32(b)) / float64(den), true
	case 10:
		den := int32(bo.Uint32(b[4:]))
		if den == 0 {
			return 0, false
		}
		return float64(int32(bo.Uint32(b))) / float64(den), true
	case 11:
		return float64(math.Float32frombits(bo.Uint32(b))), true
	case 12:
		return math.Float64frombits(bo.Uint64(b)), true
	}
	return 0, false
}

func (d *ifd) int(tag uint16) int64 {
	v, _ := d.num(tag)
	return int64(v)
}

// mpp derives microns-per-pixel from XResolution/YResolution.
func (d *ifd) mpp() (x, y float64) {
	unit := d.int(tagResolutionUnit)
	if unit == 0 {
		unit = 2 // TIFF default: inch
	}
	var perUnit float64
	switch unit {
	case 2:
		perUnit = 25400
	case 3:
		perUnit = 10000
	default:
		return 0, 0
	}
	if xr, ok := d.num(tagXResolution); ok && xr > 0 {
		x = perUnit / xr
	}
	if yr, ok := d.num(tagYResolution); ok && yr > 0 {
		y = perUnit / yr
	}
	if !plausibleMPP(x) || !plausibleMPP(y) {
		return 0, 0
	}
	// Plain TIFFs often carry a 72/96/300 dpi placeholder; that is not a slide resolution.
	if unit == 2 && x > 20 {
		return 0, 0
	}
	return x, y
}

var compressionNames = map[int64]string{
	1: "none", 5: "lzw", 6: "jpeg-old", 7: "jpeg", 8: "deflate", 32946: "deflate",
	33003: "jpeg2000-ycbcr", 33004: "jpeg2000", 33005: "jpeg2000-rgb", 34712: "jpeg2000",
	50000: "zstd", 50001: "webp", 50002: "jpegxl",
}

func compressionName(c int64) string {
	if c == 0 {
		return ""
	}
	if s, ok := compressionNames[c]; ok {
		return s
	}
	return fmt.Sprintf("tiff-%d", c)
}

func fromTIFF(t *tiffFile) *Info {
	d0 := t.ifds[0]
	info := &Info{
		Format:       "generic-tiff",
		Vendor:       d0.str(tagMake),
		ScannerModel: d0.str(tagModel),
		Software:     d0.str(tagSoftware),
		AcquiredAt:   d0.str(tagDateTime),
		Compression:  compressionName(d0.int(tagCompression)),
		Tiled:        d0.has(tagTileWidth),
		Extra:        map[string]string{},
	}
	// Full-resolution image = largest directory.
	var best *ifd
	for _, d := range t.ifds {
		w, h := d.int(tagImageWidth), d.int(tagImageLength)
		if w*h > info.Width*info.Height {
			info.Width, info.Height, best = w, h, d
		}
	}
	if best != nil {
		info.MPPX, info.MPPY = best.mpp()
		info.Tiled = best.has(tagTileWidth)
		info.Compression = compressionName(best.int(tagCompression))
	}
	tiled := 0
	for _, d := range t.ifds {
		if d.has(tagTileWidth) {
			tiled++
		}
	}
	info.Levels = max(tiled, 1)
	if t.big {
		info.Extra["bigtiff"] = "true"
	}

	desc := d0.str(tagImageDesc)
	lowerMake := strings.ToLower(info.Vendor)
	switch {
	case strings.HasPrefix(desc, "Aperio"):
		parseAperio(info, desc)
	case t.ndpi || strings.Contains(lowerMake, "hamamatsu"):
		parseNDPI(info, t)
	case strings.Contains(desc, "<OME"):
		parseOME(info, desc, d0)
	case strings.HasPrefix(info.Software, "Philips"):
		info.Format = "philips-tiff"
		info.Vendor = "Philips"
	default:
		if xmp := d0.str(tagXMP); strings.Contains(xmp, "iScan") {
			parseVentana(info, xmp)
		} else if xmp := findXMP(t); strings.Contains(xmp, "iScan") {
			parseVentana(info, xmp)
		}
	}
	return info
}

func findXMP(t *tiffFile) string {
	for _, d := range t.ifds {
		if d.has(tagXMP) {
			return d.str(tagXMP)
		}
	}
	return ""
}

// parseAperio reads the pipe-delimited ImageDescription written by Aperio /
// Leica scanners, e.g.
//
//	Aperio Image Library v12.0.15\r\n46000x32914 [...] JPEG/RGB Q=70|AppMag = 40|MPP = 0.2527|ScanScope ID = SS7458|...
func parseAperio(info *Info, desc string) {
	info.Format = "aperio-svs"
	info.Vendor = "Leica Aperio"
	parts := strings.Split(desc, "|")
	first := strings.TrimSpace(strings.SplitN(strings.ReplaceAll(parts[0], "\r", "\n"), "\n", 2)[0])
	if first != "" {
		info.Software = first
	}
	info.ScannerModel = "ScanScope"
	up := strings.ToUpper(desc)
	if strings.Contains(up, "GT450") || strings.Contains(up, "GT 450") {
		info.ScannerModel = "GT450"
	}
	var date, tm string
	for _, p := range parts[1:] {
		k, v, ok := strings.Cut(p, "=")
		if !ok {
			continue
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		info.Extra["aperio."+k] = v
		switch k {
		case "AppMag":
			info.Magnification = parseFloat(v)
		case "MPP":
			if m := parseFloat(v); plausibleMPP(m) {
				info.MPPX, info.MPPY = m, m
			}
		case "ScanScope ID":
			info.ScannerSerial = v
		case "ScannerType", "Scanner Type":
			info.ScannerModel = v
		case "Date":
			date = v
		case "Time":
			tm = v
		}
	}
	if date != "" {
		info.AcquiredAt = strings.TrimSpace(date + " " + tm)
	}
}

func parseNDPI(info *Info, t *tiffFile) {
	d0 := t.ifds[0]
	info.Format = "hamamatsu-ndpi"
	if info.Vendor == "" {
		info.Vendor = "Hamamatsu"
	}
	if m, ok := d0.num(tagNDPIMag); ok && m > 0 {
		info.Magnification = m
	}
	if s := d0.str(tagNDPISerial); s != "" {
		info.ScannerSerial = s
	}
	levels := 0
	for _, d := range t.ifds {
		if m, ok := d.num(tagNDPIMag); ok && m > 0 {
			levels++
		}
	}
	info.Levels = max(levels, 1)
}

func parseVentana(info *Info, xmp string) {
	info.Format = "ventana-bif"
	info.Vendor = "Roche Ventana"
	if v := xmlAttr(xmp, "Magnification"); v != "" {
		info.Magnification = parseFloat(v)
	}
	if v := xmlAttr(xmp, "ScanRes"); v != "" {
		if m := parseFloat(v); plausibleMPP(m) {
			info.MPPX, info.MPPY = m, m
		}
	}
	if v := xmlAttr(xmp, "UnitNumber"); v != "" {
		info.ScannerSerial = v
	}
	if v := xmlAttr(xmp, "ScannerModel"); v != "" {
		info.ScannerModel = v
	}
}

// xmlAttr finds name="value" anywhere in s (good enough for flat XMP blobs).
func xmlAttr(s, name string) string {
	i := strings.Index(s, " "+name+"=\"")
	if i < 0 {
		return ""
	}
	rest := s[i+len(name)+3:]
	j := strings.IndexByte(rest, '"')
	if j < 0 {
		return ""
	}
	return rest[:j]
}
