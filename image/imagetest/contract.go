package imagetest

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	stdimage "image"
	"image/color"
	"image/color/palette"
	"image/gif"
	"image/jpeg"
	"image/png"
	"strings"
	"sync"
	"testing"

	"github.com/go-origo/origo/image"
)

// webp is a lossless WebP file of picture(24, 16).
const webp = "UklGRjgAAABXRUJQVlA4TCsAAAAvF8ADAB8gEEjeHzqN+RcQFPwf3fxHZA+AMNtokpOc5P2PIKL/UalPYNsTAA=="

var (
	red    = color.RGBA{R: 255, A: 255}
	green  = color.RGBA{G: 255, A: 255}
	blue   = color.RGBA{B: 255, A: 255}
	white  = color.RGBA{R: 255, G: 255, B: 255, A: 255}
	upside = [4]color.RGBA{red, green, blue, white} // the quarters of picture, by row
)

// Run checks what every image.Processor must do: the formats, the steps, the eight
// EXIF orientations, the limits and the errors.
func Run(t *testing.T, p image.Processor) {
	t.Helper()
	const maxPixels = 1_000_000
	process := func(t *testing.T, data []byte, format image.Format, steps ...image.Step) []byte {
		t.Helper()
		out, err := p.Process(t.Context(), bytes.NewReader(data), image.Plan{Steps: steps, Format: format, Quality: 90, MaxPixels: maxPixels})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	t.Run("formats", func(t *testing.T) {
		for name, data := range files() {
			for _, format := range []image.Format{image.JPEG, image.PNG, ""} {
				out := process(t, data, format)
				want := format
				if format == "" {
					want = image.PNG
					if name == "jpeg" {
						want = image.JPEG
					}
				}
				if _, got, err := stdimage.DecodeConfig(bytes.NewReader(out)); err != nil || got != string(want) {
					t.Errorf("%s to %q: got format %q, %v, want %q", name, format, got, err, want)
				}
				assertQuarters(t, out, 24, 16, upside)
			}
		}
	})
	t.Run("orientations", func(t *testing.T) {
		for _, order := range []binary.AppendByteOrder{binary.BigEndian, binary.LittleEndian} {
			for orientation := 1; orientation <= 8; orientation++ {
				data := oriented(orientation, 48, 32, order)
				orient := image.Step{Op: image.OpOrient}
				assertQuarters(t, process(t, data, image.PNG, orient), 48, 32, upside)
				assertQuarters(t, process(t, data, image.PNG, orient, image.Step{Op: image.OpScale, Width: 24, Height: 24}), 24, 16, upside)
				assertQuarters(t, process(t, data, image.PNG, orient, image.Step{Op: image.OpCover, Width: 20, Height: 20}), 20, 20, upside)
				// The green quarter and as much of the white one below it.
				assertQuarters(t, process(t, data, image.PNG, orient, image.Step{Op: image.OpCrop, X: 24, Y: 0, Width: 24, Height: 32}), 24, 32, [4]color.RGBA{green, green, white, white})
				if t.Failed() {
					t.Fatalf("orientation %d, %v", orientation, order)
				}
			}
		}
	})
	t.Run("sizes", func(t *testing.T) {
		for _, tc := range []struct {
			step image.Step
			w, h int
		}{
			{image.Step{Op: image.OpScale, Width: 60, Height: 60}, 60, 40},
			{image.Step{Op: image.OpScale, Width: 600, Height: 20}, 30, 20},
			{image.Step{Op: image.OpScale, Width: 1000, Height: 1000}, 120, 80}, // never enlarged
			{image.Step{Op: image.OpScale, Width: 1, Height: 1}, 1, 1},
			{image.Step{Op: image.OpCover, Width: 30, Height: 70}, 30, 70},
			{image.Step{Op: image.OpCover, Width: 200, Height: 50}, 200, 50},
			{image.Step{Op: image.OpCrop, X: 100, Y: 70, Width: 50, Height: 50}, 20, 10}, // cut at the edge
			{image.Step{Op: image.OpCrop, X: -10, Y: -10, Width: 50, Height: 50}, 40, 40},
		} {
			AssertSize(t, process(t, PNG(120, 80), image.PNG, tc.step), tc.w, tc.h)
		}
	})
	t.Run("transparency", func(t *testing.T) {
		img := stdimage.NewNRGBA(stdimage.Rect(0, 0, 16, 16)) // all transparent
		for i := range img.Pix[:8*img.Stride] {
			img.Pix[i] = 255 // the upper half white
		}
		var b bytes.Buffer
		if err := png.Encode(&b, img); err != nil {
			t.Fatal(err)
		}
		assertQuarters(t, process(t, b.Bytes(), image.JPEG), 16, 16, [4]color.RGBA{white, white, white, white})
		assertQuarters(t, process(t, b.Bytes(), image.PNG), 16, 16, [4]color.RGBA{white, white, {}, {}})
	})
	t.Run("metadata", func(t *testing.T) {
		for _, format := range []image.Format{image.JPEG, image.PNG, ""} {
			out := process(t, oriented(6, 48, 32, binary.BigEndian), format)
			if bytes.Contains(out, []byte("Exif")) || bytes.Contains(out, []byte("eXIf")) {
				t.Errorf("the result as %q still has EXIF data", format)
			}
		}
	})
	t.Run("invalid", func(t *testing.T) {
		bad := map[string][]byte{
			"empty": nil,
			"text":  []byte("a file with another content, whatever its name says"),
			"large": PNG(1001, 1000),
			"scans": progressive(1000),
		}
		for name, data := range files() {
			bad["half a "+name] = data[:len(data)/2]
		}
		for name, data := range bad {
			_, err := p.Process(t.Context(), bytes.NewReader(data), image.Plan{Quality: 80, MaxPixels: maxPixels})
			if !errors.Is(err, image.Invalid{}) {
				t.Errorf("%s: err = %v, want image.Invalid", name, err)
			}
		}
	})
	t.Run("scans", func(t *testing.T) {
		AssertSize(t, process(t, progressive(20), image.PNG), 8, 8)
	})
	t.Run("canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, err := p.Process(ctx, bytes.NewReader(JPEG(64, 64)), image.Plan{Quality: 80, MaxPixels: maxPixels})
		if !errors.Is(err, context.Canceled) {
			t.Errorf("err = %v, want context.Canceled", err)
		}
	})
	t.Run("concurrent", func(t *testing.T) {
		data := JPEG(120, 80)
		plan := image.Plan{Steps: []image.Step{{Op: image.OpCover, Width: 10, Height: 10}}, Format: image.PNG, Quality: 80, MaxPixels: maxPixels}
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				out, err := p.Process(t.Context(), bytes.NewReader(data), plan)
				if err != nil {
					t.Error(err)
					return
				}
				if c, err := png.DecodeConfig(bytes.NewReader(out)); err != nil || c.Width != 10 || c.Height != 10 {
					t.Errorf("concurrent result: %d x %d, %v", c.Width, c.Height, err)
				}
			})
		}
		wg.Wait()
	})
}

// files returns picture(24, 16) in each format a Processor reads.
func files() map[string][]byte {
	img := picture(24, 16)
	frame := stdimage.NewPaletted(img.Bounds(), palette.WebSafe)
	for y := range 16 {
		for x := range 24 {
			frame.Set(x, y, img.At(x, y))
		}
	}
	// A second frame, all black: the result shows the first.
	second := stdimage.NewPaletted(img.Bounds(), palette.WebSafe)
	var b bytes.Buffer
	if err := gif.EncodeAll(&b, &gif.GIF{Image: []*stdimage.Paletted{frame, second}, Delay: []int{0, 0}}); err != nil {
		panic("imagetest: " + err.Error())
	}
	w, err := base64.StdEncoding.DecodeString(webp)
	if err != nil {
		panic("imagetest: " + err.Error())
	}
	return map[string][]byte{"jpeg": JPEG(24, 16), "png": PNG(24, 16), "gif": b.Bytes(), "webp": w}
}

// progressive returns a gray JPEG of 8 x 8 pixels that is sent in many scans.
func progressive(scans int) []byte {
	const (
		tables = "\xff\xdb\x00\x43\x00" + // the quantization table, 64 times 1
			"\x01\x01\x01\x01\x01\x01\x01\x01\x01\x01\x01\x01\x01\x01\x01\x01" +
			"\x01\x01\x01\x01\x01\x01\x01\x01\x01\x01\x01\x01\x01\x01\x01\x01" +
			"\x01\x01\x01\x01\x01\x01\x01\x01\x01\x01\x01\x01\x01\x01\x01\x01" +
			"\x01\x01\x01\x01\x01\x01\x01\x01\x01\x01\x01\x01\x01\x01\x01\x01" +
			"\xff\xc4\x00\x14\x00\x01\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00" // the bit 0 says "no change"
		frame = "\xff\xc2\x00\x0b\x08\x00\x08\x00\x08\x01\x01\x11\x00"
		first = "\xff\xda\x00\x08\x01\x01\x00\x00\x00\x01\x00" // the average of the block, without its last bit,
		last  = "\xff\xda\x00\x08\x01\x01\x00\x00\x00\x10\x00" // and that bit, again and again
	)
	return []byte("\xff\xd8" + tables + frame + first + strings.Repeat(last, scans-1) + "\xff\xd9")
}

// oriented returns a JPEG that shows picture(width, height) once turned as its EXIF
// orientation says.
func oriented(orientation, width, height int, order binary.AppendByteOrder) []byte {
	upright := picture(width, height)
	sw, sh := width, height
	if orientation >= 5 {
		sw, sh = height, width
	}
	stored := stdimage.NewRGBA(stdimage.Rect(0, 0, sw, sh))
	for y := range height {
		for x := range width {
			// Where the pixel x, y of the upright picture is stored.
			var sx, sy int
			switch orientation {
			case 1:
				sx, sy = x, y
			case 2:
				sx, sy = sw-1-x, y
			case 3:
				sx, sy = sw-1-x, sh-1-y
			case 4:
				sx, sy = x, sh-1-y
			case 5:
				sx, sy = y, x
			case 6:
				sx, sy = y, sh-1-x
			case 7:
				sx, sy = sw-1-y, sh-1-x
			case 8:
				sx, sy = sw-1-y, x
			}
			stored.Set(sx, sy, upright.At(x, y))
		}
	}
	var b bytes.Buffer
	if err := jpeg.Encode(&b, stored, &jpeg.Options{Quality: 95}); err != nil {
		panic("imagetest: " + err.Error())
	}
	exif := []byte("Exif\x00\x00II*\x00")
	if strings.HasPrefix(order.String(), "Big") {
		exif = []byte("Exif\x00\x00MM\x00*")
	}
	exif = order.AppendUint32(exif, 8)                                                // the directory starts after this header
	exif = order.AppendUint16(exif, 1)                                                // with one entry:
	exif = order.AppendUint16(exif, 0x0112)                                           // the orientation,
	exif = order.AppendUint16(exif, 3)                                                // a short,
	exif = order.AppendUint32(exif, 1)                                                // one of them,
	exif = order.AppendUint16(exif, uint16(orientation))                              //nolint:gosec // G115: 1 to 8
	exif = append(exif, make([]byte, 6)...)                                           // padding, and no second directory
	segment := binary.BigEndian.AppendUint16([]byte{0xff, 0xe1}, uint16(2+len(exif))) //nolint:gosec // G115: 34
	return bytes.Join([][]byte{b.Bytes()[:2], segment, exif, b.Bytes()[2:]}, nil)
}

// assertQuarters requires an image of width x height whose quarters have the colors
// want: top left, top right, bottom left, bottom right.
func assertQuarters(t *testing.T, data []byte, width, height int, want [4]color.RGBA) {
	t.Helper()
	img, _, err := stdimage.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	if b := img.Bounds(); b.Dx() != width || b.Dy() != height {
		t.Errorf("the image is %d x %d, want %d x %d", b.Dx(), b.Dy(), width, height)
		return
	}
	for i, want := range want {
		x, y := width/4+i%2*(width/2), height/4+i/2*(height/2)
		got := color.RGBAModel.Convert(img.At(x, y)).(color.RGBA)
		if !near(got.R, want.R) || !near(got.G, want.G) || !near(got.B, want.B) || !near(got.A, want.A) {
			t.Errorf("the pixel %d, %d is %v, want about %v", x, y, got, want)
		}
	}
}

func near(a, b uint8) bool { return max(a, b)-min(a, b) <= 40 }
