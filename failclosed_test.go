package media

import (
	"bytes"
	"encoding/binary"
	"errors"
	"image"
	"testing"
)

// manyValuesTIFF is a 1-bit gray TIFF of one deflated strip which inflates to 8
// bytes per pixel, and whose entry says it holds 1<<28 values. x/image/tiff
// reads only as many as the picture has blocks; an entry that is not read the
// same way hides the strip.
func manyValuesTIFF(t testing.TB, side, entryAt int) []byte {
	le := binary.LittleEndian
	b := oneStripTIFF(side, side, 8, zlibZeros(t, 8*side*side))
	le.PutUint32(b[8+2+12*2+8:], 1) // BitsPerSample
	at := 8 + 2 + 12*entryAt
	value := le.Uint32(b[at+8:])
	le.PutUint32(b[at+4:], 1<<28)
	le.PutUint32(b[at+8:], uint32(len(b)))
	return le.AppendUint32(b, value)
}

// The bomb is small on purpose: undetected, it holds about 100 MiB.
func TestEntryWithMoreValuesThanTheFile(t *testing.T) {
	for name, entryAt := range map[string]int{"StripOffsets": 5, "StripByteCounts": 7} {
		b := manyValuesTIFF(t, 2048, entryAt)
		peak, err := decodeCost(t, b, Limits{MaxMemory: 8 << 20})
		t.Logf("%s: %d bytes, peak %d KiB, %v", name, len(b), peak>>10, err)
		if !errors.Is(err, ErrImageTooLarge) {
			t.Errorf("%s: got %v", name, err)
		}
		if peak > 24<<20 {
			t.Errorf("%s: held %d MiB to refuse", name, peak>>20)
		}
	}
}

// What the estimate refuses must stay what x/image/tiff cannot read: ordinary
// layouts, and tags left out, are accepted.
func TestOrdinaryLayoutsAreStillAccepted(t *testing.T) {
	const side = 64
	le := binary.LittleEndian
	gray := make([]byte, side*side)
	// Two strips: the places and lengths follow the strip data.
	two := oneStripTIFF(side, side, 1, gray)
	data := le.Uint32(two[8+2+12*5+8:])
	for _, i := range []int{5, 7} {
		le.PutUint32(two[8+2+12*i+4:], 2)
		le.PutUint32(two[8+2+12*i+8:], uint32(len(two)+8*(i/7)))
	}
	le.PutUint32(two[8+2+12*6+8:], side/2)
	for _, v := range []uint32{data, data + side*side/2, side * side / 2, side * side / 2} {
		two = le.AppendUint32(two, v)
	}
	// Neither BitsPerSample (so 1 bit), Compression nor RowsPerStrip.
	bare := []entry{{256, 4, side}, {257, 4, side}, {262, 3, 1}, {273, 4, 0}, {279, 4, side * side / 8}}
	bare[3].value = uint32(8 + 2 + 12*len(bare) + 4)
	tile := zlibZeros(t, side*side/4)

	for name, b := range map[string][]byte{
		"two strips":       two,
		"tiles":            tilesTIFF(side/2, [4][]byte{tile, tile, tile, tile}),
		"no optional tags": tiffBytes(make([]byte, side*side/8), bare...),
		"deflate":          oneStripTIFF(side, side, 8, zlibZeros(t, side*side)),
		"PackBits":         oneStripTIFF(side, side, 32773, bytes.Repeat([]byte{0x81, 0}, side*side/128)),
	} {
		if _, _, err := DecodeImage(tmpFile(t, b), Limits{}); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// rgbIDsJPEG is a 64x64 4:2:0 JPEG whose components are named R, G and B, with
// the given segments first and last.
func rgbIDsJPEG(t testing.TB, first, last []byte) []byte {
	b := goJPEG(t, image.NewRGBA(image.Rect(0, 0, 64, 64)))
	sof := bytes.Index(b, []byte{0xff, 0xc0})
	sos := bytes.Index(b, []byte{0xff, 0xda})
	for i, id := range []byte("RGB") {
		b[sof+10+3*i] = id
		b[sos+5+2*i] = id
	}
	out := append([]byte{0xff, 0xd8}, first...)
	out = append(out, b[2:len(b)-2]...)
	return append(append(out, last...), 0xff, 0xd9)
}

func app(marker byte, data string) []byte {
	return append(binary.BigEndian.AppendUint16([]byte{0xff, marker}, uint16(len(data)+2)), data...)
}

// image/jpeg keeps the last APP0 to say whether a file is JFIF, and so converts
// this one, although its header says YCbCr.
func TestRGBJPEGHiddenByALaterAPP0(t *testing.T) {
	const n = 64 * 64
	b := rgbIDsJPEG(t, app(0xe0, "JFIF\x00\x01\x02\x00\x00\x01\x00\x01\x00\x00"), app(0xe0, "other"))
	p := tmpFile(t, b)
	img, _, err := DecodeImage(p, Limits{})
	if _, converted := img.(*image.RGBA); err != nil || !converted {
		t.Fatalf("%T, %v: the file does not show the case", img, err)
	}
	if _, err := ImageConfig(p, Limits{MaxMemory: n*3/2 + 4*n - 1}); !errors.Is(err, ErrImageTooLarge) {
		t.Errorf("the converted picture is not counted: %v", err)
	}
}

// An Adobe segment of transform 1 says YCbCr: nothing is converted.
func TestAdobeYCbCrJPEGIsNotCountedAsRGB(t *testing.T) {
	const n = 64 * 64
	b := goJPEG(t, image.NewRGBA(image.Rect(0, 0, 64, 64)))
	b = append(append([]byte{0xff, 0xd8}, app(0xee, "Adobe\x00\x64\x00\x00\x00\x00\x01")...), b[2:]...)
	p := tmpFile(t, b)
	img, _, err := DecodeImage(p, Limits{MaxMemory: n * 3 / 2})
	if _, ok := img.(*image.YCbCr); err != nil || !ok {
		t.Errorf("%T, %v", img, err)
	}
}
