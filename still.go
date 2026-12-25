package media

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"math"
	"os"
	"slices"

	"github.com/go-images/heif"
	"golang.org/x/image/tiff"
	"golang.org/x/image/webp"
)

// Errors of the still-image functions, to be tested with errors.Is.
var (
	// ErrNotImage: the file is not a still image in a format this package knows.
	ErrNotImage = errors.New("media: not a still image")
	// ErrUnsupportedImage: the file is a picture, in a variant that is refused
	// rather than decoded wrongly: AVIF, camera RAW, animated WebP, BigTIFF,
	// a TIFF compression or colour model the decoder lacks.
	// Camera RAW is recognised by markers: a vendor layout showing none of them
	// is read as a plain TIFF, and may yield its thumbnail without an error.
	ErrUnsupportedImage = errors.New("media: unsupported image")
	// ErrImageTooLarge: the file or its picture exceeds the Limits.
	ErrImageTooLarge = errors.New("media: image exceeds the limits")
)

// Limits bounds what reading an untrusted image may cost. A zero field takes
// the value of DefaultLimits.
type Limits struct {
	// MaxBytes is the longest file read.
	MaxBytes int64
	// MaxPixels is the most pixels of one picture, read from its header before
	// any pixel buffer is allocated.
	MaxPixels int64
	// MaxMemory is the most memory decoding and turning a picture may hold,
	// estimated from the headers as each decoder allocates (planes, progressive
	// coefficients, the type it returns, block buffers, the turned copy) and
	// refused before decoding. It is not the heap of the process: garbage not yet
	// collected and the other work of the program come on top.
	MaxMemory int64
}

// DefaultLimits returns 256 MiB of file, 2^26 (67 million) pixels and 320 MiB
// of memory.
func DefaultLimits() Limits {
	return Limits{MaxBytes: 256 << 20, MaxPixels: 1 << 26, MaxMemory: 320 << 20}
}

// maxHeader is how far Classify looks for a frame header.
const maxHeader = 16 << 20

// maxPixelsCap keeps every size computation far from overflow.
const maxPixelsCap = 1 << 40

// maxAlloc is the most an int holds, whatever MaxMemory allows: a longer buffer
// cannot be made. A variable so that a 64-bit test can lower it.
var maxAlloc int64 = math.MaxInt

func (l Limits) withDefaults() Limits {
	d := DefaultLimits()
	if l.MaxBytes <= 0 {
		l.MaxBytes = d.MaxBytes
	}
	if l.MaxPixels <= 0 {
		l.MaxPixels = d.MaxPixels
	}
	l.MaxPixels = min(l.MaxPixels, maxPixelsCap)
	if l.MaxMemory <= 0 {
		l.MaxMemory = d.MaxMemory
	}
	return l
}

// The names ImageInfo.Format takes.
const (
	FormatJPEG = "jpeg"
	FormatPNG  = "png"
	FormatGIF  = "gif"
	FormatWebP = "webp"
	FormatTIFF = "tiff"
	FormatHEIF = "heif"
)

// ImageInfo is what the header of a still image says.
type ImageInfo struct {
	Format string
	// Width and Height are those of the picture DecodeImage returns, that is
	// after the orientation is applied.
	Width, Height int
	// Orientation is the EXIF orientation (1 to 8) DecodeImage applies. It is 1
	// for HEIF, whose irot and imir properties the decoder applies itself.
	Orientation int
}

// ImageConfig reads the format and dimensions of the still image at path from
// its header, without decoding any picture. It refuses what DecodeImage would
// refuse on the header alone.
func ImageConfig(path string, lim Limits) (ImageInfo, error) {
	f, size, err := openImage(path, lim.withDefaults())
	if err != nil {
		return ImageInfo{}, err
	}
	defer f.Close()
	info, err := inspect(f, size, lim.withDefaults())
	if err != nil {
		return ImageInfo{}, fmt.Errorf("%s: %w", path, err)
	}
	return info, nil
}

// DecodeImage decodes the still image at path, turned upright.
//
// Only the primary picture is returned: the first frame of a GIF, the first
// directory of a TIFF, the primary item of a HEIF file (not the video of a Live
// Photo nor the other frames of a burst).
//
// Camera RAW is refused when recognised by its markers. A vendor RAW showing
// none of them is read as a plain TIFF, so it may yield its thumbnail.
func DecodeImage(path string, lim Limits) (image.Image, ImageInfo, error) {
	lim = lim.withDefaults()
	f, size, err := openImage(path, lim)
	if err != nil {
		return nil, ImageInfo{}, err
	}
	defer f.Close()
	info, err := inspect(f, size, lim)
	if err != nil {
		return nil, ImageInfo{}, fmt.Errorf("%s: %w", path, err)
	}
	// The dimensions before the turn, which the data must agree with.
	cfg := image.Config{Width: info.Width, Height: info.Height}
	if info.Orientation >= 5 {
		cfg.Width, cfg.Height = cfg.Height, cfg.Width
	}
	if err := check(info.Format, f, size, cfg); err != nil {
		return nil, ImageInfo{}, fmt.Errorf("%s: %w", path, err)
	}
	img, err := decodeStill(io.NewSectionReader(f, 0, size), info.Format, lim)
	if err != nil {
		return nil, ImageInfo{}, fmt.Errorf("%s: %w", path, err)
	}
	// A GIF's first frame may cover only part of the screen the file declares.
	if screen := image.Rect(0, 0, cfg.Width, cfg.Height); info.Format == FormatGIF && img.Bounds() != screen {
		whole := image.NewNRGBA(screen)
		draw.Draw(whole, img.Bounds(), img, img.Bounds().Min, draw.Src)
		img = whole
	}
	return orient(img, info.Orientation), info, nil
}

func openImage(path string, lim Limits) (*os.File, int64, error) {
	// Stat before Open: opening a FIFO blocks until somebody writes to it.
	st, err := os.Stat(path)
	if err != nil {
		return nil, 0, err
	}
	if !st.Mode().IsRegular() {
		return nil, 0, fmt.Errorf("%s: %w: not a regular file", path, ErrNotImage)
	}
	if st.Size() > lim.MaxBytes {
		return nil, 0, fmt.Errorf("%s: %w: %d bytes, over MaxBytes (%d)", path, ErrImageTooLarge, st.Size(), lim.MaxBytes)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, 0, err
	}
	return f, st.Size(), nil
}

// sniffStill names the format the head of a file announces, or "" when it is
// none of the still formats. An error means it is a picture that is refused.
func sniffStill(head []byte) (string, error) {
	has := func(at int, magic string) bool {
		return len(head) >= at+len(magic) && string(head[at:at+len(magic)]) == magic
	}
	switch {
	case has(0, "\xff\xd8\xff"):
		return FormatJPEG, nil
	case has(0, "\x89PNG\r\n\x1a\n"):
		return FormatPNG, nil
	case has(0, "GIF87a"), has(0, "GIF89a"):
		return FormatGIF, nil
	case has(0, "RIFF") && has(8, "WEBP"):
		return FormatWebP, nil
	case has(0, "II*\x00"), has(0, "MM\x00*"):
		return FormatTIFF, nil
	case has(0, "II+\x00"), has(0, "MM\x00+"):
		return "", fmt.Errorf("%w: BigTIFF", ErrUnsupportedImage)
	case has(4, "ftyp"):
		return sniffFtyp(head)
	}
	return "", nil
}

// sniffFtyp tells the still pictures of the ISO base media file format from the
// films that share its ftyp box.
func sniffFtyp(head []byte) (string, error) {
	size := int(min(binary.BigEndian.Uint32(head), uint32(len(head))))
	if size < 12 {
		return "", nil
	}
	major := string(head[8:12])
	brands := []string{major}
	for at := 16; at+4 <= size; at += 4 {
		brands = append(brands, string(head[at:at+4]))
	}
	still, film := false, false
	for _, b := range brands {
		switch b {
		case "avif", "avis":
			return "", fmt.Errorf("%w: AVIF", ErrUnsupportedImage)
		case "crx ":
			return "", fmt.Errorf("%w: Canon CR3 camera RAW", ErrUnsupportedImage)
		case "heic", "heix", "heim", "heis", "mif1":
			still = true
		case "isom", "iso2", "mp41", "mp42", "qt  ":
			film = true
		}
	}
	switch {
	case major == "hevc", major == "hevx", major == "hevm", major == "hevs", major == "msf1":
		return FormatHEIF, nil
	case still && (!film || slices.Contains([]string{"heic", "heix", "heim", "heis", "mif1"}, major)):
		return FormatHEIF, nil
	}
	return "", nil
}

// inspect reads what the header says and applies the limits to it, before
// anything is allocated for pixels.
func inspect(r io.ReaderAt, size int64, lim Limits) (ImageInfo, error) {
	head := make([]byte, min(size, HeaderBytes))
	if _, err := r.ReadAt(head, 0); err != nil && err != io.EOF {
		return ImageInfo{}, err
	}
	format, err := sniffStill(head)
	if err != nil {
		return ImageInfo{}, err
	}
	whole := func() io.Reader { return io.NewSectionReader(r, 0, size) }

	var cfg image.Config
	orientation := 1
	switch format {
	case FormatJPEG:
		cfg, err = jpeg.DecodeConfig(whole())
		orientation = jpegOrientation(r, size)
	case FormatPNG:
		cfg, err = png.DecodeConfig(whole())
	case FormatGIF:
		cfg, err = gif.DecodeConfig(whole())
	case FormatWebP:
		// The animation flag of the VP8X chunk. The decoder has no frames.
		if len(head) > 20 && string(head[12:16]) == "VP8X" && head[20]&0x02 != 0 {
			return ImageInfo{}, fmt.Errorf("%w: animated WebP", ErrUnsupportedImage)
		}
		cfg, err = webp.DecodeConfig(whole())
		orientation = webpOrientation(r, size)
	case FormatTIFF:
		var dir *ifd
		if dir, err = readIFD(r); err != nil {
			break
		}
		if err = dir.refuse(lim); err != nil {
			return ImageInfo{}, err
		}
		orientation = dir.orientation()
		cfg, err = tiff.DecodeConfig(whole())
	case FormatHEIF:
		opts := heif.Options{Limits: lim.heif()}
		cfg, err = heif.DecodeConfigOptions(whole(), opts)
		if err == nil {
			// Every tile of a grid is decoded, however small the picture is
			// cropped to. Twice the limit leaves room for the padding of a grid.
			var work int64
			work, err = heif.DecodeWork(whole(), opts)
			if err == nil && work > 2*lim.MaxPixels {
				return ImageInfo{}, fmt.Errorf("%w: decoding processes %d pixels, over twice MaxPixels (%d)", ErrImageTooLarge, work, lim.MaxPixels)
			}
		}
	default:
		return ImageInfo{}, ErrNotImage
	}
	if err != nil {
		return ImageInfo{}, classifyError(err)
	}

	w, h := int64(cfg.Width), int64(cfg.Height)
	if w <= 0 || h <= 0 {
		return ImageInfo{}, fmt.Errorf("%w: %dx%d pixels", ErrUnsupportedImage, w, h)
	}
	if w > lim.MaxPixels/h {
		return ImageInfo{}, fmt.Errorf("%w: %dx%d pixels, over MaxPixels (%d)", ErrImageTooLarge, w, h, lim.MaxPixels)
	}
	// HEIF has its own, finer, estimate.
	if format != FormatHEIF {
		need, bpp, err := decodeMemory(format, r, size, cfg)
		if err != nil {
			return ImageInfo{}, err
		}
		if orientation != 1 { // the turned copy, made while the source lives
			need += w * h * bpp
		}
		if need > lim.MaxMemory {
			return ImageInfo{}, fmt.Errorf("%w: %dx%d pixels need %d bytes, over MaxMemory (%d)", ErrImageTooLarge, w, h, need, lim.MaxMemory)
		}
		// The turned copy is made outside the decoders' recover, where a make
		// longer than an int would end the program.
		if need > maxAlloc {
			return ImageInfo{}, fmt.Errorf("%w: %dx%d pixels need %d bytes, more than an int holds", ErrImageTooLarge, w, h, need)
		}
	}
	info := ImageInfo{Format: format, Width: cfg.Width, Height: cfg.Height, Orientation: orientation}
	if orientation >= 5 {
		info.Width, info.Height = info.Height, info.Width
	}
	return info, nil
}

// heif returns the limits handed to the HEIF reader, none beyond what an int
// holds: past that it would fail to make a buffer and call the file corrupt, or
// return a dimension turned negative, instead of saying too large.
func (l Limits) heif() heif.Limits {
	return heif.Limits{
		MaxBytes:  min(l.MaxBytes, maxAlloc),
		MaxPixels: min(l.MaxPixels, maxAlloc),
		MaxMemory: min(l.MaxMemory, maxAlloc),
	}
}

func bytesPerPixel(m color.Model) int64 {
	if _, ok := m.(color.Palette); ok {
		return 1
	}
	switch m {
	case color.GrayModel:
		return 1
	case color.Gray16Model:
		return 2
	case color.YCbCrModel:
		return 3
	case color.RGBA64Model, color.NRGBA64Model:
		return 8
	}
	return 4
}

// classifyError attaches this package's sentinels to a decoder's error.
func classifyError(err error) error {
	var tiffFeature tiff.UnsupportedError
	var jpegFeature jpeg.UnsupportedError
	var pngFeature png.UnsupportedError
	var tiffFormat tiff.FormatError
	switch {
	// The PNG and TIFF decoders refuse, in words of their own, dimensions whose
	// size in bytes (at 8 a pixel) overflows an int, TIFF a tile of such a size
	// too, and a dimension that does so by itself.
	case errors.As(err, &pngFeature) && pngFeature == "dimension overflow",
		errors.As(err, &tiffFormat) && (tiffFormat == "image too large" ||
			tiffFormat == "tile size is too large" || tiffFormat == "IFD value too large"),
		errors.Is(err, heif.ErrImageTooLarge), errors.Is(err, heif.ErrFileTooLarge):
		return fmt.Errorf("%w: %w", ErrImageTooLarge, err)
	case errors.Is(err, heif.ErrUnsupported),
		errors.As(err, &tiffFeature), errors.As(err, &jpegFeature), errors.As(err, &pngFeature):
		return fmt.Errorf("%w: %w", ErrUnsupportedImage, err)
	}
	return err
}

// decodeStill decodes a file whose header inspect has accepted.
func decodeStill(r io.Reader, format string, lim Limits) (img image.Image, err error) {
	// The input is untrusted and these decoders index by what it says. A panic
	// in one file must not end the scan of a whole tree.
	defer func() {
		if p := recover(); p != nil {
			img, err = nil, fmt.Errorf("media: %s decoder panicked: %v", format, p)
		}
	}()
	switch format {
	case FormatJPEG:
		img, err = jpeg.Decode(r)
	case FormatPNG:
		img, err = png.Decode(r)
	case FormatGIF:
		img, err = gif.Decode(r)
	case FormatWebP:
		img, err = webp.Decode(r)
	case FormatTIFF:
		img, err = tiff.Decode(r)
	default: // FormatHEIF
		var res *heif.Result
		res, err = heif.DecodeOptions(r, heif.Options{Limits: lim.heif()})
		if err == nil {
			img = res.Image
		}
	}
	if err != nil {
		return nil, classifyError(err)
	}
	return img, nil
}

// isStill reports whether the file at path is a still image. head is its start.
func isStill(path string, head []byte) (bool, error) {
	format, err := sniffStill(head)
	if err != nil {
		return false, fmt.Errorf("%s: %w", path, err)
	}
	switch format {
	case "":
		return false, nil
	case FormatJPEG, FormatPNG, FormatGIF:
		// The magic alone is not enough for these: their configuration must
		// read, as it always had to.
		_, _, err := image.DecodeConfig(bytes.NewReader(head))
		// A picture too large for this build is still one: decoding it says so.
		if errors.Is(classifyError(err), ErrImageTooLarge) {
			return true, nil
		}
		if err == nil || len(head) < HeaderBytes {
			return err == nil, nil
		}
		// A large colour profile pushes a JPEG's frame header past the head.
		f, err := os.Open(path)
		if err != nil {
			return false, err
		}
		defer f.Close()
		_, _, err = image.DecodeConfig(io.LimitReader(f, maxHeader))
		return err == nil, nil
	case FormatTIFF:
		// A camera RAW is a TIFF whose first picture is often a thumbnail.
		// The directory may be anywhere in the file, not in the head.
		f, err := os.Open(path)
		if err != nil {
			return false, err
		}
		defer f.Close()
		dir, err := readIFD(f)
		if err != nil {
			// A broken TIFF is still an image: decoding it says why.
			return true, nil
		}
		if err := dir.raw(); err != nil {
			return false, fmt.Errorf("%s: %w", path, err)
		}
	}
	return true, nil
}
