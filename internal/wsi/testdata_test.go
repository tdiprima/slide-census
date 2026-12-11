package wsi

import (
	"bytes"
	"encoding/binary"
	"math"
	"sort"
)

// Builders for small synthetic slide files used by tests in this and other packages.

type tTag struct {
	id    uint16
	typ   uint16
	count uint32
	data  []byte
}

func asciiTag(id uint16, s string) tTag {
	b := append([]byte(s), 0)
	return tTag{id, 2, uint32(len(b)), b}
}

func longTag(id uint16, v uint32) tTag {
	b := make([]byte, 4)
	binary.LittleEndian.PutUint32(b, v)
	return tTag{id, 4, 1, b}
}

func shortTag(id uint16, v uint16) tTag {
	b := make([]byte, 2)
	binary.LittleEndian.PutUint16(b, v)
	return tTag{id, 3, 1, b}
}

func rationalTag(id uint16, num, den uint32) tTag {
	b := make([]byte, 8)
	binary.LittleEndian.PutUint32(b, num)
	binary.LittleEndian.PutUint32(b[4:], den)
	return tTag{id, 5, 1, b}
}

func floatTag(id uint16, f float32) tTag {
	b := make([]byte, 4)
	binary.LittleEndian.PutUint32(b, math.Float32bits(f))
	return tTag{id, 11, 1, b}
}

// buildTIFF writes a classic little-endian TIFF with the given directories.
func buildTIFF(ifds ...[]tTag) []byte {
	buf := []byte("II*\x00\x00\x00\x00\x00")
	nextPos := 4
	pad := func() {
		if len(buf)%2 == 1 {
			buf = append(buf, 0)
		}
	}
	for _, tags := range ifds {
		sort.Slice(tags, func(i, j int) bool { return tags[i].id < tags[j].id })
		offs := make([]uint32, len(tags))
		for i, t := range tags {
			if len(t.data) > 4 {
				pad()
				offs[i] = uint32(len(buf))
				buf = append(buf, t.data...)
			}
		}
		pad()
		binary.LittleEndian.PutUint32(buf[nextPos:], uint32(len(buf)))
		buf = binary.LittleEndian.AppendUint16(buf, uint16(len(tags)))
		for i, t := range tags {
			buf = binary.LittleEndian.AppendUint16(buf, t.id)
			buf = binary.LittleEndian.AppendUint16(buf, t.typ)
			buf = binary.LittleEndian.AppendUint32(buf, t.count)
			v := make([]byte, 4)
			if len(t.data) > 4 {
				binary.LittleEndian.PutUint32(v, offs[i])
			} else {
				copy(v, t.data)
			}
			buf = append(buf, v...)
		}
		nextPos = len(buf)
		buf = append(buf, 0, 0, 0, 0)
	}
	return buf
}

// --- DICOM (explicit VR little endian) ---

func dcmEl(group, elem uint16, vr string, val []byte) []byte {
	if len(val)%2 == 1 {
		pad := byte(' ')
		if vr == "UI" || vr == "OB" {
			pad = 0
		}
		val = append(val, pad)
	}
	var b bytes.Buffer
	binary.Write(&b, binary.LittleEndian, group)
	binary.Write(&b, binary.LittleEndian, elem)
	b.WriteString(vr)
	if dcmLongVR[vr] {
		b.Write([]byte{0, 0})
		binary.Write(&b, binary.LittleEndian, uint32(len(val)))
	} else {
		binary.Write(&b, binary.LittleEndian, uint16(len(val)))
	}
	b.Write(val)
	return b.Bytes()
}

func dcmStr(group, elem uint16, vr, s string) []byte { return dcmEl(group, elem, vr, []byte(s)) }

func dcmUL(group, elem uint16, v uint32) []byte {
	return dcmEl(group, elem, "UL", binary.LittleEndian.AppendUint32(nil, v))
}

func dcmFL(group, elem uint16, v float32) []byte {
	return dcmEl(group, elem, "FL", binary.LittleEndian.AppendUint32(nil, math.Float32bits(v)))
}

func u16u32(a, b uint16, l uint32) []byte {
	out := binary.LittleEndian.AppendUint16(nil, a)
	out = binary.LittleEndian.AppendUint16(out, b)
	return binary.LittleEndian.AppendUint32(out, l)
}

// dcmSeqUndefined: sequence and items with undefined lengths.
func dcmSeqUndefined(group, elem uint16, items ...[]byte) []byte {
	var b bytes.Buffer
	binary.Write(&b, binary.LittleEndian, group)
	binary.Write(&b, binary.LittleEndian, elem)
	b.WriteString("SQ\x00\x00")
	binary.Write(&b, binary.LittleEndian, uint32(0xFFFFFFFF))
	for _, it := range items {
		b.Write(u16u32(0xFFFE, 0xE000, 0xFFFFFFFF))
		b.Write(it)
		b.Write(u16u32(0xFFFE, 0xE00D, 0))
	}
	b.Write(u16u32(0xFFFE, 0xE0DD, 0))
	return b.Bytes()
}

// dcmSeqDefined: sequence and items with explicit lengths.
func dcmSeqDefined(group, elem uint16, items ...[]byte) []byte {
	var body bytes.Buffer
	for _, it := range items {
		body.Write(u16u32(0xFFFE, 0xE000, uint32(len(it))))
		body.Write(it)
	}
	var b bytes.Buffer
	binary.Write(&b, binary.LittleEndian, group)
	binary.Write(&b, binary.LittleEndian, elem)
	b.WriteString("SQ\x00\x00")
	binary.Write(&b, binary.LittleEndian, uint32(body.Len()))
	b.Write(body.Bytes())
	return b.Bytes()
}

func cat(parts ...[]byte) []byte { return bytes.Join(parts, nil) }

func buildDICOM(modality string) []byte {
	return cat(
		make([]byte, 128), []byte("DICM"),
		dcmStr(0x0002, 0x0010, "UI", "1.2.840.10008.1.2.1"),
		dcmStr(0x0008, 0x0008, "CS", `ORIGINAL\PRIMARY\VOLUME\NONE`),
		dcmStr(0x0008, 0x0060, "CS", modality),
		dcmStr(0x0008, 0x0070, "LO", "Leica Biosystems"),
		dcmStr(0x0008, 0x1090, "LO", "Aperio GT 450"),
		dcmStr(0x0018, 0x1000, "LO", "GT450-001"),
		dcmStr(0x0020, 0x000D, "UI", "1.2.3"),
		dcmStr(0x0020, 0x000E, "UI", "1.2.3.4"),
		dcmFL(0x0048, 0x0001, 25.0),
		dcmFL(0x0048, 0x0002, 20.0),
		dcmUL(0x0048, 0x0006, 100000),
		dcmUL(0x0048, 0x0007, 80000),
		dcmSeqDefined(0x0048, 0x0105, cat(dcmStr(0x0048, 0x0112, "DS", "40"))),
		dcmSeqUndefined(0x5200, 0x9229,
			cat(dcmSeqDefined(0x0028, 0x9110, cat(dcmStr(0x0028, 0x0030, "DS", `0.00025\0.00025`))))),
		dcmEl(0x7FE0, 0x0010, "OB", []byte{1, 2, 3, 4}),
	)
}
