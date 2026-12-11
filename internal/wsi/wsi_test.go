package wsi

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math"
	"testing"
)

func inspect(t *testing.T, b []byte) *Info {
	t.Helper()
	info, err := Inspect(bytes.NewReader(b), int64(len(b)))
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	return info
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-3 }

func TestAperioSVS(t *testing.T) {
	desc := "Aperio Image Library v12.0.15 \r\n46000x32914 [0,100 46000x32914] (240x240) JPEG/RGB Q=70" +
		"|AppMag = 40|StripeWidth = 2040|ScanScope ID = SS7458|Filename = 1234|Date = 07/16/21|Time = 10:21:13|MPP = 0.2527"
	b := buildTIFF(
		[]tTag{longTag(256, 46000), longTag(257, 32914), shortTag(259, 7), asciiTag(270, desc), shortTag(322, 240)},
		[]tTag{longTag(256, 1024), longTag(257, 732), shortTag(259, 7)}, // thumbnail (stripped)
		[]tTag{longTag(256, 11500), longTag(257, 8228), shortTag(259, 7), shortTag(322, 240)},
		[]tTag{longTag(256, 600), longTag(257, 400), shortTag(259, 5)}, // label
	)
	i := inspect(t, b)
	if i.Format != "aperio-svs" || i.Vendor != "Leica Aperio" || i.ScannerModel != "ScanScope" {
		t.Errorf("format/vendor/model = %q/%q/%q", i.Format, i.Vendor, i.ScannerModel)
	}
	if i.ScannerSerial != "SS7458" || i.Magnification != 40 || i.MagEstimated || !near(i.MPPX, 0.2527) {
		t.Errorf("serial=%q mag=%v est=%v mpp=%v", i.ScannerSerial, i.Magnification, i.MagEstimated, i.MPPX)
	}
	if i.Width != 46000 || i.Height != 32914 || i.Levels != 2 || !i.Tiled || i.Compression != "jpeg" {
		t.Errorf("w=%d h=%d levels=%d tiled=%v comp=%q", i.Width, i.Height, i.Levels, i.Tiled, i.Compression)
	}
	if i.AcquiredAt != "07/16/21 10:21:13" || i.Software != "Aperio Image Library v12.0.15" {
		t.Errorf("acquired=%q software=%q", i.AcquiredAt, i.Software)
	}
}

func TestAperioGT450(t *testing.T) {
	desc := "Aperio Leica Biosystems GT450 v1.0.1\r\n...|AppMag = 40|MPP = 0.263|ScanScope ID = 12345"
	i := inspect(t, buildTIFF([]tTag{longTag(256, 100), longTag(257, 100), asciiTag(270, desc), shortTag(322, 256)}))
	if i.ScannerModel != "GT450" || i.ScannerSerial != "12345" {
		t.Errorf("model=%q serial=%q", i.ScannerModel, i.ScannerSerial)
	}
}

func TestNDPI(t *testing.T) {
	base := func(w, h uint32, mag float32) []tTag {
		return []tTag{longTag(256, w), longTag(257, h), shortTag(259, 7), asciiTag(271, "Hamamatsu"),
			asciiTag(272, "C13210"), rationalTag(282, 22075, 1), rationalTag(283, 22075, 1), shortTag(296, 3),
			longTag(65420, 1), floatTag(65421, mag), asciiTag(65442, "SN-0042")}
	}
	b := buildTIFF(base(90000, 60000, 20), base(22500, 15000, 20), base(1500, 600, -1))
	i := inspect(t, b)
	if i.Format != "hamamatsu-ndpi" || i.Vendor != "Hamamatsu" || i.ScannerModel != "C13210" || i.ScannerSerial != "SN-0042" {
		t.Errorf("got %+v", i)
	}
	if i.Magnification != 20 || i.MagEstimated || !near(i.MPPX, 10000.0/22075) || i.Levels != 2 {
		t.Errorf("mag=%v est=%v mpp=%v levels=%d", i.Magnification, i.MagEstimated, i.MPPX, i.Levels)
	}
	if i.Width != 90000 || i.Height != 60000 {
		t.Errorf("w=%d h=%d", i.Width, i.Height)
	}
}

func TestOMETIFF(t *testing.T) {
	xml := `<?xml version="1.0" encoding="UTF-8"?>
<OME xmlns="http://www.openmicroscopy.org/Schemas/OME/2016-06">
 <Instrument ID="Instrument:0">
  <Microscope Manufacturer="Zeiss" Model="Axioscan 7" SerialNumber="AX7-99"/>
  <Objective ID="Objective:0" NominalMagnification="20"/>
 </Instrument>
 <Image ID="Image:0" Name="macro"><Pixels SizeX="1000" SizeY="500" PhysicalSizeX="10" PhysicalSizeY="10"/></Image>
 <Image ID="Image:1" Name="slide"><AcquisitionDate>2024-03-01T10:00:00</AcquisitionDate>
  <Pixels SizeX="80000" SizeY="60000" PhysicalSizeX="325" PhysicalSizeXUnit="nm" PhysicalSizeY="325" PhysicalSizeYUnit="nm"/></Image>
</OME>`
	subIFDs := tTag{330, 4, 3, make([]byte, 12)}
	i := inspect(t, buildTIFF([]tTag{longTag(256, 80000), longTag(257, 60000), asciiTag(270, xml), shortTag(322, 512), subIFDs}))
	if i.Format != "ome-tiff" || i.Vendor != "Zeiss" || i.ScannerModel != "Axioscan 7" || i.ScannerSerial != "AX7-99" {
		t.Errorf("got %+v", i)
	}
	if i.Magnification != 20 || !near(i.MPPX, 0.325) || i.Levels != 4 || i.Width != 80000 || i.AcquiredAt == "" {
		t.Errorf("mag=%v mpp=%v levels=%d w=%d acq=%q", i.Magnification, i.MPPX, i.Levels, i.Width, i.AcquiredAt)
	}
}

func TestBigTIFFGenericEstimatesMagnification(t *testing.T) {
	// BigTIFF, one IFD, values inline: width, height, tile width, resolution unit cm, xres 40000 px/cm.
	var b []byte
	b = append(b, "II+\x00"...)
	b = binary.LittleEndian.AppendUint16(b, 8)
	b = binary.LittleEndian.AppendUint16(b, 0)
	b = binary.LittleEndian.AppendUint64(b, 16)
	entry := func(tag, typ uint16, count uint64, val []byte) {
		b = binary.LittleEndian.AppendUint16(b, tag)
		b = binary.LittleEndian.AppendUint16(b, typ)
		b = binary.LittleEndian.AppendUint64(b, count)
		v := make([]byte, 8)
		copy(v, val)
		b = append(b, v...)
	}
	rat := binary.LittleEndian.AppendUint32(binary.LittleEndian.AppendUint32(nil, 40000), 1)
	b = binary.LittleEndian.AppendUint64(b, 6)
	entry(256, 16, 1, binary.LittleEndian.AppendUint64(nil, 100000))
	entry(257, 16, 1, binary.LittleEndian.AppendUint64(nil, 80000))
	entry(282, 5, 1, rat)
	entry(283, 5, 1, rat)
	entry(296, 3, 1, binary.LittleEndian.AppendUint16(nil, 3))
	entry(322, 3, 1, binary.LittleEndian.AppendUint16(nil, 256))
	b = binary.LittleEndian.AppendUint64(b, 0)

	i := inspect(t, b)
	if i.Format != "generic-tiff" || i.Width != 100000 || !near(i.MPPX, 0.25) {
		t.Errorf("format=%q w=%d mpp=%v", i.Format, i.Width, i.MPPX)
	}
	if i.Magnification != 40 || !i.MagEstimated || i.Extra["bigtiff"] != "true" {
		t.Errorf("mag=%v est=%v extra=%v", i.Magnification, i.MagEstimated, i.Extra)
	}
}

func TestBigTIFFHugeCountDoesNotPanic(t *testing.T) {
	// count 2^61 with 8-byte RATIONALs wraps count*size to 0 without a guard.
	var b []byte
	le := binary.LittleEndian
	b = append(b, "II+\x00"...)
	b = le.AppendUint16(b, 8)
	b = le.AppendUint16(b, 0)
	b = le.AppendUint64(b, 16)
	b = le.AppendUint64(b, 3)
	for _, e := range []struct {
		tag, typ uint16
		count    uint64
		val      uint64
	}{{256, 16, 1, 1000}, {257, 16, 1, 800}, {282, 5, 1 << 61, 0}} {
		b = le.AppendUint16(b, e.tag)
		b = le.AppendUint16(b, e.typ)
		b = le.AppendUint64(b, e.count)
		b = le.AppendUint64(b, e.val)
	}
	b = le.AppendUint64(b, 0)
	if _, err := Inspect(bytes.NewReader(b), int64(len(b))); err != nil && !errors.Is(err, ErrNotWSI) {
		t.Logf("Inspect: %v", err) // any result but a panic is fine
	}
}

func TestPlainTIFFIgnoresDPI(t *testing.T) {
	i := inspect(t, buildTIFF([]tTag{longTag(256, 640), longTag(257, 480), rationalTag(282, 72, 1), rationalTag(283, 72, 1), shortTag(296, 2)}))
	if i.MPPX != 0 || i.Magnification != 0 {
		t.Errorf("72 dpi photo should have no mpp/mag, got mpp=%v mag=%v", i.MPPX, i.Magnification)
	}
}

func TestDICOMWSI(t *testing.T) {
	i := inspect(t, buildDICOM("SM"))
	if i.Format != "dicom-wsi" || i.Vendor != "Leica Biosystems" || i.ScannerModel != "Aperio GT 450" || i.ScannerSerial != "GT450-001" {
		t.Errorf("got %+v", i)
	}
	if i.Width != 100000 || i.Height != 80000 || !near(i.MPPX, 0.25) || i.Magnification != 40 || i.MagEstimated {
		t.Errorf("w=%d h=%d mpp=%v mag=%v est=%v", i.Width, i.Height, i.MPPX, i.Magnification, i.MagEstimated)
	}
	if i.SeriesUID != "1.2.3.4" || i.StudyUID != "1.2.3" || i.Compression != "none" {
		t.Errorf("series=%q study=%q comp=%q", i.SeriesUID, i.StudyUID, i.Compression)
	}
	if i.Extra["dicom.image_type"] != `ORIGINAL\PRIMARY\VOLUME\NONE` {
		t.Errorf("image type = %q", i.Extra["dicom.image_type"])
	}
}

func TestDICOMNonSlideIsSkipped(t *testing.T) {
	b := buildDICOM("CT")
	if _, err := Inspect(bytes.NewReader(b), int64(len(b))); !errors.Is(err, ErrNotWSI) {
		t.Fatalf("want ErrNotWSI, got %v", err)
	}
}

func TestNotASlide(t *testing.T) {
	for _, b := range [][]byte{[]byte("hello world, this is text"), {}, []byte("II*")} {
		if _, err := Inspect(bytes.NewReader(b), int64(len(b))); !errors.Is(err, ErrNotWSI) {
			t.Errorf("%q: want ErrNotWSI, got %v", b, err)
		}
	}
}

func TestTruncatedTIFFIsError(t *testing.T) {
	b := buildTIFF([]tTag{longTag(256, 1), longTag(257, 1)})
	b = b[:12]
	_, err := Inspect(bytes.NewReader(b), int64(len(b)))
	if err == nil || errors.Is(err, ErrNotWSI) {
		t.Fatalf("want a parse error, got %v", err)
	}
}

func TestEstimateMagnification(t *testing.T) {
	for mpp, want := range map[float64]float64{0.25: 40, 0.2527: 40, 0.5: 20, 0.46: 20, 1.0: 10, 0.17: 60, 50: 0} {
		if got := EstimateMagnification(mpp); got != want {
			t.Errorf("EstimateMagnification(%v) = %v, want %v", mpp, got, want)
		}
	}
}
