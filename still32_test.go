package media

import (
	"errors"
	"image/png"
	"strconv"
	"testing"

	"github.com/go-images/heif"
	"golang.org/x/image/tiff"
)

// The messages are those of the decoders on a 32-bit build, held here on every
// platform.
func TestClassifyError(t *testing.T) {
	for _, c := range []struct {
		err  error
		want error
	}{
		{png.UnsupportedError("dimension overflow"), ErrImageTooLarge},
		{tiff.FormatError("image too large"), ErrImageTooLarge},
		{tiff.FormatError("IFD value too large"), ErrImageTooLarge},
		{tiff.FormatError("tile size is too large"), ErrImageTooLarge},
		{heif.ErrImageTooLarge, ErrImageTooLarge},
		{heif.ErrFileTooLarge, ErrImageTooLarge},
		{heif.ErrUnsupported, ErrUnsupportedImage},
		{png.UnsupportedError("compression method"), ErrUnsupportedImage},
		{tiff.FormatError("zero-size image"), nil},
	} {
		got := classifyError(c.err)
		if !errors.Is(got, c.err) {
			t.Errorf("%v: lost in %v", c.err, got)
		}
		for _, s := range []error{ErrImageTooLarge, ErrUnsupportedImage} {
			if errors.Is(got, s) != (s == c.want) {
				t.Errorf("%v: %v", c.err, got)
			}
		}
	}
}

// The HEIF reader is told of nothing an int cannot hold.
func TestHEIFLimitsStopAtAnInt(t *testing.T) {
	old := maxAlloc
	defer func() { maxAlloc = old }()
	given := Limits{MaxBytes: 1 << 20, MaxPixels: 1 << 21, MaxMemory: 1 << 22}
	if got := given.heif(); got != (heif.Limits{MaxBytes: 1 << 20, MaxPixels: 1 << 21, MaxMemory: 1 << 22}) {
		t.Errorf("within an int: %+v", got)
	}
	maxAlloc = 100_000
	if got := given.heif(); got != (heif.Limits{MaxBytes: 100_000, MaxPixels: 100_000, MaxMemory: 100_000}) {
		t.Errorf("beyond an int: %+v", got)
	}
	// 384x256 is within 100000 pixels, and needs more than that in bytes.
	if _, _, err := DecodeImage(still("scene.heic"), Limits{}); !errors.Is(err, ErrImageTooLarge) {
		t.Errorf("over maxAlloc: %v", err)
	}
}

// Only a 32-bit decoder refuses these dimensions: a 1-bit picture within every
// limit here, in one tile whose size at 8 bytes a pixel is 2^31.
func TestTIFFTileBeyondAnInt(t *testing.T) {
	if strconv.IntSize != 32 {
		t.Skip("a 64-bit int holds the size of this tile")
	}
	p := tmpFile(t, tiffBytes(nil,
		entry{256, 4, 16384}, entry{257, 4, 16383}, entry{258, 3, 1}, entry{259, 3, 1}, entry{262, 3, 1},
		entry{322, 4, 16384}, entry{323, 4, 16384}, entry{324, 4, 8}, entry{325, 4, 0}))
	_, _, err := DecodeImage(p, Limits{MaxPixels: 1 << 29, MaxMemory: 1 << 30})
	var format tiff.FormatError
	if !errors.Is(err, ErrImageTooLarge) || !errors.As(err, &format) || format != "tile size is too large" {
		t.Errorf("%v", err)
	}
}
