package media

// What each decoder allocates, read from the headers before it runs. The
// decoders are not asked to bound themselves: none of them can.

import (
	"bufio"
	"compress/zlib"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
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
// MaxPixels.
func decodeMemory(format string, r io.ReaderAt, size int64, cfg image.Config) (need, bpp int64) {
	w, h := int64(cfg.Width), int64(cfg.Height)
	bpp = bytesPerPixel(cfg.ColorModel)
	switch format {
	case FormatJPEG:
		return jpegMemory(r, size, cfg), bpp
	case FormatPNG:
		bpp, interlaced := pngLayout(r, size)
		need = w * h * bpp
		if interlaced { // the passes live beside the picture, the last is half of it
			need += need / 2
		}
		// Two rows of at most 8 bytes a pixel, allocated before any is read.
		need += 2 * (8*w + 1)
		return need, bpp
	case FormatGIF:
		// The frame, its copy when interlaced, and the screen it is laid on.
		return w * h * 6, 4
	case FormatWebP:
		return webpMemory(r, size, w, h), bpp
	case FormatTIFF:
		// A directory that gives no layout gives no block: the picture alone.
		t, _ := tiffLayout(r, size, cfg)
		// The block buffer grows by copying. A block of a power of two bytes
		// doubles once more when full, and with the buffers left behind that
		// is four times the block, as measured.
		return w*h*bpp + 4*t.blockBytes + 16*t.blocks, bpp
	}
	return w * h * bpp, bpp
}

// walkJPEG calls fn for every marker segment of a JPEG, with its data, until fn
// returns false. It finds markers as image/jpeg does: anything between them is
// skipped, and a stuffed or restart marker has no data.
func walkJPEG(r io.ReaderAt, size int64, fn func(marker byte, data []byte) bool) {
	b := bufio.NewReaderSize(io.NewSectionReader(r, 2, max(size-2, 0)), 1<<16)
	for {
		c, err := b.ReadByte()
		if err != nil {
			return
		}
		if c != 0xff {
			continue
		}
		for c == 0xff {
			if c, err = b.ReadByte(); err != nil {
				return
			}
		}
		if c == 0xd9 {
			return
		}
		if c == 0 || c >= 0xd0 && c <= 0xd8 {
			continue
		}
		var n [2]byte
		if _, err := io.ReadFull(b, n[:]); err != nil {
			return
		}
		// Peek refuses the negative length of a segment shorter than its own.
		length := int(binary.BigEndian.Uint16(n[:])) - 2
		data, err := b.Peek(length)
		if err != nil || !fn(c, data) {
			return
		}
		_, _ = b.Discard(length)
	}
}

// jpegMemory counts the sample planes, the coefficients a progressive picture
// keeps until its last scan, and the conversion of RGB and CMYK pictures.
func jpegMemory(r io.ReaderAt, size int64, cfg image.Config) int64 {
	w, h := int64(cfg.Width), int64(cfg.Height)
	var sof []byte
	progressive, adobe := false, false
	walkJPEG(r, size, func(marker byte, data []byte) bool {
		switch marker {
		case 0xc0, 0xc1, 0xc2:
			if sof == nil { // the decoder refuses a second one, too late
				sof, progressive = append([]byte(nil), data...), marker == 0xc2
			}
		case 0xee:
			adobe = adobe || len(data) >= 12 && string(data[:5]) == "Adobe"
		}
		return true // an Adobe segment counts wherever it is
	})
	n := 0
	if len(sof) >= 6 {
		n = int(sof[5])
	}
	if n < 1 || n > 4 || len(sof) < 6+3*n {
		return w * h * 8 // DecodeConfig read a frame header this walk did not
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
		if hs[0] == hmax && vs[0] == vmax && hs[1] == hs[2] && vs[1] == vs[2] {
			need = full + 2*(64*mxx*hs[1]*myy*vs[1])
		}
	}
	if n == 4 {
		need += full + 4*w*h // the black plane and the converted picture
	} else if n == 3 && (adobe || cfg.ColorModel == color.RGBAModel) {
		need += 4 * w * h
	}
	if progressive {
		for i := range n {
			need += 256 * mxx * myy * hs[i] * vs[i]
		}
	}
	return need
}

// pngLayout returns the bytes per pixel of the picture image/png will return,
// which a tRNS chunk widens and png.DecodeConfig does not see.
func pngLayout(r io.ReaderAt, size int64) (bpp int64, interlaced bool) {
	var ihdr [13]byte
	_, _ = r.ReadAt(ihdr[:], 16)
	depth, kind := ihdr[8], ihdr[9]
	transparent := true // unless the chunks up to the picture say otherwise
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
	return bpp, ihdr[12] != 0
}

func webpMemory(r io.ReaderAt, size, w, h int64) int64 {
	var lossless, alpha, packedAlpha bool
	var head [9]byte
	at, i := int64(12), 0
	for ; i < maxSegments && at+8 <= size; i++ {
		n, _ := r.ReadAt(head[:], at)
		if n < 8 {
			break
		}
		switch string(head[:4]) {
		case "VP8L":
			lossless = true
		case "ALPH":
			alpha = true
			packedAlpha = packedAlpha || n == 9 && head[8]&3 != 0
		}
		length := int64(binary.LittleEndian.Uint32(head[4:8]))
		at += 8 + length + length&1
	}
	if i == maxSegments { // chunks left unread: assume the worst
		alpha, packedAlpha = true, true
	}
	// A lossless stream is decoded into 4 bytes per pixel. Its colour index
	// transform writes a second such buffer beside one at most half as wide, and
	// the images of the other transforms are under one byte per pixel.
	l := 7*w*h + vp8lTables(size)
	if lossless {
		return l
	}
	need := (w + 15) / 16 * ((h + 15) / 16) * 384 // 4:2:0 macroblocks
	if alpha {
		need += w * h
	}
	if packedAlpha {
		need += l
	}
	return need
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
		walkJPEG(r, size, func(marker byte, _ []byte) bool {
			if marker == 0xda {
				scans++
			}
			return scans <= maxScans
		})
		if scans > maxScans {
			return fmt.Errorf("%w: more than %d JPEG scans", ErrImageTooLarge, maxScans)
		}
	case FormatTIFF:
		return checkTIFF(r, size, cfg)
	}
	return nil
}

// checkTIFF inflates every strip or tile into nothing and refuses one that
// holds more than its header says: x/image/tiff would buffer up to 8 bytes per
// pixel of it, whatever the pixel format.
func checkTIFF(r io.ReaderAt, size int64, cfg image.Config) error {
	t, err := tiffLayout(r, size, cfg)
	if err != nil {
		return nil // the decoder says why
	}
	offsets := t.d.values(r, size, t.offsets, t.blocks)
	counts := t.d.values(r, size, t.counts, t.blocks)
	if int64(len(offsets)) < t.blocks || int64(len(counts)) < t.blocks {
		return nil // the decoder refuses it before reading a block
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
		switch t.compression {
		case 0, 1: // none
			got = n - 1024 // some writers pad
		case 5: // LZW
			z := lzw.NewReader(block, lzw.MSB, 8)
			got, _ = io.Copy(io.Discard, io.LimitReader(z, t.blockBytes+1))
			_ = z.Close()
		case 8, 32946: // Deflate
			z, err := zlib.NewReader(block)
			if err != nil {
				continue // the decoder reads in another order: check the rest
			}
			got, _ = io.Copy(io.Discard, io.LimitReader(z, t.blockBytes+1))
			_ = z.Close()
		case 32773: // PackBits
			got = packBitsLen(bufio.NewReader(block), t.blockBytes)
		default: // CCITT stops at the block's height; the rest is refused
			return nil
		}
		if got > t.blockBytes {
			return fmt.Errorf("%w: a TIFF strip or tile holds more than the %d bytes its header says", ErrImageTooLarge, t.blockBytes)
		}
	}
	return nil
}

// packBitsLen is the length of the unpacked data, counted until it passes most.
func packBitsLen(r *bufio.Reader, most int64) (n int64) {
	for n <= most {
		c, err := r.ReadByte()
		if err != nil {
			break
		}
		switch code := int(int8(c)); {
		case code >= 0:
			got, err := r.Discard(code + 1)
			n += int64(got)
			if err != nil {
				return n
			}
		case code != -128:
			if _, err := r.ReadByte(); err != nil {
				return n
			}
			n += int64(1 - code)
		}
	}
	return n
}
