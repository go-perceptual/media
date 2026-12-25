package media

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"image"
	"image/color"
	"image/gif"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	"github.com/go-perceptual/pdq"
	"golang.org/x/image/webp"
)

func still(name string) string { return filepath.Join("testdata", "still", name) }

// readStill returns the bytes of a still fixture.
func readStill(t testing.TB, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(still(name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func tmpFile(t testing.TB, b []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "f.bin")
	if err := os.WriteFile(p, b, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func hashOf(t *testing.T, path string) pdq.Hash {
	t.Helper()
	img, _, err := DecodeImage(path, Limits{})
	if err != nil {
		t.Fatal(err)
	}
	h, q, err := pdq.Sum(img)
	if err != nil || q < 50 {
		t.Fatalf("%s: quality %d, %v", path, q, err)
	}
	return h
}

// The point of the formats: one picture in any of them hashes alike. 31 of 256
// bits is the threshold PDQ's authors give for a match.
func TestSamePictureAcrossFormats(t *testing.T) {
	ref := hashOf(t, still("scene.jpg"))
	for _, c := range []struct {
		name, format string
		orientation  int
	}{
		{"scene.jpg", FormatJPEG, 1},
		{"scene.tiff", FormatTIFF, 1},
		{"scene.webp", FormatWebP, 1},
		{"lossless.webp", FormatWebP, 1},
		{"scene.heic", FormatHEIF, 1},
		{"turned.jpg", FormatJPEG, 6},
		{"turned.heic", FormatHEIF, 1},
	} {
		d := ref.Distance(hashOf(t, still(c.name)))
		t.Logf("%s: distance %d", c.name, d)
		if d > 31 {
			t.Errorf("%s: distance %d from scene.jpg", c.name, d)
		}
		info, err := ImageConfig(still(c.name), Limits{})
		want := ImageInfo{Format: c.format, Width: 384, Height: 256, Orientation: c.orientation}
		if err != nil || info != want {
			t.Errorf("%s: %+v, %v; want %+v", c.name, info, err, want)
		}
		if k, err := Classify(still(c.name)); k != KindImage || err != nil {
			t.Errorf("%s: classified %q, %v", c.name, k, err)
		}
	}
	if d := ref.Distance(hashOf(t, still("other.jpg"))); d < 80 {
		t.Errorf("an unrelated picture is at distance %d", d)
	}
}

// entry is one SHORT (kind 3) or LONG (kind 4) entry of a TIFF directory.
type entry struct {
	tag, kind uint16
	value     uint32
}

// tiffBytes writes a little-endian TIFF: header, the directory, then data.
func tiffBytes(data []byte, entries ...entry) []byte {
	slices.SortFunc(entries, func(a, b entry) int { return int(a.tag) - int(b.tag) })
	le := binary.LittleEndian
	b := []byte("II*\x00\x08\x00\x00\x00")
	b = le.AppendUint16(b, uint16(len(entries)))
	for _, e := range entries {
		b = le.AppendUint16(b, e.tag)
		b = le.AppendUint16(b, e.kind)
		b = le.AppendUint32(b, 1)
		b = le.AppendUint32(b, e.value)
	}
	b = le.AppendUint32(b, 0)
	return append(b, data...)
}

// grayTIFF is a w by h 8-bit gray TIFF, uncompressed, one strip.
func grayTIFF(w, h int, pix []byte, extra ...entry) []byte {
	base := []entry{
		{256, 4, uint32(w)}, {257, 4, uint32(h)}, {258, 3, 8}, {259, 3, 1}, {262, 3, 1},
		{273, 4, 0}, {278, 4, uint32(h)}, {279, 4, uint32(len(pix))},
	}
	base = append(base, extra...)
	start := uint32(8 + 2 + 12*len(base) + 4)
	for i := range base {
		if base[i].tag == 273 {
			base[i].value = start
		}
	}
	return tiffBytes(pix, base...)
}

func TestTIFFOrientation(t *testing.T) {
	// 3x2, stored row by row, seen after a quarter turn clockwise.
	p := tmpFile(t, grayTIFF(3, 2, []byte{1, 2, 3, 4, 5, 6}, entry{274, 3, 6}))
	img, info, err := DecodeImage(p, Limits{})
	if err != nil {
		t.Fatal(err)
	}
	if info.Width != 2 || info.Height != 3 {
		t.Fatalf("%+v", info)
	}
	if got := img.(*image.Gray).Pix; !bytes.Equal(got, []byte{4, 1, 5, 2, 6, 3}) {
		t.Errorf("pixels %v", got)
	}
}

func TestCameraRAWIsRefused(t *testing.T) {
	pix := []byte{1, 2, 3, 4}
	cr2 := grayTIFF(2, 2, pix)
	// CR2 keeps "CR" after the header, so its directory starts further on.
	cr2 = slices.Concat(cr2[:8], []byte("CR\x02\x00"), cr2[8:])
	binary.LittleEndian.PutUint32(cr2[4:], 12)
	for name, b := range map[string][]byte{
		"DNG":     grayTIFF(2, 2, pix, entry{50706, 4, 1}),
		"preview": grayTIFF(2, 2, pix, entry{254, 4, 1}),
		"CFA":     tiffBytes(nil, entry{262, 3, 32803}),
		"TIFF/EP": grayTIFF(2, 2, pix, entry{330, 4, 8}, entry{37398, 1, 1}),
		"reduced": grayTIFF(2, 2, pix, entry{255, 3, 2}),
		"linear":  tiffBytes(nil, entry{262, 3, 34892}),
		"CR2":     cr2,
	} {
		p := tmpFile(t, b)
		if k, err := Classify(p); k != KindOther || !errors.Is(err, ErrUnsupportedImage) {
			t.Errorf("%s: Classify = %q, %v", name, k, err)
		}
		if _, _, err := DecodeImage(p, Limits{}); !errors.Is(err, ErrUnsupportedImage) {
			t.Errorf("%s: DecodeImage: %v", name, err)
		}
	}
}

func ftyp(major string, compatible ...string) []byte {
	b := binary.BigEndian.AppendUint32(nil, uint32(16+4*len(compatible)))
	b = append(append(b, "ftyp"...), major...)
	b = append(b, 0, 0, 0, 0)
	for _, c := range compatible {
		b = append(b, c...)
	}
	return b
}

func TestFtypBrands(t *testing.T) {
	for _, c := range []struct {
		head    []byte
		format  string
		refused bool
	}{
		{ftyp("heic", "mif1"), FormatHEIF, false},
		{ftyp("mif1", "heic"), FormatHEIF, false},
		{ftyp("msf1", "hevc"), FormatHEIF, false},
		{ftyp("xxxx", "heic"), FormatHEIF, false},
		{ftyp("isom", "iso2", "avc1", "mp41"), "", false},
		{ftyp("mp42", "heic"), "", false},
		{ftyp("qt  "), "", false},
		{ftyp("avif", "mif1"), "", true},
		{ftyp("mif1", "avif"), "", true},
		{ftyp("crx ", "isom"), "", true},
		{[]byte("\x00\x00\x00\x04ftypheic"), "", false},
	} {
		format, err := sniffStill(c.head)
		if format != c.format || (err != nil) != c.refused {
			t.Errorf("%q: %q, %v", c.head, format, err)
		}
	}
	p := tmpFile(t, ftyp("avif", "mif1"))
	if k, err := Classify(p); k != KindOther || !errors.Is(err, ErrUnsupportedImage) {
		t.Errorf("AVIF: %q, %v", k, err)
	}
	if k, err := Classify("testdata/clip-90p.mp4"); k != KindVideo || err != nil {
		t.Errorf("MP4: %q, %v", k, err)
	}
	if _, _, err := DecodeImage("testdata/clip-90p.mp4", Limits{}); !errors.Is(err, ErrNotImage) {
		t.Errorf("MP4 decoded as an image: %v", err)
	}
}

// What is ordinary data, however unusual its tags.
func TestOrdinaryTIFFsAreAccepted(t *testing.T) {
	pix := []byte{1, 2, 3, 4}
	for name, b := range map[string][]byte{
		"one plane, declared planar": grayTIFF(2, 2, pix, entry{277, 3, 1}, entry{284, 3, 2}),
		"Make and SubIFDs":           grayTIFF(2, 2, pix, entry{271, 3, 1}, entry{330, 4, 8}),
	} {
		if _, _, err := DecodeImage(tmpFile(t, b), Limits{}); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A compatible brand does not hide what the major brand says.
func TestHEIFMajorBrandWins(t *testing.T) {
	for _, major := range []string{"heic", "heix", "heim", "heis", "mif1"} {
		if format, err := sniffStill(ftyp(major, "isom")); format != FormatHEIF || err != nil {
			t.Errorf("%s: %q, %v", major, format, err)
		}
	}
}

func pngHeader(w, h uint32) []byte {
	ihdr := binary.BigEndian.AppendUint32([]byte("IHDR"), w)
	ihdr = binary.BigEndian.AppendUint32(ihdr, h)
	ihdr = append(ihdr, 8, 6, 0, 0, 0)
	b := append([]byte("\x89PNG\r\n\x1a\n\x00\x00\x00\x0d"), ihdr...)
	return binary.BigEndian.AppendUint32(b, crc32.ChecksumIEEE(ihdr))
}

func webpHeader(flags byte, w, h int) []byte {
	w, h = w-1, h-1
	return append([]byte("RIFF\x16\x00\x00\x00WEBPVP8X\x0a\x00\x00\x00"),
		flags, 0, 0, 0, byte(w), byte(w>>8), byte(w>>16), byte(h), byte(h>>8), byte(h>>16))
}

// Oversized headers are refused from the header alone: none of these files has
// the pixels it declares.
func TestOversizedHeadersAreRefused(t *testing.T) {
	sof := []byte("\xff\xd8\xff\xc0\x00\x11\x08\xff\xff\xff\xff\x03\x01\x22\x00\x02\x11\x01\x03\x11\x01\xff\xda\x00\x02")
	for name, b := range map[string][]byte{
		"png":  pngHeader(100_000, 100_000),
		"jpeg": sof,
		"gif":  []byte("GIF89a\xff\xff\xff\xff\x00\x00\x00"),
		"webp": webpHeader(0, 40_000, 40_000),
		"tiff": grayTIFF(100_000, 100_000, nil),
		"tile": grayTIFF(16, 16, nil, entry{322, 4, 1 << 20}, entry{323, 4, 1 << 20}),
		// Dimensions whose product overflows an int on 64-bit too: the PNG and
		// TIFF decoders refuse these themselves. -1 is written as 0xffffffff.
		"vast png":  pngHeader(1<<31-1, 1<<31-1),
		"vast tiff": grayTIFF(-1, -1, nil),
	} {
		p := tmpFile(t, b)
		if _, _, err := DecodeImage(p, Limits{}); !errors.Is(err, ErrImageTooLarge) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// A PNG this decoder refuses for its size is still a picture, to be refused
	// as too large and not passed over.
	if k, err := Classify(tmpFile(t, pngHeader(1<<31-1, 1<<31-1))); k != KindImage || err != nil {
		t.Errorf("vast png: classified %q, %v", k, err)
	}
	// The same refusal for real files under limits they exceed.
	for _, name := range []string{"scene.jpg", "scene.tiff", "scene.webp", "scene.heic", "turned.jpg"} {
		for _, lim := range []Limits{{MaxPixels: 1000}, {MaxMemory: 1000}, {MaxBytes: 100}} {
			if _, _, err := DecodeImage(still(name), lim); !errors.Is(err, ErrImageTooLarge) {
				t.Errorf("%s %+v: %v", name, lim, err)
			}
			if _, err := ImageConfig(still(name), lim); !errors.Is(err, ErrImageTooLarge) {
				t.Errorf("%s %+v: ImageConfig: %v", name, lim, err)
			}
		}
	}
}

func TestUnsupportedVariantsAreRefused(t *testing.T) {
	for name, b := range map[string][]byte{
		"animated webp":  webpHeader(0x02, 8, 8),
		"bigtiff":        []byte("II+\x00\x08\x00\x00\x00"),
		"planar tiff":    grayTIFF(2, 2, []byte{1, 2, 3, 4}, entry{277, 3, 3}, entry{284, 3, 2}),
		"planar as BYTE": grayTIFF(2, 2, []byte{1, 2, 3, 4}, entry{277, 3, 3}, entry{284, 1, 2}),
		"jpeg tiff":      tiffBytes(nil, entry{256, 3, 2}, entry{257, 3, 2}, entry{258, 3, 8}, entry{262, 3, 6}),
		"avif":           ftyp("avif"),
	} {
		if _, _, err := DecodeImage(tmpFile(t, b), Limits{}); !errors.Is(err, ErrUnsupportedImage) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// x/image/tiff ignores PlanarConfiguration, so with several samples anything
// but a plain 1 must be refused, a value that cannot be read included.
func TestUnreadablePlanarConfigIsRefused(t *testing.T) {
	const entries = 10
	const start = 8 + 2 + 12*entries + 4
	bits := []byte{8, 0, 8, 0, 8, 0}
	// 4x4 red, one plane after the other.
	planes := append(bytes.Repeat([]byte{255}, 16), make([]byte, 32)...)
	build := func(planar entry, count uint32) []byte {
		b := tiffBytes(append(slices.Clone(bits), planes...),
			entry{256, 3, 4}, entry{257, 3, 4}, entry{258, 3, start}, entry{259, 3, 1}, entry{262, 3, 2},
			entry{273, 4, start + 6}, entry{277, 3, 3}, entry{278, 3, 4}, entry{279, 4, 48}, planar)
		// The counts of BitsPerSample and PlanarConfiguration, third and last.
		binary.LittleEndian.PutUint32(b[10+12*2+4:], 3)
		binary.LittleEndian.PutUint32(b[10+12*9+4:], count)
		return b
	}
	if _, _, err := DecodeImage(tmpFile(t, build(entry{284, 3, 1}, 1)), Limits{}); err != nil {
		t.Fatalf("chunky: %v", err)
	}
	for name, b := range map[string][]byte{
		"of type SLONG":     build(entry{284, 9, 2}, 1),
		"SHORT three times": build(entry{284, 3, 2}, 3),
	} {
		if _, _, err := DecodeImage(tmpFile(t, b), Limits{}); !errors.Is(err, ErrUnsupportedImage) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// On a 32-bit build a caller's MaxMemory may exceed what an int holds.
func TestMoreThanAnIntHoldsIsRefused(t *testing.T) {
	old := maxAlloc
	defer func() { maxAlloc = old }()
	p := tmpFile(t, grayTIFF(64, 64, make([]byte, 64*64)))
	maxAlloc = 1000
	if _, _, err := DecodeImage(p, Limits{}); !errors.Is(err, ErrImageTooLarge) {
		t.Fatalf("over maxAlloc: %v", err)
	}
}

func TestBrokenFiles(t *testing.T) {
	// A header that is right and a body that is missing: still an image, and
	// decoding says what is wrong.
	for _, name := range []string{"scene.jpg", "scene.heic", "scene.webp", "scene.tiff"} {
		b := readStill(t, name)
		p := tmpFile(t, b[:len(b)-200])
		if _, _, err := DecodeImage(p, Limits{}); err == nil {
			t.Errorf("%s truncated: decoded", name)
		}
	}
	p := tmpFile(t, []byte("II*\x00\xff\xff\xff\x00"))
	if k, err := Classify(p); k != KindImage || err != nil {
		t.Errorf("broken TIFF: %q, %v", k, err)
	}
	if _, err := ImageConfig(p, Limits{}); err == nil {
		t.Error("broken TIFF: read")
	}
	if _, err := ImageConfig(filepath.Join(t.TempDir(), "absent"), Limits{}); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("absent: %v", err)
	}
	if _, _, err := DecodeImage(t.TempDir(), Limits{}); !errors.Is(err, ErrNotImage) {
		t.Errorf("directory: %v", err)
	}
	if _, _, err := DecodeImage(tmpFile(t, nil), Limits{}); !errors.Is(err, ErrNotImage) {
		t.Errorf("empty: %v", err)
	}
}

func exifBlock(o uint32) []byte { return tiffBytes(nil, entry{274, 3, o}) }

// The animation flag alone refuses: the picture behind this header is one the
// decoder reads.
func TestAnimatedWebPWithAReadablePictureIsRefused(t *testing.T) {
	b := readStill(t, "lossless.webp")
	cfg, err := webp.DecodeConfig(bytes.NewReader(b))
	if err != nil || string(b[12:16]) != "VP8L" {
		t.Fatalf("fixture: %q, %v", b[12:16], err)
	}
	head := webpHeader(0x02, cfg.Width, cfg.Height)
	head = append(head, b[12:]...)
	binary.LittleEndian.PutUint32(head[4:], uint32(len(head)-8))
	if _, _, err := DecodeImage(tmpFile(t, head), Limits{}); !errors.Is(err, ErrUnsupportedImage) {
		t.Errorf("animated WebP: %v", err)
	}
}

func webpChunk(id string, body []byte) []byte {
	b := binary.LittleEndian.AppendUint32([]byte(id), uint32(len(body)))
	b = append(b, body...)
	if len(body)&1 == 1 {
		b = append(b, 0)
	}
	return b
}

func TestEXIFOrientationIsFound(t *testing.T) {
	head := []byte("RIFF\x00\x00\x00\x00WEBP")
	for name, chunk := range map[string][]byte{
		"bare":     webpChunk("EXIF", exifBlock(8)),
		"prefixed": webpChunk("EXIF", append([]byte("Exif\x00\x00"), exifBlock(8)...)),
	} {
		b := slices.Concat(head, webpChunk("ODD ", []byte{1}), chunk)
		if o := webpOrientation(bytes.NewReader(b), int64(len(b))); o != 8 {
			t.Errorf("%s: %d", name, o)
		}
	}
	if o := webpOrientation(bytes.NewReader(head), 100); o != 1 {
		t.Errorf("short webp: %d", o)
	}
	app1 := func(o uint32) []byte {
		body := append([]byte("Exif\x00\x00"), exifBlock(o)...)
		return append(binary.BigEndian.AppendUint16([]byte{0xff, 0xe1}, uint16(len(body)+2)), body...)
	}
	for name, c := range map[string]struct {
		b    []byte
		want int
	}{
		"fill bytes": {slices.Concat([]byte("\xff\xd8\xff"), app1(3)), 3},
		"after APP0": {slices.Concat([]byte("\xff\xd8\xff\xe0\x00\x04ab"), app1(5)), 5},
		"bad value":  {slices.Concat([]byte("\xff\xd8"), app1(9)), 1},
		"not exif":   {[]byte("\xff\xd8\xff\xe1\x00\x0aabcdefgh\xff\xda\x00\x02"), 1},
		"bad length": {[]byte("\xff\xd8\xff\xe0\x00\x00"), 1},
		"not marker": {[]byte("\xff\xd8abcdef"), 1},
	} {
		if o := jpegOrientation(bytes.NewReader(c.b), int64(len(c.b))); o != c.want {
			t.Errorf("%s: %d, want %d", name, o, c.want)
		}
	}
}

// Every orientation on every image type a decoder returns, checked against the
// EXIF definition written the other way round: where each stored pixel is shown.
func TestOrient(t *testing.T) {
	const w, h = 3, 2
	r := image.Rect(1, 1, 1+w, 1+h)
	ycc := image.NewYCbCr(r, image.YCbCrSubsampleRatio422)
	nycc := image.NewNYCbCrA(r, image.YCbCrSubsampleRatio420)
	gray, gray16 := image.NewGray(r), image.NewGray16(r)
	pal := image.NewPaletted(r, color.Palette{color.Black, color.White, color.Gray{9}})
	rgba, nrgba := image.NewRGBA(r), image.NewNRGBA(r)
	rgba64, nrgba64 := image.NewRGBA64(r), image.NewNRGBA64(r)
	cmyk := image.NewCMYK(r)
	for i := range ycc.Y {
		ycc.Y[i], nycc.Y[i], nycc.A[i] = byte(40*i+1), byte(40*i+1), byte(30*i+1)
	}
	for i := range w * h {
		x, y := 1+i%w, 1+i/w
		v := uint8(40*i + 1)
		gray.SetGray(x, y, color.Gray{v})
		gray16.SetGray16(x, y, color.Gray16{uint16(v) << 7})
		pal.SetColorIndex(x, y, uint8(i%3))
		for _, m := range []interface{ Set(int, int, color.Color) }{rgba, nrgba, rgba64, nrgba64, cmyk} {
			m.Set(x, y, color.RGBA{v, v / 2, 255 - v, 255})
		}
	}
	shown := map[int]func(x, y int) (int, int){
		1: func(x, y int) (int, int) { return x, y },
		2: func(x, y int) (int, int) { return w - 1 - x, y },
		3: func(x, y int) (int, int) { return w - 1 - x, h - 1 - y },
		4: func(x, y int) (int, int) { return x, h - 1 - y },
		5: func(x, y int) (int, int) { return y, x },
		6: func(x, y int) (int, int) { return h - 1 - y, x },
		7: func(x, y int) (int, int) { return h - 1 - y, w - 1 - x },
		8: func(x, y int) (int, int) { return y, w - 1 - x },
	}
	other := struct{ image.Image }{nrgba} // a type orient does not know
	for _, src := range []image.Image{ycc, nycc, gray, gray16, pal, rgba, nrgba, rgba64, nrgba64, cmyk, other} {
		for o, to := range shown {
			got := orient(src, o)
			b := got.Bounds()
			for y := range h {
				for x := range w {
					dx, dy := to(x, y)
					wr, wg, wb, wa := src.At(1+x, 1+y).RGBA()
					gr, gg, gb, ga := got.At(b.Min.X+dx, b.Min.Y+dy).RGBA()
					if wr != gr || wg != gg || wb != gb || wa != ga {
						t.Fatalf("%T orientation %d: pixel %d,%d differs", src, o, x, y)
					}
				}
			}
		}
	}
}

func TestDecoderPanicBecomesError(t *testing.T) {
	if _, err := decodeStill(nil, FormatPNG, Limits{}); err == nil {
		t.Error("no error")
	}
}

type failingReaderAt struct{ err error }

func (f failingReaderAt) ReadAt([]byte, int64) (int, error) { return 0, f.err }

func TestReadErrorsAreReported(t *testing.T) {
	boom := errors.New("boom")
	if _, err := inspect(failingReaderAt{boom}, 64, DefaultLimits()); !errors.Is(err, boom) {
		t.Errorf("inspect: %v", err)
	}
	absent := filepath.Join(t.TempDir(), "absent.tiff")
	if ok, err := isStill(absent, []byte("II*\x00\x08\x00\x00\x00")); ok || !errors.Is(err, os.ErrNotExist) {
		t.Errorf("isStill: %v, %v", ok, err)
	}
}

func TestUnreadableFile(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() <= 0 {
		t.Skip("file modes do not refuse the read here")
	}
	p := tmpFile(t, readStill(t, "scene.jpg"))
	if err := os.Chmod(p, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := ImageConfig(p, Limits{}); !errors.Is(err, fs.ErrPermission) {
		t.Errorf("%v", err)
	}
}

// A directory that stops short is an error, never a directory without tags.
func TestTruncatedDirectory(t *testing.T) {
	for name, s := range map[string]string{
		"short header":     "II*\x00",
		"offset past end":  "II*\x00\xff\xff\xff\x00",
		"missing entries":  "II*\x00\x08\x00\x00\x00\x05\x00",
		"not a TIFF magic": "XXXXXXXXXX",
	} {
		if d, err := readIFD(bytes.NewReader([]byte(s))); d != nil || err == nil {
			t.Errorf("%s: %v, %v", name, d, err)
		}
	}
	// Too short a header is refused before anything is sized from it.
	r := bytes.NewReader([]byte("II*\x00"))
	if n := testing.AllocsPerRun(20, func() { _, _ = readIFD(r) }); n > 1 {
		t.Errorf("short header: %v allocations", n)
	}
}

func TestHeaderBounds(t *testing.T) {
	empty := tmpFile(t, []byte("GIF89a\x00\x00\x05\x00\x00\x00\x00"))
	if _, err := ImageConfig(empty, Limits{}); !errors.Is(err, ErrUnsupportedImage) {
		t.Errorf("no width: %v", err)
	}
	// A GIF takes six bytes a pixel: the decoder's and the screen it is laid on.
	var b bytes.Buffer
	if err := gif.Encode(&b, image.NewPaletted(image.Rect(0, 0, 10, 10), color.Palette{color.Black, color.White}), nil); err != nil {
		t.Fatal(err)
	}
	p := tmpFile(t, b.Bytes())
	if _, err := ImageConfig(p, Limits{MaxMemory: 600}); err != nil {
		t.Errorf("paletted: %v", err)
	}
	if _, err := ImageConfig(p, Limits{MaxMemory: 599}); !errors.Is(err, ErrImageTooLarge) {
		t.Errorf("paletted, one byte short: %v", err)
	}
	// grid.heic is 1030x1030 (1060900 pixels) coded as 2359296: within
	// MaxPixels as a picture, and over twice it as work.
	if _, err := ImageConfig(still("grid.heic"), Limits{MaxPixels: 1179647}); !errors.Is(err, ErrImageTooLarge) {
		t.Errorf("grid over the work limit: %v", err)
	}
	if info, err := ImageConfig(still("grid.heic"), Limits{MaxPixels: 1179648}); err != nil || info.Width != 1030 || info.Height != 1030 {
		t.Errorf("grid at the work limit: %+v, %v", info, err)
	}
	img := image.NewGray(image.Rect(0, 0, 2, 3))
	for _, o := range []int{0, 9} {
		if orient(img, o) != image.Image(img) {
			t.Errorf("orientation %d changed the picture", o)
		}
	}
}

// The limits are kept small so that the fuzzer explores parsers, not memory.
func FuzzDecodeImage(f *testing.F) {
	for _, name := range []string{"scene.heic", "turned.jpg", "scene.webp", "lossless.webp"} {
		f.Add(readStill(f, name))
	}
	f.Add(grayTIFF(3, 2, []byte{1, 2, 3, 4, 5, 6}, entry{274, 3, 6}))
	f.Add(webpHeader(0x08, 8, 8))
	f.Add(ftyp("heic", "mif1"))
	f.Add(progressiveJPEG(64, 64, 2))
	f.Add(gridTIFF(32, 32, 16, zlibZeros(f, 256), false))
	f.Add(rgbTIFF(3, 2))
	lim := Limits{MaxBytes: 1 << 20, MaxPixels: 1 << 18, MaxMemory: 4 << 20}
	f.Fuzz(func(t *testing.T, b []byte) {
		p := tmpFile(t, b)
		img, info, err := DecodeImage(p, lim)
		if err != nil {
			return
		}
		if s := img.Bounds().Size(); int64(s.X)*int64(s.Y) > lim.MaxPixels {
			t.Fatalf("%+v: a %v picture over the limit", info, s)
		}
	})
}

// The three parsers this package owns read offsets and counts from the file.
func FuzzHeaders(f *testing.F) {
	f.Add(grayTIFF(3, 2, []byte{1, 2, 3, 4, 5, 6}, entry{274, 3, 6}))
	f.Add(slices.Concat([]byte("RIFF\x00\x00\x00\x00WEBP"), webpChunk("EXIF", exifBlock(8))))
	f.Add(readStill(f, "turned.jpg")[:256])
	f.Add(ftyp("mif1", "heic", "avif"))
	f.Fuzz(func(t *testing.T, b []byte) {
		r := bytes.NewReader(b)
		for _, o := range []int{jpegOrientation(r, int64(len(b))), webpOrientation(r, int64(len(b)))} {
			if o < 1 || o > 8 {
				t.Fatalf("orientation %d", o)
			}
		}
		if dir, err := readIFD(r); err == nil {
			if o := dir.orientation(); o < 1 || o > 8 {
				t.Fatalf("orientation %d", o)
			}
			_ = dir.refuse(DefaultLimits())
		}
		_, _ = sniffStill(b)
	})
}
