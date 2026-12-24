package media

import (
	"image"
	"image/draw"
)

// orient turns a picture upright according to an EXIF orientation from 1 to 8.
func orient(img image.Image, o int) image.Image {
	if o < 2 || o > 8 {
		return img
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	dw, dh := w, h
	if o >= 5 {
		dw, dh = h, w
	}
	// from gives the source position of the destination pixel (x, y).
	from := func(x, y int) (int, int) {
		switch o {
		case 2:
			return w - 1 - x, y
		case 3:
			return w - 1 - x, h - 1 - y
		case 4:
			return x, h - 1 - y
		case 5:
			return y, x
		case 6:
			return y, h - 1 - x
		case 7:
			return w - 1 - y, h - 1 - x
		}
		return w - 1 - y, x
	}
	r := image.Rect(0, 0, dw, dh)
	// packed moves pixels of bpp bytes without looking at them.
	packed := func(dst []byte, dstStride int, src []byte, srcStride, bpp int) {
		for y := range dh {
			for x := range dw {
				sx, sy := from(x, y)
				copy(dst[y*dstStride+x*bpp:][:bpp], src[sy*srcStride+sx*bpp:])
			}
		}
	}
	// planar keeps a JPEG's or WebP's colour planes, at full resolution: a
	// quarter turn of a 4:2:2 picture has no subsampling ratio of its own.
	planar := func(s *image.YCbCr) *image.YCbCr {
		d := image.NewYCbCr(r, image.YCbCrSubsampleRatio444)
		for y := range dh {
			for x := range dw {
				sx, sy := from(x, y)
				sx, sy = sx+b.Min.X, sy+b.Min.Y
				i := y*d.YStride + x
				c := s.COffset(sx, sy)
				d.Y[i] = s.Y[s.YOffset(sx, sy)]
				d.Cb[i], d.Cr[i] = s.Cb[c], s.Cr[c]
			}
		}
		return d
	}
	switch s := img.(type) {
	case *image.YCbCr:
		return planar(s)
	case *image.NYCbCrA:
		d := &image.NYCbCrA{YCbCr: *planar(&s.YCbCr), A: make([]byte, dw*dh), AStride: dw}
		packed(d.A, dw, s.A, s.AStride, 1)
		return d
	case *image.Gray:
		d := image.NewGray(r)
		packed(d.Pix, d.Stride, s.Pix, s.Stride, 1)
		return d
	case *image.Gray16:
		d := image.NewGray16(r)
		packed(d.Pix, d.Stride, s.Pix, s.Stride, 2)
		return d
	case *image.Paletted:
		d := image.NewPaletted(r, s.Palette)
		packed(d.Pix, d.Stride, s.Pix, s.Stride, 1)
		return d
	case *image.RGBA:
		d := image.NewRGBA(r)
		packed(d.Pix, d.Stride, s.Pix, s.Stride, 4)
		return d
	case *image.NRGBA:
		d := image.NewNRGBA(r)
		packed(d.Pix, d.Stride, s.Pix, s.Stride, 4)
		return d
	case *image.RGBA64:
		d := image.NewRGBA64(r)
		packed(d.Pix, d.Stride, s.Pix, s.Stride, 8)
		return d
	case *image.NRGBA64:
		d := image.NewNRGBA64(r)
		packed(d.Pix, d.Stride, s.Pix, s.Stride, 8)
		return d
	case *image.CMYK:
		d := image.NewCMYK(r)
		packed(d.Pix, d.Stride, s.Pix, s.Stride, 4)
		return d
	}
	// Whatever a decoder may return next.
	s := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.Draw(s, s.Rect, img, b.Min, draw.Src)
	d := image.NewRGBA(r)
	packed(d.Pix, d.Stride, s.Pix, s.Stride, 4)
	return d
}
