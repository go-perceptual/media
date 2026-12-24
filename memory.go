package media

// What each decoder allocates, read from the headers before it runs. The
// decoders are not asked to bound themselves: none of them can.

import (
	"bufio"
	"compress/zlib"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"io"

	"golang.org/x/image/tiff/lzw"
)

// maxScans bounds the scans of a JPEG. Every scan of a progressive one walks
// every block of the picture, so a file of empty scans costs hours. Encoders
// write about ten.
const maxScans = 100

// vp8lTables bounds the entropy tables of a lossless WebP: 2600 groups of five
// trees, about 140 MiB, and never more than the file can describe.
func vp8lTables(size int64) int64 { return min(140<<20, 2048*min(size, 1<<20)) }

// decodeMemory estimates the most memory the decoder of a picture holds at one
// time, and the bytes per pixel of what it returns. cfg's dimensions have passed
// MaxPixels. A header it cannot read as the decoder would is an error, never a
// smaller estimate.
func decodeMemory(format string, r io.ReaderAt, size int64, cfg image.Config) (need, bpp int64, err error) {
	w, h := int64(cfg.Width), int64(cfg.Height)
	bpp = bytesPerPixel(cfg.ColorModel)
	switch format {
	case FormatJPEG:
		need, err = jpegMemory(r, size, cfg)
		return need, bpp, err
	case FormatPNG:
		bpp, interlaced, err := pngLayout(r, size)
		if err != nil {
			return 0, 0, err
		}
		need = w * h * bpp
		if interlaced { // the passes live beside the picture, the last is half of it
			need += need / 2
		}
		// Two rows of at most 8 bytes a pixel, allocated before any is read.
		need += 2 * (8*w + 1)
		return need, bpp, nil
	case FormatGIF:
		// The frame, its copy when interlaced, and the screen it is laid on.
		return w * h * 6, 4, nil
	case FormatWebP:
		need, err = webpMemory(r, size, w, h)
		return need, bpp, err
	case FormatTIFF:
		t, err := tiffLayout(r, size, cfg)
		if err != nil {
			return 0, 0, fmt.Errorf("%w: %w", ErrUnsupportedImage, err)
		}
		// The block buffer grows by copying. A block of a power of two bytes
		// doubles once more when full, and with the buffers left behind that
		// is four times the block, as measured.
		return w*h*bpp + 4*t.blockBytes + 16*t.blocks, bpp, nil
	}
	return w * h * bpp, bpp, nil
}

// walkJPEG calls fn for every marker segment of a JPEG, with its data, until fn
// returns false. It finds markers as image/jpeg does: anything between them is
// skipped, and a stuffed or restart marker has no data. The error says the walk
// stopped before the end of the file, which a file cut short does not.
func walkJPEG(r io.ReaderAt, size int64, fn func(marker byte, data []byte) bool) error {
	b := bufio.NewReaderSize(io.NewSectionReader(r, 2, max(size-2, 0)), 1<<16)
	// Every turn takes a byte or returns, so size turns reach the end.
	for range size {
		c, err := b.ReadByte()
		if err != nil {
			return beforeTheEnd(err)
		}
		if c != 0xff {
			continue
		}
		for c == 0xff {
			if c, err = b.ReadByte(); err != nil {
				return beforeTheEnd(err)
			}
		}
		if c == 0xd9 {
			return nil
		}
		if c == 0 || c >= 0xd0 && c <= 0xd8 {
			continue
		}
		var n [2]byte
		if _, err := io.ReadFull(b, n[:]); err != nil {
			return beforeTheEnd(err)
		}
		// Peek refuses the negative length of a segment shorter than its own.
		length := int(binary.BigEndian.Uint16(n[:])) - 2
		data, err := b.Peek(length)
		if err != nil {
			return beforeTheEnd(err)
		}
		if !fn(c, data) {
			return nil
		}
		_, _ = b.Discard(length)
	}
	return nil
}

// beforeTheEnd keeps the errors which are not the end of the data.
func beforeTheEnd(err error) error {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return nil
	}
	return fmt.Errorf("%w: a JPEG the estimate cannot read: %w", ErrUnsupportedImage, err)
}

// jpegMemory counts the sample planes, the coefficients a progressive picture
// keeps until its last scan, and the conversion of RGB and CMYK pictures.
func jpegMemory(r io.ReaderAt, size int64, cfg image.Config) (int64, error) {
	w, h := int64(cfg.Width), int64(cfg.Height)
	var sof []byte
	progressive, adobe := false, false
	err := walkJPEG(r, size, func(marker byte, data []byte) bool {
		switch marker {
		case 0xc0, 0xc1, 0xc2:
			if sof == nil { // the decoder refuses a second one, too late
				sof, progressive = append([]byte(nil), data...), marker == 0xc2
			}
		case 0xee: // transform 0 says the components are not YCbCr
			adobe = adobe || len(data) >= 12 && string(data[:5]) == "Adobe" && data[11] == 0
		}
		return true // an Adobe segment counts wherever it is
	})
	if err != nil {
		return 0, err
	}
	n := 0
	if len(sof) >= 6 {
		n = int(sof[5])
	}
	if n < 1 || n > 4 || len(sof) < 6+3*n {
		// DecodeConfig read a frame header this walk did not.
		return 0, fmt.Errorf("%w: a JPEG frame header the estimate cannot read", ErrUnsupportedImage)
	}
	var hs, vs [4]int64
	hmax, vmax := int64(1), int64(1)
	for i := range n {
		hs[i], vs[i] = int64(sof[7+3*i]>>4), int64(sof[7+3*i]&15)
		if n == 1 { // a lone component is never subsampled
			hs[i], vs[i] = 1, 1
		}
		hmax, vmax = max(hmax, hs[i]), max(vmax, vs[i])
	}
	mxx, myy := (w+8*hmax-1)/(8*hmax), (h+8*vmax-1)/(8*vmax)
	full := 64 * mxx * hmax * myy * vmax
	need := full
	if n > 1 {
		need = 3 * full
		// As image/jpeg: chroma planes are smaller only when the ratio is one
		// image.YCbCr has, which excludes four rows of luma to one of chroma.
		if hs[0] == hmax && vs[0] == vmax && hs[1] == hs[2] && vs[1] == vs[2] && vmax <= 2*vs[1] {
			need = full + 2*(64*mxx*hs[1]*myy*vs[1])
		}
	}
	if n == 4 {
		need += full + 4*w*h // the black plane and the converted picture
	} else if n == 3 && (adobe || sof[6] == 'R' && sof[9] == 'G' && sof[12] == 'B') {
		// Whether image/jpeg then converts also depends on the last APP0 it
		// sees, so either sign counts.
		need += 4 * w * h
	}
	if progressive {
		for i := range n {
			need += 256 * mxx * myy * hs[i] * vs[i]
		}
	}
	return need, nil
}

// pngLayout returns the bytes per pixel of the picture image/png will return,
// which a tRNS chunk widens and png.DecodeConfig does not see.
func pngLayout(r io.ReaderAt, size int64) (bpp int64, interlaced bool, err error) {
	// image/png skips the chunks it does not know, even before IHDR: only an
	// IHDR that comes first is known to be the one it will read.
	var first [21]byte
	if n, _ := r.ReadAt(first[:], 8); n < len(first) || string(first[:8]) != "\x00\x00\x00\x0dIHDR" {
		return 0, false, fmt.Errorf("%w: a PNG header the estimate cannot read", ErrUnsupportedImage)
	}
	ihdr := first[8:]
	depth, kind := ihdr[8], ihdr[9]
	// Unless the chunks up to the picture say otherwise: a walk that stops
	// early keeps the widest picture.
	transparent := true
	var head [8]byte
	for at, i := int64(8), 0; i < maxSegments && at+8 <= size; i++ {
		if _, err := r.ReadAt(head[:], at); err != nil {
			break
		}
		if string(head[4:]) == "IDAT" {
			transparent = false
		}
		if s := string(head[4:]); s == "IDAT" || s == "tRNS" {
			break
		}
		at += 12 + int64(binary.BigEndian.Uint32(head[:4]))
	}
	wide := int64(1)
	if depth == 16 {
		wide = 2
	}
	switch {
	case kind == 3:
		bpp = 1
	case kind == 0 && !transparent:
		bpp = wide
	default:
		bpp = 4 * wide
	}
	return bpp, ihdr[12] != 0, nil
}

func webpMemory(r io.ReaderAt, size, w, h int64) (int64, error) {
	var lossy, lossless, alpha, packedAlpha bool
	var head [9]byte
	var data int64 // x/image/vp8 allocates what the chunk declares
	at, i := int64(12), 0
	for ; i < maxSegments && at+8 <= size; i++ {
		n, err := r.ReadAt(head[:], at)
		if n < 8 || err != nil && err != io.EOF {
			return 0, fmt.Errorf("%w: a WebP chunk the estimate cannot read: %w", ErrUnsupportedImage, err)
		}
		switch string(head[:4]) {
		case "VP8 ":
			lossy = true
		case "VP8L":
			lossless = true
		case "ALPH":
			alpha = true
			packedAlpha = packedAlpha || n == 9 && head[8]&3 != 0
		}
		length := int64(binary.LittleEndian.Uint32(head[4:8]))
		if string(head[:4]) == "VP8 " {
			data = max(data, length)
		}
		at += 8 + length + length&1
	}
	if i == maxSegments { // chunks left unread: assume the worst
		alpha, packedAlpha = true, true
		// The decoder stops at the first picture: one seen is the one it reads.
		if !lossy && !lossless {
			data = 8<<24 + 1<<19 // the most vp8 reads: eight partitions and the first
		}
	} else if !lossy && !lossless {
		return 0, fmt.Errorf("%w: a WebP without a picture the estimate can find", ErrUnsupportedImage)
	}
	// A lossless stream is decoded into 4 bytes per pixel. Its colour index
	// transform writes a second such buffer beside one at most half as wide, and
	// the images of the other transforms are under one byte per pixel.
	l := 7*w*h + vp8lTables(size)
	if lossless {
		return l + data, nil
	}
	need := data + (w+15)/16*((h+15)/16)*384 // 4:2:0 macroblocks
	if alpha {
		need += w * h
	}
	if packedAlpha {
		need += l
	}
	return need, nil
}

// tiffBlocks is how x/image/tiff will cut the picture: strips or tiles.
type tiffBlocks struct {
	d           *ifd
	compression uint32
	offsets     uint16 // the tags that locate the blocks
	counts      uint16
	blocks      int64
	blockBytes  int64 // what one block holds, by the header
}

func tiffLayout(r io.ReaderAt, size int64, cfg image.Config) (tiffBlocks, error) {
	d, err := readIFD(r)
	if err != nil {
		return tiffBlocks{}, err
	}
	// A tag left out has the decoder's default. One that is there and cannot
	// be read is not taken for that default.
	for _, tag := range []uint16{tagTileWidth, tagTileLength, tagRowsPerStrip, tagCompression, tagBitsPerSample} {
		if _, ok := d.entries[tag]; ok && len(d.values(r, size, tag, 16)) == 0 {
			return tiffBlocks{}, errBadTIFF
		}
	}
	w, h := int64(cfg.Width), int64(cfg.Height)
	t := tiffBlocks{d: d, compression: d.tags[tagCompression], offsets: tagStripOffsets, counts: tagStripByteCounts}
	bw, bh := w, h
	if tw := int64(d.tags[tagTileWidth]); tw != 0 {
		bw, bh = tw, int64(d.tags[tagTileLength])
		t.offsets, t.counts = tagTileOffsets, tagTileByteCounts
	} else if rows := int64(d.tags[tagRowsPerStrip]); rows > 0 && rows < h {
		bh = rows
	}
	// The decoder's own rules; what breaks them it refuses before allocating.
	if bw <= 0 || bh <= 0 || bw > maxPixelsCap/bh {
		return tiffBlocks{}, errBadTIFF
	}
	samples, bits := int64(1), int64(1)
	if v := d.values(r, size, tagBitsPerSample, 16); len(v) > 0 {
		samples, bits = int64(len(v)), int64(min(v[0], 16))
	}
	t.blocks = (w + bw - 1) / bw * ((h + bh - 1) / bh)
	t.blockBytes = (bw*samples*bits + 7) / 8 * bh
	return t, nil
}

// check refuses, before anything is decoded, what would make a decoder work or
// allocate beyond what the header implies. It reads the whole picture data.
func check(format string, r io.ReaderAt, size int64, cfg image.Config) error {
	switch format {
	case FormatJPEG:
		scans := 0
		err := walkJPEG(r, size, func(marker byte, _ []byte) bool {
			if marker == 0xda {
				scans++
			}
			return scans <= maxScans
		})
		if scans > maxScans {
			return fmt.Errorf("%w: more than %d JPEG scans", ErrImageTooLarge, maxScans)
		}
		return err
	case FormatTIFF:
		return checkTIFF(r, size, cfg)
	}
	return nil
}

// checkTIFF inflates every strip or tile into nothing and refuses one that
// holds more than its header says: x/image/tiff would buffer up to 8 bytes per
// pixel of it, whatever the pixel format. What it cannot read it refuses.
func checkTIFF(r io.ReaderAt, size int64, cfg image.Config) error {
	t, err := tiffLayout(r, size, cfg)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrUnsupportedImage, err)
	}
	offsets := t.d.values(r, size, t.offsets, t.blocks)
	counts := t.d.values(r, size, t.counts, t.blocks)
	if int64(len(offsets)) < t.blocks || int64(len(counts)) < t.blocks {
		return fmt.Errorf("%w: TIFF without the place of every strip or tile", ErrUnsupportedImage)
	}
	// Blocks that share their data would be read again and again, by any
	// compression: all are counted before any is inflated.
	var total int64
	for i := range t.blocks {
		if total += int64(counts[i]); total > 2*size+t.blocks {
			return fmt.Errorf("%w: TIFF blocks add up to more than twice the file", ErrImageTooLarge)
		}
	}
	for i := range t.blocks {
		n := int64(counts[i])
		block := io.NewSectionReader(r, int64(offsets[i]), n)
		var got int64
		var err error
		switch t.compression {
		case 0, 1: // none
			got = n - 1024 // some writers pad
		case 5: // LZW
			z := lzw.NewReader(block, lzw.MSB, 8)
			got, err = io.Copy(io.Discard, io.LimitReader(z, t.blockBytes+1))
			_ = z.Close()
		case 8, 32946: // Deflate
			var z io.ReadCloser
			if z, err = zlib.NewReader(block); err == nil {
				got, err = io.Copy(io.Discard, io.LimitReader(z, t.blockBytes+1))
				_ = z.Close()
			}
		case 32773: // PackBits
			got, err = packBitsLen(bufio.NewReader(block), t.blockBytes)
		case 3, 4: // CCITT stops at the block's height
			return nil
		default:
			return fmt.Errorf("%w: TIFF compression %d", ErrUnsupportedImage, t.compression)
		}
		if got > t.blockBytes {
			return fmt.Errorf("%w: a TIFF strip or tile holds more than the %d bytes its header says", ErrImageTooLarge, t.blockBytes)
		}
		// The decoder reads no further than a whole block.
		if err != nil && got < t.blockBytes {
			return fmt.Errorf("%w: a TIFF strip or tile cannot be read: %w", ErrUnsupportedImage, err)
		}
	}
	return nil
}

// packBitsLen is the length of the unpacked data, counted until it passes most.
// Data that ends inside a run is an error, as it is to the decoder.
func packBitsLen(r *bufio.Reader, most int64) (n int64, err error) {
	for n <= most {
		c, err := r.ReadByte()
		if err == io.EOF {
			break
		}
		if err != nil {
			return n, err
		}
		switch code := int(int8(c)); {
		case code >= 0:
			got, err := r.Discard(code + 1)
			n += int64(got)
			if err != nil {
				return n, io.ErrUnexpectedEOF
			}
		case code != -128:
			if _, err := r.ReadByte(); err != nil {
				return n, io.ErrUnexpectedEOF
			}
			n += int64(1 - code)
		}
	}
	return n, nil
}
