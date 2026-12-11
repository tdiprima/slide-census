package wsi

import (
	"encoding/xml"
	"strconv"
	"strings"
)

type omeDoc struct {
	Instruments []struct {
		Microscope struct {
			Manufacturer string `xml:"Manufacturer,attr"`
			Model        string `xml:"Model,attr"`
			SerialNumber string `xml:"SerialNumber,attr"`
		} `xml:"Microscope"`
		Objectives []struct {
			NominalMagnification float64 `xml:"NominalMagnification,attr"`
			Manufacturer         string  `xml:"Manufacturer,attr"`
			Model                string  `xml:"Model,attr"`
		} `xml:"Objective"`
	} `xml:"Instrument"`
	Images []struct {
		Name            string `xml:"Name,attr"`
		AcquisitionDate string `xml:"AcquisitionDate"`
		Pixels          struct {
			SizeX             int64   `xml:"SizeX,attr"`
			SizeY             int64   `xml:"SizeY,attr"`
			PhysicalSizeX     float64 `xml:"PhysicalSizeX,attr"`
			PhysicalSizeY     float64 `xml:"PhysicalSizeY,attr"`
			PhysicalSizeXUnit string  `xml:"PhysicalSizeXUnit,attr"`
			PhysicalSizeYUnit string  `xml:"PhysicalSizeYUnit,attr"`
		} `xml:"Pixels"`
	} `xml:"Image"`
}

func parseOME(info *Info, desc string, d0 *ifd) {
	info.Format = "ome-tiff"
	if n := d0.entries[tagSubIFDs].count; n > 0 {
		info.Levels = 1 + int(n)
	}
	var doc omeDoc
	if err := xml.Unmarshal([]byte(desc), &doc); err != nil {
		info.Extra["ome_xml_error"] = err.Error()
		return
	}
	best := -1
	for i, im := range doc.Images {
		if best < 0 || im.Pixels.SizeX*im.Pixels.SizeY > doc.Images[best].Pixels.SizeX*doc.Images[best].Pixels.SizeY {
			best = i
		}
	}
	if best >= 0 {
		im := doc.Images[best]
		if im.Pixels.SizeX > 0 {
			info.Width, info.Height = im.Pixels.SizeX, im.Pixels.SizeY
		}
		if x := im.Pixels.PhysicalSizeX * unitToMicrons(im.Pixels.PhysicalSizeXUnit); plausibleMPP(x) {
			info.MPPX = x
			info.MPPY = x
			if y := im.Pixels.PhysicalSizeY * unitToMicrons(im.Pixels.PhysicalSizeYUnit); plausibleMPP(y) {
				info.MPPY = y
			}
		}
		if im.AcquisitionDate != "" {
			info.AcquiredAt = im.AcquisitionDate
		}
		info.Extra["ome.images"] = strconv.Itoa(len(doc.Images))
	}
	for _, in := range doc.Instruments {
		m := in.Microscope
		if m.Manufacturer != "" && info.Vendor == "" {
			info.Vendor = m.Manufacturer
		}
		if m.Model != "" && info.ScannerModel == "" {
			info.ScannerModel = m.Model
		}
		if m.SerialNumber != "" && info.ScannerSerial == "" {
			info.ScannerSerial = m.SerialNumber
		}
		for _, o := range in.Objectives {
			if o.NominalMagnification > 0 && info.Magnification == 0 {
				info.Magnification = o.NominalMagnification
			}
		}
	}
}

// unitToMicrons converts an OME length unit to µm (OME default is µm).
func unitToMicrons(u string) float64 {
	switch strings.TrimSpace(u) {
	case "", "µm", "um", "μm", "micron", "microns":
		return 1
	case "nm":
		return 0.001
	case "mm":
		return 1000
	case "cm":
		return 10000
	case "m":
		return 1e6
	}
	return 1
}

func parseFloat(s string) float64 {
	v, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil {
		return 0
	}
	return v
}
