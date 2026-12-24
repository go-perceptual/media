package media

import (
	"bytes"
	"compress/lzw"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"image"
	"image/jpeg"
	"io"
	"testing"

	"golang.org/x/image/tiff"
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

// image/png skips the chunks it does not know, even before IHDR: the header the
// estimate reads must be the one the decoder reads.
func TestPNGChunkBeforeIHDR(t *testing.T) {
	b := pngBytes(t, 2048, 2048, 16, 6, 0, nil, 1)
	decoy := []byte("teXt\x00\x00\x00\x01\x00\x00\x00\x01\x01\x03\x00\x00\x00")
	chunk := binary.BigEndian.AppendUint32(nil, uint32(len(decoy)-4))
	chunk = binary.BigEndian.AppendUint32(append(chunk, decoy...), crc32.ChecksumIEEE(decoy))
	p := tmpFile(t, append(append(b[:8:8], chunk...), b[8:]...))
	if _, err := ImageConfig(p, Limits{MaxMemory: 5 << 20}); !errors.Is(err, ErrUnsupportedImage) {
		t.Errorf("got %v", err)
	}
}

// Sampling ratios image.YCbCr does not have make image/jpeg keep three full
// planes.
func TestJPEGWithoutAStandardRatioHasThreeFullPlanes(t *testing.T) {
	const n = 64 * 64
	for luma, want := range map[byte]int64{0x14: 3 * n, 0x24: 3 * n, 0x42: n + n/4, 0x22: n + n/2} {
		p := tmpFile(t, []byte{
			0xff, 0xd8, 0xff, 0xc0, 0, 17, 8, 0, 64, 0, 64, 3,
			1, luma, 0, 2, 0x11, 0, 3, 0x11, 0, 0xff, 0xda, 0, 2,
		})
		if _, err := ImageConfig(p, Limits{MaxMemory: want}); err != nil {
			t.Errorf("%#x: at %d bytes: %v", luma, want, err)
		}
		if _, err := ImageConfig(p, Limits{MaxMemory: want - 1}); !errors.Is(err, ErrImageTooLarge) {
			t.Errorf("%#x: at %d bytes less one: %v", luma, want, err)
		}
	}
}

// x/image/vp8 allocates the length the chunk declares before it reads it.
func TestWebPChunkLengthIsCounted(t *testing.T) {
	b := readStill(t, "scene.webp")
	if string(b[12:16]) != "VP8 " {
		t.Fatalf("%q: not a simple lossy file", b[12:16])
	}
	const declared = 128 << 20
	binary.LittleEndian.PutUint32(b[4:], declared+12)
	binary.LittleEndian.PutUint32(b[16:], declared)
	if _, err := ImageConfig(tmpFile(t, b), Limits{MaxMemory: 1 << 20}); !errors.Is(err, ErrImageTooLarge) {
		t.Errorf("got %v", err)
	}
}

// failingFrom reads nothing from the offset on.
type failingFrom struct {
	b    []byte
	from int64
	err  error
}

func (f failingFrom) ReadAt(p []byte, off int64) (int, error) {
	if off >= f.from {
		return 0, f.err
	}
	n, err := bytes.NewReader(f.b[:f.from]).ReadAt(p, off)
	if err == io.EOF {
		err = f.err
	}
	return n, err
}

// The read between two markers reports its error too.
func TestJPEGFirstReadErrorIsReported(t *testing.T) {
	boom := errors.New("boom")
	r := failingFrom{[]byte("\xff\xd8"), 2, boom}
	err := walkJPEG(r, 64, func(byte, []byte) bool { return true })
	if !errors.Is(err, boom) || !errors.Is(err, ErrUnsupportedImage) {
		t.Errorf("got %v", err)
	}
}

// A chunk header that cannot be read refuses, even with the picture already seen.
func TestWebPUnreadableChunkIsRefused(t *testing.T) {
	// The byte after the picture lets its header be read whole.
	b := []byte("RIFF\x00\x00\x00\x00WEBPVP8L\x00\x00\x00\x00x")
	boom := errors.New("boom")
	for name, c := range map[string]struct {
		r    io.ReaderAt
		want error
	}{
		"failed read": {failingFrom{b, int64(len(b)), boom}, boom},
		"short read":  {bytes.NewReader(b), io.EOF},
	} {
		n, err := webpMemory(c.r, int64(len(b))+8, 4, 4)
		if !errors.Is(err, ErrUnsupportedImage) || !errors.Is(err, c.want) {
			t.Errorf("%s: %d bytes counted, %v", name, n, err)
		}
	}
}

// A walk cut by a read error has not seen the file: what follows may say the
// picture is converted, or has more scans.
func TestJPEGReadErrorIsNotTheEndOfTheFile(t *testing.T) {
	long := app(0xe2, string(make([]byte, 65000)))
	b := rgbIDsJPEG(t, append(append(long, long...), app(0xee, "Adobe\x00\x64\x00\x00\x00\x00\x00")...), nil)
	boom := errors.New("boom")
	r := failingFrom{b, 60000, boom}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	for _, from := range []int64{60000, 3} { // inside a segment, and between two
		r.from = from
		if _, _, err := decodeMemory(FormatJPEG, r, int64(len(b)), cfg); !errors.Is(err, boom) || !errors.Is(err, ErrUnsupportedImage) {
			t.Errorf("from %d: decodeMemory: %v", from, err)
		}
		if err := check(FormatJPEG, r, int64(len(b)), cfg); !errors.Is(err, boom) {
			t.Errorf("from %d: check: %v", from, err)
		}
	}
}

// What follows the last byte of a strip does not matter to the decoder.
func TestTIFFStripWithoutItsEndCode(t *testing.T) {
	const side, raw = 16, 16 * 16 * 8
	var z bytes.Buffer
	w := lzw.NewWriter(&z, lzw.MSB, 8)
	if _, err := w.Write(make([]byte, raw)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	strip := z.Bytes()[:z.Len()-1]
	entries := []entry{
		{256, 4, side}, {257, 4, side}, {258, 3, 0}, {259, 3, 5}, {262, 3, 2},
		{273, 4, 0}, {277, 3, 4}, {278, 4, side}, {279, 4, uint32(len(strip))}, {338, 3, 1},
	}
	at := uint32(8 + 2 + 12*len(entries) + 4)
	entries[2].value, entries[5].value = at, at+8
	b := tiffBytes(nil, entries...)
	binary.LittleEndian.PutUint32(b[8+2+12*2+4:], 4) // BitsPerSample holds four values
	for range 4 {
		b = binary.LittleEndian.AppendUint16(b, 16)
	}
	b = append(b, strip...)
	if _, err := tiff.Decode(bytes.NewReader(b)); err != nil {
		t.Fatalf("the file does not show the case: %v", err)
	}
	if _, _, err := DecodeImage(tmpFile(t, b), Limits{}); err != nil {
		t.Error(err)
	}
}
