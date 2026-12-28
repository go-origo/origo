package image

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"image"
	"image/color/palette"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"os"
	"testing"
	"testing/iotest"
)

// exif returns EXIF data with one entry, in big endian.
func exif(tag, kind, value uint16) []byte {
	b := []byte("MM\x00*\x00\x00\x00\x08\x00\x01")
	b = binary.BigEndian.AppendUint16(b, tag)
	b = binary.BigEndian.AppendUint16(b, kind)
	b = append(b, 0, 0, 0, 1)
	b = binary.BigEndian.AppendUint16(b, value)
	return append(b, 0, 0)
}

func segment(marker byte, data []byte) []byte {
	b := binary.BigEndian.AppendUint16([]byte{0xff, marker}, uint16(2+len(data)))
	return append(b, data...)
}

func TestJPEGOrientation(t *testing.T) {
	const orientation, short = 0x0112, 3
	good := append([]byte("Exif\x00\x00"), exif(orientation, short, 6)...)
	far := bytes.Clone(good)
	copy(far[10:], "\xff\xff\xff\xff") // the offset of the directory
	many := bytes.Clone(good)
	many[14] = 0xff // the number of entries
	soi := "\xff\xd8"
	join := func(parts ...[]byte) []byte {
		return append([]byte(soi), bytes.Join(parts, nil)...)
	}
	for _, tc := range []struct {
		name string
		file []byte
		want int
	}{
		{"first segment", join(segment(0xe1, good)), 6},
		{"after another segment and padding", join(segment(0xe0, []byte("JFIF")), []byte{0xff, 0xff}, segment(0xe1, good)), 6},
		{"after an XMP segment", join(segment(0xe1, []byte("http://ns.adobe.com/xap/1.0/")), segment(0xe1, good)), 6},
		{"after the picture starts", join(segment(0xda, nil), segment(0xe1, good)), 1},
		{"more entries than data, the tag first", join(segment(0xe1, many)), 6},
		{"directory outside", join(segment(0xe1, far)), 1},
		{"another tag", join(segment(0xe1, append([]byte("Exif\x00\x00"), exif(0x010f, short, 6)...))), 1},
		{"another type", join(segment(0xe1, append([]byte("Exif\x00\x00"), exif(orientation, 2, 6)...))), 1},
		{"value 0", join(segment(0xe1, append([]byte("Exif\x00\x00"), exif(orientation, short, 0)...))), 1},
		{"value 9", join(segment(0xe1, append([]byte("Exif\x00\x00"), exif(orientation, short, 9)...))), 1},
		{"bad length", []byte(soi + "\xff\xe1\x00\x00Exif\x00\x00"), 1},
		{"no segment", []byte(soi), 1},
		{"empty", nil, 1},
	} {
		if got := jpegOrientation(tc.file); got != tc.want {
			t.Errorf("%s: orientation = %d, want %d", tc.name, got, tc.want)
		}
	}
	whole := join(segment(0xe1, good))
	for n := range whole {
		if got := jpegOrientation(whole[:n]); got != 1 {
			t.Errorf("cut to %d bytes: orientation = %d, want 1", n, got)
		}
	}
}

func TestScanLimit(t *testing.T) {
	const sequential, progressive, dht, sos = 0xc0, 0xc2, 0xc4, 0xda
	scan := append(segment(sos, make([]byte, 6)), "data\xff\x00\xff\xd0data"...) // an escaped 0xff and a restart
	file := func(frame byte, scans int) []byte {
		b := append([]byte("\xff\xd8"), segment(0xe2, bytes.Repeat([]byte{0xff, sos}, 500))...) // not scans
		b = append(b, segment(frame, make([]byte, 9))...)
		for range scans {
			b = append(append(b, segment(dht, nil)...), scan...)
		}
		return append(b, 0xff, 0xff, 0xd9) // with padding
	}
	for _, tc := range []struct {
		name string
		file []byte
		ok   bool
	}{
		{"sequential, one for each component", file(sequential, 4), true},
		{"sequential, one more", file(sequential, 5), false},
		{"progressive, the most", file(progressive, 100), true},
		{"progressive, one more", file(progressive, 101), false},
		{"another picture after the end", append(file(progressive, 100), file(progressive, 100)...), true},
	} {
		for _, r := range []io.Reader{bytes.NewReader(tc.file), iotest.OneByteReader(bytes.NewReader(tc.file))} {
			got, err := io.ReadAll(&scanLimit{r: r})
			if tc.ok && (err != nil || !bytes.Equal(got, tc.file)) || !tc.ok && !errors.Is(err, Invalid{}) {
				t.Errorf("%s: %d of %d bytes, err = %v", tc.name, len(got), len(tc.file), err)
			}
		}
	}
}

func FuzzOrientation(f *testing.F) {
	f.Add(segment(0xe1, append([]byte("Exif\x00\x00"), exif(0x0112, 3, 6)...)))
	f.Add([]byte("\xff\xe1\x00\x10Exif\x00\x00II*\x00\x08\x00\x00\x00"))
	f.Fuzz(func(t *testing.T, segments []byte) {
		if o := jpegOrientation(append([]byte{0xff, 0xd8}, segments...)); o < 1 || o > 8 {
			t.Fatalf("orientation = %d", o)
		}
		if o := exifOrientation(segments); o < 1 || o > 8 {
			t.Fatalf("orientation = %d", o)
		}
	})
}

// FuzzFrom feeds uploads to the go driver: each gives a picture of the size asked for,
// or Invalid.
func FuzzFrom(f *testing.F) {
	for _, data := range seeds() {
		f.Add(data, uint16(3), uint16(5), false)
		f.Add(data, uint16(200), uint16(1), true)
	}
	f.Fuzz(func(t *testing.T, data []byte, w, h uint16, crop bool) {
		width, height := int(w)+1, int(h)+1
		const maxPixels = 1 << 16
		plan := Plan{Steps: []Step{{Op: OpOrient}}, Format: JPEG, Quality: 50, MaxPixels: maxPixels}
		if crop {
			plan.Steps = append(plan.Steps, Step{Op: OpCrop, X: height / 9, Y: width / 9, Width: width, Height: height})
		} else {
			plan.Steps = append(plan.Steps, Step{Op: OpScale, Width: width, Height: height}, Step{Op: OpCover, Width: 7, Height: 9})
		}
		out, err := goProcessor{}.Process(context.Background(), bytes.NewReader(data), plan)
		if err != nil {
			if !errors.Is(err, Invalid{}) {
				t.Fatal(err)
			}
			return
		}
		got, err := readHeader(bytes.NewReader(out))
		if err != nil || got.format != JPEG {
			t.Fatalf("the result is no JPEG: %v", err)
		}
		if !crop && (got.width != 7 || got.height != 9) {
			t.Fatalf("the result is %d x %d", got.width, got.height)
		}
	})
}

// seeds returns a small picture in each format the go driver reads.
func seeds() [][]byte {
	img := image.NewPaletted(image.Rect(0, 0, 16, 9), palette.Plan9)
	for i := range img.Pix {
		img.Pix[i] = byte(i)
	}
	var j, p, g bytes.Buffer
	if err := errors.Join(jpeg.Encode(&j, img, nil), png.Encode(&p, img), gif.Encode(&g, img, nil)); err != nil {
		panic(err)
	}
	w, err := os.ReadFile("testdata/alpha.webp")
	if err != nil {
		panic(err)
	}
	oriented := append(append([]byte("\xff\xd8"), segment(0xe1, append([]byte("Exif\x00\x00"), exif(0x0112, 3, 6)...))...), j.Bytes()[2:]...)
	return [][]byte{oriented, p.Bytes(), g.Bytes(), w}
}
