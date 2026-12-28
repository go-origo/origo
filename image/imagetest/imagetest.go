// Package imagetest makes pictures for tests, checks their size, and has the contract
// tests of an image.Processor.
//
//	data := imagetest.PNG(1200, 800)
//	// ... upload data and read what the app stored ...
//	imagetest.AssertSize(t, stored, 256, 256)
package imagetest

import (
	"bytes"
	stdimage "image"
	"image/color"
	"image/jpeg"
	"image/png"
	"testing"
)

// JPEG returns a JPEG file of width x height pixels.
func JPEG(width, height int) []byte {
	var b bytes.Buffer
	if err := jpeg.Encode(&b, picture(width, height), &jpeg.Options{Quality: 90}); err != nil {
		panic("imagetest: " + err.Error())
	}
	return b.Bytes()
}

// PNG returns a PNG file of width x height pixels.
func PNG(width, height int) []byte {
	var b bytes.Buffer
	if err := png.Encode(&b, picture(width, height)); err != nil {
		panic("imagetest: " + err.Error())
	}
	return b.Bytes()
}

// picture is red at the top left, green at the top right, blue at the bottom left and
// white at the bottom right, so that a turned or a cut copy looks different.
func picture(width, height int) stdimage.Image {
	img := stdimage.NewRGBA(stdimage.Rect(0, 0, width, height))
	for y := range height {
		for x := range width {
			c := color.RGBA{A: 255}
			right, bottom := x >= width/2, y >= height/2
			if right == bottom {
				c.R = 255
			}
			if right {
				c.G = 255
			}
			if bottom {
				c.B = 255
			}
			img.SetRGBA(x, y, c)
		}
	}
	return img
}

// AssertSize requires data to be an image of width x height pixels, whole and not only
// in its header.
func AssertSize(t testing.TB, data []byte, width, height int) {
	t.Helper()
	img, _, err := stdimage.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("not a JPEG or PNG image: %v", err)
	}
	b := img.Bounds()
	if b.Dx() != width || b.Dy() != height {
		t.Fatalf("the image is %d x %d, want %d x %d", b.Dx(), b.Dy(), width, height)
	}
}
