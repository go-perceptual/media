package media

import (
	"bytes"
	"encoding/binary"
	"errors"
	"image"
	"image/color"
	"testing"
)

// tilesTIFF is a gray TIFF of 2 by 2 deflated tiles, each its own data.
func tilesTIFF(side int, tiles [4][]byte) []byte {
	le := binary.LittleEndian
	entries := []entry{
		{256, 4, uint32(2 * side)}, {257, 4, uint32(2 * side)}, {258, 3, 8}, {259, 3, 8}, {262, 3, 1},
		{322, 4, uint32(side)}, {323, 4, uint32(side)}, {324, 4, 0}, {325, 4, 0},
	}
	at := uint32(8 + 2 + 12*len(entries) + 4)
	entries[7].value, entries[8].value = at, at+16
	b := tiffBytes(nil, entries...)
	le.PutUint32(b[8+2+12*7+4:], 4)
	le.PutUint32(b[8+2+12*8+4:], 4)
	data := at + 32
	for _, tile := range tiles {
		b = le.AppendUint32(b, data)
		data += uint32(len(tile))
	}
	for _, tile := range tiles {
		b = le.AppendUint32(b, uint32(len(tile)))
	}
	for _, tile := range tiles {
		b = append(b, tile...)
	}
	return b
}

// A tile that cannot be inflated refuses the file: what follows it is not left
// to the decoder.
func TestBombBehindABrokenTile(t *testing.T) {
	good := zlibZeros(t, 32*32)
	b := tilesTIFF(32, [4][]byte{good, []byte("no"), zlibZeros(t, 1<<20), good})
	if _, _, err := DecodeImage(tmpFile(t, b), Limits{}); !errors.Is(err, ErrUnsupportedImage) {
		t.Errorf("got %v", err)
	}
}

// A value that does not fit in its entry is where the entry points, not in it.
func TestOutOfLineTagValues(t *testing.T) {
	strip := zlibZeros(t, 64*64+1)
	b := oneStripTIFF(64, 64, 8, strip)
	le := binary.LittleEndian
	e := b[8+2+12*3:] // Compression: three SHORTs, at the end of the file
	le.PutUint32(e[4:], 3)
	le.PutUint32(e[8:], uint32(len(b)))
	b = append(b, 8, 0, 8, 0, 8, 0)
	if _, _, err := DecodeImage(tmpFile(t, b), Limits{}); !errors.Is(err, ErrImageTooLarge) {
		t.Errorf("got %v", err)
	}

	// No value at all, and one past the end: both are 0, as the decoder reads
	// them, or refuses them.
	b = tiffBytes(nil, entry{322, 4, 64}, entry{323, 3, 0})
	le.PutUint32(b[8+2+4:], 0)
	le.PutUint32(b[8+2+12+4:], 3)
	le.PutUint32(b[8+2+12+8:], 1<<20)
	d, err := readIFD(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	if d.tags[322] != 0 || d.tags[323] != 0 {
		t.Errorf("tags %v", d.tags)
	}
}

// image/png allocates two rows before it reads a pixel.
func TestWidePNGRowsAreCounted(t *testing.T) {
	b := pngBytes(t, 1<<25, 1, 16, 6, 0, nil, 0)
	peak, err := decodeCost(t, b, Limits{})
	if !errors.Is(err, ErrImageTooLarge) || peak > 32<<20 {
		t.Errorf("held %d MiB, %v", peak>>20, err)
	}
}

func TestWebPBehindManyChunks(t *testing.T) {
	b := []byte("RIFF\x00\x00\x00\x00WEBP")
	for range maxSegments {
		b = append(b, "JUNK\x00\x00\x00\x00"...)
	}
	b = append(b, "VP8L\x00\x00\x00\x00"...)
	const w, h = 4000, 4000
	if n, err := webpMemory(bytes.NewReader(b), int64(len(b)), w, h); err != nil || n < 8<<24+1<<19+7*w*h+vp8lTables(int64(len(b))) {
		t.Errorf("%d bytes counted, %v", n, err)
	}
}

// The decoder reads every segment up to EOI, and the frame header it keeps is
// the first.
func TestJPEGSegmentsAfterTheScan(t *testing.T) {
	const n = 64 * 64
	first := []byte("\xff\xd8\xff\xc0\x00\x11\x08\x00\x40\x00\x40\x03\x01\x11\x00\x02\x11\x00\x03\x11\x00\xff\xda\x00\x02")
	cfg := image.Config{Width: 64, Height: 64, ColorModel: color.YCbCrModel}
	for name, c := range map[string]struct {
		after string
		want  int64
	}{
		"nothing":             {"", 3 * n},
		"Adobe":               {"\xff\xee\x00\x0eAdobe\x00\x64\x00\x00\x00\x00\x00", 7 * n},
		"Adobe YCbCr":         {"\xff\xee\x00\x0eAdobe\x00\x64\x00\x00\x00\x00\x01", 3 * n},
		"a second frame head": {"\xff\xc0\x00\x0b\x08\x00\x40\x00\x40\x01\x01\x11\x00", 3 * n},
	} {
		b := append(bytes.Clone(first), c.after...)
		if got, err := jpegMemory(bytes.NewReader(b), int64(len(b)), cfg); err != nil || got != c.want {
			t.Errorf("%s: %d bytes, %v, want %d", name, got, err, c.want)
		}
	}
}

// A 24 megapixel lossless WebP is an ordinary picture.
func TestLargeLosslessWebPIsAccepted(t *testing.T) {
	b := []byte("RIFF\x00\x00\x00\x00WEBPVP8L\x00\x00\x00\x00")
	b = append(b, make([]byte, 1<<20)...)
	if n, err := webpMemory(bytes.NewReader(b), int64(len(b)), 6000, 4000); err != nil || n > DefaultLimits().MaxMemory {
		t.Errorf("%d bytes counted, %v", n, err)
	}
}
