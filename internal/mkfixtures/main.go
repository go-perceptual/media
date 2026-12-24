//go:build ignore

// Command mkfixtures writes the still-image fixtures of testdata/still. It was
// run once, on macOS with cwebp installed: the HEIC files come from Apple's
// sips and the WebP files from libwebp's cwebp, so that the decoders under test
// read what other encoders write. It is outside the build for that reason:
//
//	go run internal/mkfixtures/main.go -o testdata/still
package main

import (
	"bytes"
	"encoding/binary"
	"flag"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"log"
	"math"
	"os"
	"os/exec"
	"path/filepath"

	"golang.org/x/image/tiff"
)

const width, height = 384, 256

// scene draws shapes on gradients: enough structure for PDQ to call it a
// picture of good quality, and nothing symmetric, so a turn is visible.
func scene(seed int) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := range height {
		for x := range width {
			fx, fy := float64(x)/width, float64(y)/height
			c := color.RGBA{uint8(40 + 170*fx), uint8(60 + 120*fy), uint8(200 - 150*fx*fy), 255}
			if seed == 1 {
				if math.Hypot(fx-0.28, fy-0.38) < 0.2 {
					c = color.RGBA{245, 225, 40, 255}
				}
				if fx > 0.55 && fx < 0.9 && fy > 0.5 && fy < 0.85 {
					c = color.RGBA{20, 30, 60, 255}
				}
				if math.Abs(fy-0.2*math.Sin(9*fx)-0.7) < 0.05 {
					c = color.RGBA{255, 255, 255, 255}
				}
			} else {
				v := uint8(128 + 100*math.Sin(17*fx+3*fy)*math.Cos(11*fy-2*fx))
				c = color.RGBA{v, v / 2, 255 - v, 255}
				if math.Hypot(fx-0.7, fy-0.25) < 0.18 || fy > 0.8 && fx < 0.4 {
					c = color.RGBA{10, 10, 10, 255}
				}
			}
			img.SetRGBA(x, y, c)
		}
	}
	return img
}

// turned stores the picture the way a camera held sideways does: displaying it
// needs a quarter turn clockwise, EXIF orientation 6.
func turned(s *image.RGBA) *image.RGBA {
	d := image.NewRGBA(image.Rect(0, 0, height, width))
	for y := range width {
		for x := range height {
			d.SetRGBA(x, y, s.RGBAAt(width-1-y, x))
		}
	}
	return d
}

// withOrientation inserts an Exif APP1 segment holding one orientation tag.
func withOrientation(j []byte, o uint16) []byte {
	x := []byte("Exif\x00\x00MM\x00*\x00\x00\x00\x08\x00\x01")
	x = binary.BigEndian.AppendUint16(x, 274)
	x = binary.BigEndian.AppendUint16(x, 3)
	x = binary.BigEndian.AppendUint32(x, 1)
	x = binary.BigEndian.AppendUint16(x, o)
	x = append(x, 0, 0, 0, 0, 0, 0)
	out := append([]byte{0xff, 0xd8, 0xff, 0xe1}, binary.BigEndian.AppendUint16(nil, uint16(len(x)+2))...)
	return append(append(out, x...), j[2:]...)
}

func write(path string, encode func(io.Writer) error) {
	var b bytes.Buffer
	if err := encode(&b); err != nil {
		log.Fatal(err)
	}
	if err := os.WriteFile(path, b.Bytes(), 0o644); err != nil {
		log.Fatal(err)
	}
}

func run(name string, args ...string) {
	if out, err := exec.Command(name, args...).CombinedOutput(); err != nil {
		log.Fatalf("%s: %v: %s", name, err, out)
	}
}

func main() {
	dir := flag.String("o", "testdata/still", "output directory")
	big := flag.Bool("big", false, "write 4000x3000 pictures for timing instead")
	flag.Parse()
	if err := os.MkdirAll(*dir, 0o755); err != nil {
		log.Fatal(err)
	}
	p := func(name string) string { return filepath.Join(*dir, name) }
	q := &jpeg.Options{Quality: 90}

	pic := scene(1)
	if *big {
		pic = enlarge(pic, 4000, 3000)
	}
	write(p("scene.png"), func(w io.Writer) error { return png.Encode(w, pic) })
	write(p("scene.jpg"), func(w io.Writer) error { return jpeg.Encode(w, pic, q) })
	write(p("scene.tiff"), func(w io.Writer) error {
		return tiff.Encode(w, pic, &tiff.Options{Compression: tiff.Deflate, Predictor: true})
	})
	run("cwebp", "-quiet", "-q", "90", p("scene.png"), "-o", p("scene.webp"))
	run("sips", "-s", "format", "heic", p("scene.png"), "--out", p("scene.heic"))
	if *big {
		return
	}
	write(p("other.jpg"), func(w io.Writer) error { return jpeg.Encode(w, scene(2), q) })
	run("cwebp", "-quiet", "-lossless", p("scene.png"), "-o", p("lossless.webp"))

	var side bytes.Buffer
	if err := jpeg.Encode(&side, turned(pic), q); err != nil {
		log.Fatal(err)
	}
	write(p("turned.jpg"), func(w io.Writer) error {
		_, err := w.Write(withOrientation(side.Bytes(), 6))
		return err
	})
	// sips carries the EXIF orientation over as an irot property.
	run("sips", "-s", "format", "heic", p("turned.jpg"), "--out", p("turned.heic"))
	// Just over two 512-pixel tiles each way: if written as a grid, its tiles
	// are more than twice the picture.
	write(p("grid.png"), func(w io.Writer) error { return png.Encode(w, image.NewGray(image.Rect(0, 0, 1030, 1030))) })
	run("sips", "-s", "format", "heic", p("grid.png"), "--out", p("grid.heic"))
	for _, name := range []string{"scene.png", "grid.png"} {
		if err := os.Remove(p(name)); err != nil {
			log.Fatal(err)
		}
	}
	fmt.Println("written", *dir)
}

func enlarge(s *image.RGBA, w, h int) *image.RGBA {
	d := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			c := s.RGBAAt(x*width/w, y*height/h)
			// Noise, so the encoders have the work a photograph gives them.
			n := uint8((x*7919 + y*104729 + x*y) >> 3 & 15)
			c.R, c.G, c.B = c.R&0xf0|n, c.G&0xf0|n, c.B&0xf0|n
			d.SetRGBA(x, y, c)
		}
	}
	return d
}
