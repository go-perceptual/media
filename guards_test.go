package media

// One test per bound that the tests of whole files do not notice missing. This
// file sorts before the other tests, so that what would hang or panic elsewhere
// is reported here as a failure.

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"image"
	"image/color"
	"io"
	"io/fs"
	"path/filepath"
	"testing"
	"testing/iotest"
	"time"
)

// calm turns a panic into a failure of the test that provoked it.
func calm(t *testing.T, fn func()) {
	t.Helper()
	defer func() {
		if p := recover(); p != nil {
			t.Errorf("panic: %v", p)
		}
	}()
	fn()
}

func TestWalkJPEGEnds(t *testing.T) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		walkJPEG(bytes.NewReader([]byte{0xff, 0xd8}), 2, func(byte, []byte) bool { return true })
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the walk of a JPEG without segments does not end")
	}
}

// chunks answers one chunk a call, each but the last with a passing error.
type chunks [][]byte

func (c *chunks) Read(p []byte) (int, error) {
	if len(*c) == 0 {
		return 0, io.EOF
	}
	n := copy(p, (*c)[0])
	*c = (*c)[1:]
	if len(*c) == 0 {
		return n, io.EOF
	}
	return n, errors.New("passing")
}

func (c *chunks) ReadAt(p []byte, _ int64) (int, error) { return c.Read(p) }

func TestWalkJPEGStops(t *testing.T) {
	for name, c := range map[string]chunks{
		// Read as a segment, the EOI would have the length 2 and no data.
		"at EOI":                {[]byte("\xff\xd9\x00\x02")},
		"on a failed fill byte": {[]byte("\xff"), []byte("\xff\xe0\x00\x02")},
		"on a failed length":    {[]byte("\xff\xe0\x01"), make([]byte, 300)},
		"on a length under 2":   {[]byte("\xff\xe0\x00\x01\xff\xe0\x00\x02")},
	} {
		walkJPEG(&c, 1<<20, func(marker byte, _ []byte) bool {
			t.Errorf("%s: marker %#x visited", name, marker)
			return true
		})
	}
}

func TestPackBitsStops(t *testing.T) {
	// A literal of 6 bytes cut after 2 by an error: what follows is not counted.
	r := bufio.NewReader(&chunks{[]byte("\x05ab"), []byte("\xfex")})
	if n, err := packBitsLen(r, 100); n != 2 || err == nil {
		t.Errorf("cut literal: %d, %v", n, err)
	}
	if n, err := packBitsLen(bufio.NewReader(bytes.NewReader([]byte{0xfe})), 100); n != 0 || err == nil {
		t.Errorf("run without its byte: %d, %v", n, err)
	}
	if n, err := packBitsLen(bufio.NewReader(&chunks{[]byte("\x00a")}), 100); n != 1 || err != nil {
		t.Errorf("whole literal: %d, %v", n, err)
	}
	if _, err := packBitsLen(bufio.NewReader(iotest.ErrReader(io.ErrClosedPipe)), 100); err != io.ErrClosedPipe {
		t.Errorf("failed read: %v", err)
	}
}

func TestDirectoryBounds(t *testing.T) {
	le := binary.LittleEndian
	for kind, want := range map[uint16]int64{1: 1, 2: 0, 3: 2, 4: 4} {
		if got := typeSize(kind); got != want {
			t.Errorf("typeSize(%d) = %d, want %d", kind, got, want)
		}
	}
	// Six SHORTs after the directory, and one ASCII entry.
	b := tiffBytes(make([]byte, 12), entry{700, 3, 0}, entry{701, 2, 0})
	le.PutUint32(b[8+2+4:], 6)
	le.PutUint32(b[8+2+8:], uint32(len(b)-12))
	r := bytes.NewReader(b)
	d, err := readIFD(r)
	if err != nil {
		t.Fatal(err)
	}
	size := int64(len(b))
	if v := d.values(r, size, 700, 16); len(v) != 6 {
		t.Errorf("six values: %v", v)
	}
	func() {
		defer func() {
			if recover() != nil {
				t.Error("values of an absent tag did not return")
			}
		}()
		if v := d.values(r, size, 999, 16); v != nil {
			t.Errorf("absent tag: %v", v)
		}
	}()
	if v := d.values(r, size, 701, 16); v != nil {
		t.Errorf("ASCII entry: %v", v)
	}
	if v := d.values(r, 10, 700, 16); v != nil {
		t.Errorf("12 bytes of values in a file of 10: %v", v)
	}
	le.PutUint32(b[8+2+8:], 1<<20) // past the end
	if d, err = readIFD(r); err != nil {
		t.Fatal(err)
	}
	if v := d.values(r, size, 700, 16); v != nil {
		t.Errorf("values past the end: %v", v)
	}

	calm(t, func() {
		if _, err := readIFD(bytes.NewReader([]byte("XXXXXXXXXXXX"))); !errors.Is(err, errBadTIFF) {
			t.Errorf("not a TIFF: %v", err)
		}
	})
	calm(t, func() {
		if o := exifOrientation(bytes.NewReader([]byte("junk"))); o != 1 {
			t.Errorf("orientation of junk: %d", o)
		}
	})

	tiles := tiffBytes(nil, entry{322, 4, 64}, entry{323, 4, 64})
	if d, err = readIFD(bytes.NewReader(tiles)); err != nil {
		t.Fatal(err)
	}
	if err := d.refuse(Limits{MaxPixels: 100}); !errors.Is(err, ErrImageTooLarge) {
		t.Errorf("64x64 tiles under 100 pixels: %v", err)
	}
}

func TestMemoryReadersRefuseQuietly(t *testing.T) {
	cfg := image.Config{Width: 100, Height: 100, ColorModel: color.GrayModel}
	// What an estimate cannot read it refuses: no smaller figure comes out.
	junk := []byte{0xff, 0xd8}
	for _, format := range []string{FormatJPEG, FormatPNG, FormatWebP, FormatTIFF} {
		calm(t, func() {
			b := junk
			if format == FormatWebP { // a chunk, and no picture in the file
				b = []byte("RIFF\x00\x00\x00\x00WEBPJUNK\x00\x00\x00\x00")
			}
			need, _, err := decodeMemory(format, bytes.NewReader(b), int64(len(b)), cfg)
			if need != 0 || !errors.Is(err, ErrUnsupportedImage) {
				t.Errorf("%s: %d, %v", format, need, err)
			}
		})
	}
	// A file shorter than the size it had when it was opened.
	if _, err := webpMemory(bytes.NewReader([]byte("RIFF")), 100, 100, 100); !errors.Is(err, ErrUnsupportedImage) {
		t.Errorf("a WebP chunk past the end: %v", err)
	}
	check := func(name string, b []byte) {
		calm(t, func() {
			if err := checkTIFF(bytes.NewReader(b), int64(len(b)), cfg); !errors.Is(err, ErrUnsupportedImage) {
				t.Errorf("%s: %v", name, err)
			}
		})
	}
	check("no directory", []byte("junk"))
	check("no strip offsets", tiffBytes(nil, entry{259, 3, 1}))
	check("not zlib", oneStripTIFF(100, 100, 8, []byte("no")))
	check("zlib cut short", oneStripTIFF(100, 100, 8, zlibZeros(t, 100*100)[:8]))
	check("LZW cut short", oneStripTIFF(100, 100, 5, []byte{0x80}))
	check("PackBits cut short", oneStripTIFF(100, 100, 32773, []byte{5, 1}))
	check("unknown compression", oneStripTIFF(100, 100, 2, []byte{0}))
	// A layout tag that is there, but says nothing, is not one left out.
	for name, at := range map[string]int{"BitsPerSample": 2, "Compression": 3, "RowsPerStrip": 6} {
		b := oneStripTIFF(100, 100, 1, make([]byte, 100*100))
		binary.LittleEndian.PutUint32(b[8+2+12*at+4:], 0)
		check(name+" without a value", b)
	}
	for name, b := range map[string][]byte{
		"no directory":     []byte("junk"),
		"tile of length 0": tiffBytes(nil, entry{322, 4, 4}, entry{323, 4, 0}),
	} {
		calm(t, func() {
			if _, err := tiffLayout(bytes.NewReader(b), int64(len(b)), cfg); err == nil {
				t.Errorf("%s: accepted", name)
			}
		})
	}
}

// ccittTIFF is a gray grid said to be Group 4, which is not inflated here.
func ccittTIFF(side int, block []byte, shared bool) ([]byte, image.Config) {
	b := gridTIFF(160, 160, side, block, shared)
	binary.LittleEndian.PutUint32(b[8+2+12*3+8:], 4)
	return b, image.Config{Width: 160, Height: 160, ColorModel: color.GrayModel}
}

func TestCCITTBlocks(t *testing.T) {
	b, cfg := ccittTIFF(16, make([]byte, 1000), true)
	if err := checkTIFF(bytes.NewReader(b), int64(len(b)), cfg); !errors.Is(err, ErrImageTooLarge) {
		t.Errorf("shared blocks: %v", err)
	}
	// Nothing is done for each block of a compression that is not inflated.
	allocs := func(side int) float64 {
		b, cfg := ccittTIFF(side, []byte{0}, false)
		r := bytes.NewReader(b)
		return testing.AllocsPerRun(10, func() {
			if err := checkTIFF(r, int64(len(b)), cfg); err != nil {
				t.Fatal(err)
			}
		})
	}
	if few, many := allocs(80), allocs(8); many > few+50 {
		t.Errorf("4 blocks cost %v allocations, 400 cost %v", few, many)
	}
}

func TestBytesPerPixel(t *testing.T) {
	for i, c := range []struct {
		m    color.Model
		want int64
	}{
		{color.Palette{color.Black}, 1},
		{color.GrayModel, 1},
		{color.Gray16Model, 2},
		{color.YCbCrModel, 3},
		{color.RGBA64Model, 8},
		{color.NRGBA64Model, 8},
		{color.CMYKModel, 4},
	} {
		if got := bytesPerPixel(c.m); got != c.want {
			t.Errorf("model %d: %d bytes, want %d", i, got, c.want)
		}
	}
}

func TestOpeningWhatIsNotThere(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing")
	calm(t, func() {
		if _, _, err := openImage(missing, DefaultLimits()); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("openImage: %v", err)
		}
	})
	// A short head is the whole file: it is not read again.
	if ok, err := isStill(missing, pngHeader(1, 1)); !ok || err != nil {
		t.Errorf("short head: %v, %v", ok, err)
	}
	long := make([]byte, HeaderBytes)
	copy(long, "\xff\xd8\xff")
	if _, err := isStill(missing, long); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("long head of a missing file: %v", err)
	}
	broken := []byte("II*\x00broken")
	calm(t, func() {
		if ok, err := isStill(tmpFile(t, broken), broken); !ok || err != nil {
			t.Errorf("broken TIFF: %v, %v", ok, err)
		}
	})
}

func TestMirroredOrientations(t *testing.T) {
	src := image.NewGray(image.Rect(0, 0, 3, 2))
	copy(src.Pix, []byte{1, 2, 3, 4, 5, 6})
	for o, want := range map[int]string{
		2: "\x03\x02\x01\x06\x05\x04",
		3: "\x06\x05\x04\x03\x02\x01",
		4: "\x04\x05\x06\x01\x02\x03",
	} {
		calm(t, func() {
			got := orient(src, o).(*image.Gray)
			if got.Bounds() != src.Bounds() || string(got.Pix) != want {
				t.Errorf("orientation %d: %v %v", o, got.Bounds(), got.Pix)
			}
		})
	}
}
