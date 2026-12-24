package media

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// TIFF tags read here. An EXIF block is a TIFF structure, so the orientation of
// a JPEG and of a WebP is read by the same code as that of a TIFF.
const (
	tagNewSubfileType = 254
	tagPhotometric    = 262
	tagMake           = 271
	tagOrientation    = 274
	tagPlanarConfig   = 284
	tagTileWidth      = 322
	tagTileLength     = 323
	tagSubIFDs        = 330
	tagDNGVersion     = 50706

	photometricCFA       = 32803
	photometricLinearRaw = 34892
)

var errBadTIFF = errors.New("media: malformed TIFF directory")

// ifd is the first image file directory of a TIFF structure: for each tag, the
// first value of a SHORT or LONG entry (0 for other types).
type ifd struct {
	tags map[uint16]uint32
	cr2  bool
}

// readIFD reads the first directory only. Its cost is bounded by the 16-bit
// entry count: under 800 KiB. A directory that cannot be read is nil, so that
// it cannot be taken for one without tags.
func readIFD(r io.ReaderAt) (*ifd, error) {
	var hdr [10]byte
	n, _ := r.ReadAt(hdr[:], 0)
	if n < 8 {
		return nil, errBadTIFF
	}
	var order binary.ByteOrder
	switch string(hdr[:4]) {
	case "II*\x00":
		order = binary.LittleEndian
	case "MM\x00*":
		order = binary.BigEndian
	default:
		return nil, errBadTIFF
	}
	at := int64(order.Uint32(hdr[4:8]))
	var count [2]byte
	if _, err := r.ReadAt(count[:], at); err != nil {
		return nil, errBadTIFF
	}
	entries := make([]byte, 12*int(order.Uint16(count[:])))
	if n, _ := r.ReadAt(entries, at+2); n != len(entries) {
		return nil, errBadTIFF
	}
	d := &ifd{tags: map[uint16]uint32{}, cr2: n == 10 && string(hdr[8:10]) == "CR"}
	for e := entries; len(e) >= 12; e = e[12:] {
		var v uint32
		switch order.Uint16(e[2:]) {
		case 3: // SHORT
			v = uint32(order.Uint16(e[8:]))
		case 4: // LONG
			v = order.Uint32(e[8:])
		}
		d.tags[order.Uint16(e)] = v
	}
	return d, nil
}

// raw refuses a camera RAW file (DNG, NEF, CR2, ARW and their kin). Decoding
// its first directory would hash a thumbnail, and two different photographs
// with near-blank thumbnails would be called duplicates.
func (d ifd) raw() error {
	has := func(tag uint16) bool { _, ok := d.tags[tag]; return ok }
	photometric := d.tags[tagPhotometric]
	if d.cr2 || has(tagDNGVersion) ||
		d.tags[tagNewSubfileType]&1 != 0 ||
		photometric == photometricCFA || photometric == photometricLinearRaw ||
		has(tagSubIFDs) && has(tagMake) {
		return fmt.Errorf("%w: camera RAW, or a TIFF whose first picture is a preview", ErrUnsupportedImage)
	}
	return nil
}

// refuse rejects what must not reach the TIFF decoder.
func (d ifd) refuse(lim Limits) error {
	if err := d.raw(); err != nil {
		return err
	}
	// The decoder ignores this tag and would return a scrambled picture.
	if d.tags[tagPlanarConfig] == 2 {
		return fmt.Errorf("%w: planar TIFF", ErrUnsupportedImage)
	}
	// The decoder sizes a buffer by the tile, which may exceed the picture.
	if w, h := uint64(d.tags[tagTileWidth]), uint64(d.tags[tagTileLength]); h != 0 && w > uint64(lim.MaxPixels)/h {
		return fmt.Errorf("%w: %dx%d pixel tiles", ErrImageTooLarge, w, h)
	}
	return nil
}

func (d ifd) orientation() int {
	if v := d.tags[tagOrientation]; v >= 1 && v <= 8 {
		return int(v)
	}
	return 1
}

func exifOrientation(r io.ReaderAt) int {
	d, err := readIFD(r)
	if err != nil {
		return 1
	}
	return d.orientation()
}

// maxSegments bounds the walk over the segments of a JPEG or the chunks of a
// WebP while looking for EXIF.
const maxSegments = 1 << 12

// jpegOrientation reads the orientation of the Exif APP1 segment, 1 if there is
// none or it cannot be read.
func jpegOrientation(r io.ReaderAt, size int64) int {
	at := int64(2) // after SOI
	var h [10]byte
	for i := 0; i < maxSegments && at+4 <= size; i++ {
		n, _ := r.ReadAt(h[:], at)
		if n < 4 || h[0] != 0xff {
			break
		}
		marker := h[1]
		if marker == 0xff { // fill byte
			at++
			continue
		}
		if marker == 0xda || marker == 0xd9 { // the picture starts
			break
		}
		length := int64(binary.BigEndian.Uint16(h[2:4]))
		if length < 2 {
			break
		}
		if marker == 0xe1 && length >= 8 && n == 10 && string(h[4:10]) == "Exif\x00\x00" {
			return exifOrientation(io.NewSectionReader(r, at+10, length-8))
		}
		at += 2 + length
	}
	return 1
}

// webpOrientation reads the orientation of the EXIF chunk, 1 if there is none.
func webpOrientation(r io.ReaderAt, size int64) int {
	at := int64(12) // after RIFF, size, WEBP
	var h [14]byte
	for i := 0; i < maxSegments && at+8 <= size; i++ {
		n, _ := r.ReadAt(h[:], at)
		if n < 8 {
			break
		}
		length := int64(binary.LittleEndian.Uint32(h[4:8]))
		if string(h[:4]) == "EXIF" {
			start := at + 8
			// Some writers keep the JPEG prefix inside the chunk.
			if n == 14 && length >= 6 && string(h[8:14]) == "Exif\x00\x00" {
				start, length = start+6, length-6
			}
			return exifOrientation(io.NewSectionReader(r, start, length))
		}
		at += 8 + length + length&1
	}
	return 1
}
