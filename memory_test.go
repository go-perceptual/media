package media

import (
	"bytes"
	"compress/lzw"
	"compress/zlib"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"os"
	"runtime"
	"runtime/debug"
	"testing"
	"time"
)

func zlibZeros(t testing.TB, n int) []byte {
	t.Helper()
	var b bytes.Buffer
	z := zlib.NewWriter(&b)
	chunk := make([]byte, 1<<16)
	for n > 0 {
		c := min(n, len(chunk))
		if _, err := z.Write(chunk[:c]); err != nil {
			t.Fatal(err)
		}
		n -= c
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// oneStripTIFF is a w by h gray TIFF of one strip with the given compression.
func oneStripTIFF(w, h int, compression uint32, strip []byte) []byte {
	entries := []entry{
		{256, 4, uint32(w)}, {257, 4, uint32(h)}, {258, 3, 8}, {259, 3, compression}, {262, 3, 1},
		{273, 4, 0}, {278, 4, uint32(h)}, {279, 4, uint32(len(strip))},
	}
	entries[5].value = uint32(8 + 2 + 12*len(entries) + 4)
	return tiffBytes(strip, entries...)
}

// oneTileTIFF is the same picture as one deflated tile.
func oneTileTIFF(w, h int, tile []byte) []byte {
	entries := []entry{
		{256, 4, uint32(w)}, {257, 4, uint32(h)}, {258, 3, 8}, {259, 3, 8}, {262, 3, 1},
		{322, 4, uint32(w)}, {323, 4, uint32(h)}, {324, 4, 0}, {325, 4, uint32(len(tile))},
	}
	entries[7].value = uint32(8 + 2 + 12*len(entries) + 4)
	return tiffBytes(tile, entries...)
}

// rgbTIFF is an uncompressed w by h RGB TIFF of one strip, all black.
func rgbTIFF(w, h int) []byte {
	le := binary.LittleEndian
	entries := []entry{
		{256, 4, uint32(w)}, {257, 4, uint32(h)}, {258, 3, 0}, {259, 3, 1}, {262, 3, 2},
		{273, 4, 0}, {277, 3, 3}, {278, 4, uint32(h)}, {279, 4, uint32(3 * w * h)},
	}
	at := uint32(8 + 2 + 12*len(entries) + 4)
	entries[2].value, entries[5].value = at, at+6
	b := tiffBytes(nil, entries...)
	le.PutUint32(b[8+2+12*2+4:], 3) // BitsPerSample holds three values
	b = le.AppendUint16(le.AppendUint16(le.AppendUint16(b, 8), 8), 8)
	return append(b, make([]byte, 3*w*h)...)
}

// pngBytes is a PNG of the given header, its picture all zeros.
func pngBytes(t testing.TB, w, h int, depth, kind, interlace byte, extra []string, data int) []byte {
	b := []byte("\x89PNG\r\n\x1a\n")
	chunk := func(name string, data []byte) {
		b = binary.BigEndian.AppendUint32(b, uint32(len(data)))
		start := len(b)
		b = append(append(b, name...), data...)
		b = binary.BigEndian.AppendUint32(b, crc32.ChecksumIEEE(b[start:]))
	}
	ihdr := binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint32(nil, uint32(w)), uint32(h))
	chunk("IHDR", append(ihdr, depth, kind, 0, 0, interlace))
	for _, name := range extra {
		if name == "PLTE" {
			chunk(name, []byte{0, 0, 0})
		} else {
			chunk(name, []byte{0, 1})
		}
	}
	chunk("IDAT", zlibZeros(t, data))
	chunk("IEND", nil)
	return b
}

func trnsPNG(t testing.TB, w, h int) []byte {
	return pngBytes(t, w, h, 16, 0, 0, []string{"tRNS"}, h*(1+2*w))
}

// progressiveJPEG is a w by h 4:4:4 progressive JPEG (w and h multiples of 8)
// of one DC scan followed by scans AC scans that code nothing.
func progressiveJPEG(w, h, scans int, app ...[]byte) []byte {
	b := []byte{0xff, 0xd8}
	segment := func(marker byte, data ...byte) {
		b = append(b, 0xff, marker)
		b = binary.BigEndian.AppendUint16(b, uint16(len(data)+2))
		b = append(b, data...)
	}
	for _, a := range app {
		segment(0xe2, a...)
	}
	segment(0xdb, append([]byte{0}, bytes.Repeat([]byte{1}, 64)...)...)
	segment(0xc2, 8, byte(h>>8), byte(h), byte(w>>8), byte(w), 3, 1, 0x11, 0, 2, 0x11, 0, 3, 0x11, 0)
	// One code of one bit in each table: DC category 0, and AC "end of band for
	// the next 16384 blocks and more", which takes 14 more bits.
	one := append([]byte{1}, make([]byte, 15)...)
	segment(0xc4, append(append([]byte{0x00}, one...), 0)...)
	segment(0xc4, append(append([]byte{0x10}, one...), 0xe0)...)
	blocks := (w / 8) * (h / 8)
	segment(0xda, 3, 1, 0, 2, 0, 3, 0, 0, 0, 0)
	b = append(b, make([]byte, (3*blocks+7)/8)...)
	// Each AC code covers 16384 blocks or more: 15 zero bits.
	eob := make([]byte, ((blocks+16383)/16384*15+7)/8)
	for range scans {
		segment(0xda, 1, 1, 0, 1, 63, 0)
		b = append(b, eob...)
	}
	return append(b, 0xff, 0xd9)
}

// decodeCost decodes a file and returns the most heap it held beyond what was
// held before, sampled, under a soft memory limit (GOMEMLIMIT).
func decodeCost(t testing.TB, b []byte, lim Limits) (peak uint64, err error) {
	t.Helper()
	p := tmpFile(t, b)
	defer debug.SetMemoryLimit(debug.SetMemoryLimit(1 << 30))
	// Collect often, so that what is measured is what is held, not left behind.
	defer debug.SetGCPercent(debug.SetGCPercent(10))
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	base := m.HeapAlloc
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		var m runtime.MemStats
		for {
			runtime.ReadMemStats(&m)
			if m.HeapAlloc > base {
				peak = max(peak, m.HeapAlloc-base)
			}
			select {
			case <-stop:
				return
			case <-time.After(time.Millisecond):
			}
		}
	}()
	_, _, err = DecodeImage(p, lim)
	close(stop)
	<-done
	return peak, err
}

// The files are a few hundred KiB at most and ask for up to 1.8 GiB.
func TestBombsAreRefusedBeforeDecoding(t *testing.T) {
	strip := zlibZeros(t, 65<<20) // one MiB over what the header implies
	var z bytes.Buffer
	// Under 512 codes, TIFF's LZW and compress/lzw write the same stream.
	w := lzw.NewWriter(&z, lzw.MSB, 8)
	_, _ = w.Write(make([]byte, 100_000))
	_ = w.Close()
	// 8 KiB of PackBits runs, 128 bytes for two.
	runs := bytes.Repeat([]byte{129, 0}, 4096)
	for name, b := range map[string][]byte{
		"deflate strip":    oneStripTIFF(8192, 8192, 8, strip),
		"deflate tile":     oneTileTIFF(8192, 8192, strip),
		"LZW strip":        oneStripTIFF(64, 64, 5, z.Bytes()),
		"PackBits strip":   oneStripTIFF(64, 64, 32773, runs),
		"long raw strip":   oneStripTIFF(64, 64, 1, make([]byte, 1<<20)),
		"progressive JPEG": progressiveJPEG(8192, 8192, 0),
		"Gray16 tRNS PNG":  trnsPNG(t, 8192, 8192),
		"JPEG scans":       progressiveJPEG(2048, 2048, 1000),
	} {
		t.Run(name, func(t *testing.T) {
			peak, err := decodeCost(t, b, Limits{})
			t.Logf("%d bytes: peak %d KiB, %v", len(b), peak>>10, err)
			if !errors.Is(err, ErrImageTooLarge) {
				t.Errorf("got %v", err)
			}
			if peak > 32<<20 {
				t.Errorf("held %d MiB to refuse", peak>>20)
			}
		})
	}
}

// Blocks that point at the same data would be inflated over and over.
func TestSharedTIFFBlocksAreRefused(t *testing.T) {
	// Noise does not compress: the tile is as long as what it holds.
	noise := make([]byte, 16*16)
	x := uint32(1)
	for i := range noise {
		x ^= x << 13
		x ^= x >> 17
		x ^= x << 5
		noise[i] = byte(x >> 8)
	}
	var z bytes.Buffer
	zw := zlib.NewWriter(&z)
	_, _ = zw.Write(noise)
	_ = zw.Close()
	tile := z.Bytes()
	b := gridTIFF(160, 160, 16, tile, true)
	if _, _, err := DecodeImage(tmpFile(t, b), Limits{}); !errors.Is(err, ErrImageTooLarge) {
		t.Errorf("got %v", err)
	}
	if _, _, err := DecodeImage(tmpFile(t, gridTIFF(160, 160, 16, tile, false)), Limits{}); err != nil {
		t.Errorf("distinct tiles: %v", err)
	}
}

// gridTIFF is a w by h gray TIFF of deflated square tiles.
func gridTIFF(w, h, side int, tile []byte, shared bool) []byte {
	le := binary.LittleEndian
	n := (w / side) * (h / side)
	entries := []entry{
		{256, 4, uint32(w)}, {257, 4, uint32(h)}, {258, 3, 8}, {259, 3, 8}, {262, 3, 1},
		{322, 4, uint32(side)}, {323, 4, uint32(side)}, {324, 4, 0}, {325, 4, 0},
	}
	at := uint32(8 + 2 + 12*len(entries) + 4)
	entries[7].value, entries[8].value = at, at+uint32(4*n)
	b := tiffBytes(nil, entries...)
	le.PutUint32(b[8+2+12*7+4:], uint32(n))
	le.PutUint32(b[8+2+12*8+4:], uint32(n))
	data := at + uint32(8*n)
	for i := range n {
		if shared {
			i = 0
		}
		b = le.AppendUint32(b, data+uint32(i*len(tile)))
	}
	for range n {
		b = le.AppendUint32(b, uint32(len(tile)))
	}
	for range n {
		b = append(b, tile...)
		if shared {
			break
		}
	}
	return b
}

func TestScanLimit(t *testing.T) {
	// One DC scan, then the others.
	if _, _, err := DecodeImage(tmpFile(t, progressiveJPEG(64, 64, maxScans-1)), Limits{}); err != nil {
		t.Errorf("%d scans: %v", maxScans, err)
	}
	if _, _, err := DecodeImage(tmpFile(t, progressiveJPEG(64, 64, maxScans)), Limits{}); !errors.Is(err, ErrImageTooLarge) {
		t.Errorf("%d scans: %v", maxScans+1, err)
	}
}

func goJPEG(t testing.TB, img image.Image) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := jpeg.Encode(&b, img, nil); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// withOrientation inserts an Exif segment into a JPEG.
func withOrientation(b []byte, o uint32) []byte {
	exif := append([]byte("Exif\x00\x00"), tiffBytes(nil, entry{274, 3, o})...)
	seg := binary.BigEndian.AppendUint16([]byte{0xff, 0xe1}, uint16(len(exif)+2))
	return append(append(append([]byte{0xff, 0xd8}, seg...), exif...), b[2:]...)
}

func goGIF(t testing.TB, screen, frame image.Rectangle) []byte {
	t.Helper()
	var b bytes.Buffer
	p := image.NewPaletted(frame, color.Palette{color.Black, color.White})
	for i := range p.Pix {
		p.Pix[i] = 1
	}
	err := gif.EncodeAll(&b, &gif.GIF{Image: []*image.Paletted{p}, Delay: []int{0},
		Config: image.Config{Width: screen.Dx(), Height: screen.Dy(), ColorModel: p.Palette}})
	if err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// Every estimate, to the byte: one less is refused, before decoding.
func TestMemoryEstimates(t *testing.T) {
	const n = 64 * 64
	read := func(name string) []byte { return readStill(t, name) }
	webpSize := func(name string) int64 { return int64(len(read(name))) }
	gray := goJPEG(t, image.NewGray(image.Rect(0, 0, 64, 64)))
	ycc := goJPEG(t, image.NewRGBA(image.Rect(0, 0, 64, 64)))
	png := func(depth, kind, interlace byte, extra ...string) []byte {
		return pngBytes(t, 64, 64, depth, kind, interlace, extra, 64*(1+64*8))
	}
	const strip = 4*n + 16 // the block buffer and the block table of a gray TIFF
	const rows = 2 * (8*64 + 1)
	// A frame header alone: all that is read before the estimate.
	sof := func(components byte, adobe bool) []byte {
		b := []byte{0xff, 0xd8}
		if adobe {
			b = append(b, "\xff\xee\x00\x0eAdobe\x00\x64\x00\x00\x00\x00\x00"...)
		}
		b = append(b, 0xff, 0xc0, 0, 8+3*components, 8, 0, 64, 0, 64, components)
		for i := range components {
			b = append(b, i+1, 0x11, 0)
		}
		return append(b, 0xff, 0xda, 0, 2)
	}
	alpha := func(filter byte) []byte {
		return append(webpHeader(0x10, 64, 64), 'A', 'L', 'P', 'H', 2, 0, 0, 0, filter, 0, 'V', 'P', '8', ' ', 0, 0, 0, 0)
	}
	for _, c := range []struct {
		name string
		b    []byte
		want int64
	}{
		{"gray JPEG", gray, n},
		{"4:2:0 JPEG", ycc, n + 2*n/4},
		{"turned 4:2:0 JPEG", withOrientation(ycc, 6), n + 2*n/4 + 3*n},
		{"progressive JPEG", progressiveJPEG(64, 64, 0), 3*n + 4*3*n},
		{"RGB JPEG", sof(3, true), 3*n + 4*n},
		{"CMYK JPEG", sof(4, true), 3*n + n + 4*n},
		{"WebP with raw alpha", alpha(0), n*3/2 + n},
		{"WebP with packed alpha", alpha(1), n*3/2 + n + 7*n + vp8lTables(int64(len(alpha(1))))},
		{"gray PNG", png(8, 0, 0), n + rows},
		{"gray PNG with tRNS", png(8, 0, 0, "tRNS"), 4*n + rows},
		{"Gray16 PNG", png(16, 0, 0), 2*n + rows},
		{"Gray16 PNG with tRNS", png(16, 0, 0, "tRNS"), 8*n + rows},
		{"RGB PNG", png(8, 2, 0), 4*n + rows},
		{"deep RGBA PNG", png(16, 6, 0), 8*n + rows},
		{"interlaced RGBA PNG", png(8, 6, 1), 6*n + rows},
		{"paletted PNG", png(8, 3, 0, "PLTE"), n + rows},
		{"GIF", goGIF(t, image.Rect(0, 0, 64, 64), image.Rect(0, 0, 64, 64)), 6 * n},
		{"lossy WebP", read("scene.webp"), 384*256*3/2 + int64(binary.LittleEndian.Uint32(read("scene.webp")[16:]))},
		{"lossless WebP", read("lossless.webp"), 7*384*256 + vp8lTables(webpSize("lossless.webp"))},
		{"gray TIFF", oneStripTIFF(64, 64, 1, make([]byte, n)), n + strip},
		{"turned gray TIFF", grayTIFF(64, 64, make([]byte, n), entry{274, 3, 3}), n + strip + n},
		{"RGB TIFF", rgbTIFF(64, 64), 4*n + 12*n + 16},
		{"tiled TIFF", gridTIFF(64, 64, 16, zlibZeros(t, 256), false), n + 4*256 + 16*16},
	} {
		p := tmpFile(t, c.b)
		if _, err := ImageConfig(p, Limits{MaxMemory: c.want}); err != nil {
			t.Errorf("%s: at %d bytes: %v", c.name, c.want, err)
		}
		if _, err := ImageConfig(p, Limits{MaxMemory: c.want - 1}); !errors.Is(err, ErrImageTooLarge) {
			t.Errorf("%s: at %d bytes less one: %v", c.name, c.want, err)
		}
	}
}

// The estimate is not under what the decoder really holds.
func TestAcceptedPicturesStayWithinTheEstimate(t *testing.T) {
	const n = 2048 * 2048
	for _, c := range []struct {
		name string
		b    []byte
		need int64
	}{
		{"deflate gray TIFF", oneStripTIFF(2048, 2048, 8, zlibZeros(t, n)), 5*n + 16},
		{"raw RGB TIFF", rgbTIFF(2048, 2048), 4*n + 12*n + 16},
		{"progressive JPEG", progressiveJPEG(2048, 2048, 0), 15 * n},
		{"Gray16 tRNS PNG", trnsPNG(t, 2048, 2048), 8*n + 2*(8*2048+1)},
		{"turned JPEG", withOrientation(goJPEG(t, image.NewRGBA(image.Rect(0, 0, 2048, 2048))), 6), n * 9 / 2},
	} {
		peak, err := decodeCost(t, c.b, Limits{MaxMemory: c.need})
		t.Logf("%s: peak %d KiB, estimate %d KiB, %v", c.name, peak>>10, c.need>>10, err)
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
		}
		// The slack is what the race detector adds: it does not elide the
		// temporary that growing a buffer makes.
		if peak > uint64(c.need)+8<<20 {
			t.Errorf("%s: held %d bytes, estimated %d", c.name, peak, c.need)
		}
	}
}

func TestSmallGIFFrameIsLaidOnTheScreen(t *testing.T) {
	p := tmpFile(t, goGIF(t, image.Rect(0, 0, 100, 100), image.Rect(3, 4, 5, 6)))
	img, info, err := DecodeImage(p, Limits{})
	if err != nil || img.Bounds() != image.Rect(0, 0, 100, 100) || info.Width != 100 || info.Height != 100 {
		t.Fatal(img.Bounds(), info, err)
	}
	if r, _, _, _ := img.At(3, 4).RGBA(); r != 0xffff {
		t.Error("the frame is not where the file puts it")
	}
	if _, _, _, a := img.At(0, 0).RGBA(); a != 0 {
		t.Error("the rest of the screen is not transparent")
	}
}

func TestLargeColourProfileIsStillAnImage(t *testing.T) {
	p := tmpFile(t, progressiveJPEG(64, 64, 0, make([]byte, 65000), make([]byte, 65000)))
	if k, err := Classify(p); k != KindImage || err != nil {
		t.Fatal(k, err)
	}
	// Magic followed by nothing readable is still not one.
	junk := append([]byte("\xff\xd8\xff"), make([]byte, 2*HeaderBytes)...)
	if err := os.WriteFile(p, junk, 0o644); err != nil {
		t.Fatal(err)
	}
	if k, err := Classify(p); k != KindOther || err != nil {
		t.Fatal(k, err)
	}
}
