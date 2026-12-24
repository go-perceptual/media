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
	tagNewSubfileType  = 254
	tagOldSubfileType  = 255
	tagBitsPerSample   = 258
	tagCompression     = 259
	tagPhotometric     = 262
	tagStripOffsets    = 273
	tagOrientation     = 274
	tagSamplesPerPixel = 277
	tagRowsPerStrip    = 278
	tagStripByteCounts = 279
	tagPlanarConfig    = 284
	tagTileWidth       = 322
	tagTileLength      = 323
	tagTileOffsets     = 324
	tagTileByteCounts  = 325
	tagSubIFDs         = 330
	tagTIFFEPStandard  = 37398
	tagDNGVersion      = 50706

	photometricCFA       = 32803
	photometricLinearRaw = 34892
)

var errBadTIFF = errors.New("media: malformed TIFF directory")

// ifd is the first image file directory of a TIFF structure: for each tag, the
// first value of a BYTE, SHORT or LONG entry, where x/image/tiff reads it (0
// for other types and for an entry without one).
type ifd struct {
	order   binary.ByteOrder
	tags    map[uint16]uint32
	entries map[uint16][]byte
	cr2     bool
}

// typeSize is the length of a BYTE, SHORT or LONG value, 0 for other types.
func typeSize(kind uint16) int64 {
	switch kind {
	case 1:
		return 1
	case 3:
		return 2
	case 4:
		return 4
	}
	return 0
}

// values reads at most most values of an entry from a file of size bytes, as
// x/image/tiff does: however many more the entry says it holds. It has none when
// those it is to read do not fit in the file.
func (d ifd) values(r io.ReaderAt, size int64, tag uint16, most int64) []uint32 {
	e, ok := d.entries[tag]
	if !ok {
		return nil
	}
	each, count := typeSize(d.order.Uint16(e[2:])), int64(d.order.Uint32(e[4:]))
	n := min(count, most)
	if each == 0 || n*each > max(size, 4) {
		return nil
	}
	raw := e[8:12]
	if count*each > 4 {
		raw = make([]byte, n*each)
		if got, _ := r.ReadAt(raw, int64(d.order.Uint32(e[8:]))); int64(got) != n*each {
			return nil
		}
	}
	v := make([]uint32, n)
	for i := range v {
		v[i] = d.value(d.order.Uint16(e[2:]), raw[int64(i)*each:])
	}
	return v
}

// first is the first value of an entry: in it when all of them fit in its four
// bytes, else where those point.
func (d ifd) first(r io.ReaderAt, e []byte) uint32 {
	kind, count := d.order.Uint16(e[2:]), int64(d.order.Uint32(e[4:]))
	if count == 0 {
		return 0
	}
	raw := e[8:12]
	if count*typeSize(kind) > 4 {
		var b [4]byte // what cannot be read stays 0; refuse and tiffLayout judge it
		_, _ = r.ReadAt(b[:typeSize(kind)], int64(d.order.Uint32(raw)))
		raw = b[:]
	}
	return d.value(kind, raw)
}

func (d ifd) value(kind uint16, b []byte) uint32 {
	switch kind {
	case 1:
		return uint32(b[0])
	case 3:
		return uint32(d.order.Uint16(b))
	case 4:
		return d.order.Uint32(b)
	}
	return 0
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
	d := &ifd{order: order, tags: map[uint16]uint32{}, entries: map[uint16][]byte{}, cr2: n == 10 && string(hdr[8:10]) == "CR"}
	for e := entries; len(e) >= 12; e = e[12:] {
		tag := order.Uint16(e)
		d.tags[tag] = d.first(r, e[:12])
		d.entries[tag] = e[:12]
	}
	return d, nil
}

// raw refuses a camera RAW file (DNG, NEF, CR2, ARW and their kin). Decoding
// its first directory would hash a thumbnail, and two different photographs
// with near-blank thumbnails would be called duplicates.
//
// What tells them apart, after the tag tables of ExifTool
// (https://exiftool.org/TagNames/EXIF.html) and the Library of Congress
// description of TIFF/EP (fdd000073): a first directory that says it is a
// reduced-resolution image (NewSubfileType bit 0, or OldSubfileType 2), a
// colour filter array or linear raw photometry, DNGVersion, and SubIFDs beside
// the TIFF/EPStandardID that TIFF/EP makes mandatory. Make and SubIFDs alone
// are kept by editors in ordinary TIFFs.
func (d ifd) raw() error {
	has := func(tag uint16) bool { _, ok := d.tags[tag]; return ok }
	photometric := d.tags[tagPhotometric]
	if d.cr2 || has(tagDNGVersion) ||
		d.tags[tagNewSubfileType]&1 != 0 || d.tags[tagOldSubfileType] == 2 ||
		photometric == photometricCFA || photometric == photometricLinearRaw ||
		has(tagSubIFDs) && has(tagTIFFEPStandard) {
		return fmt.Errorf("%w: camera RAW, or a TIFF whose first picture is a preview", ErrUnsupportedImage)
	}
	return nil
}

// refuse rejects what must not reach the TIFF decoder.
func (d ifd) refuse(lim Limits) error {
	if err := d.raw(); err != nil {
		return err
	}
	// The decoder ignores this tag and would return a scrambled picture. With
	// one sample per pixel the two layouts are the same bytes. With several,
	// only an absent tag or a readable 1 is known to be what the decoder does.
	_, bits := d.entries[tagBitsPerSample]
	several := d.tags[tagSamplesPerPixel] > 1 || bits && d.order.Uint32(d.entries[tagBitsPerSample][4:]) > 1
	if planar, ok := d.tags[tagPlanarConfig]; ok && planar != 1 && several {
		return fmt.Errorf("%w: planar TIFF, or an unreadable PlanarConfiguration", ErrUnsupportedImage)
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

// maxSegments bounds the walk over the segments of a JPEG, the chunks of a PNG
// or those of a WebP while looking for one.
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
