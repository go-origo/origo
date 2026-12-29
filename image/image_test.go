package image_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"hash/crc32"
	stdimage "image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"testing/synctest"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/image"
	"github.com/go-origo/origo/image/imagetest"
)

var update = flag.Bool("update", false, "write the golden files")

// run builds an app and runs f inside a command, where image reads its state.
func run(t testing.TB, env map[string]string, f func(ctx context.Context), drivers ...image.Driver) error {
	t.Helper()
	var cmd *core.Command[core.NoInput, core.NoOutput]
	_, err := origo.New(origo.Options[core.App]{
		Env: origo.NewEnv(env),
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			origo.Section[image.Config](cfg).Drivers = drivers
		},
		Register: func(app *core.App) {
			cmd = app.Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
				f(ctx)
				return core.NoOutput{}, nil
			})
		},
	})
	if err != nil {
		return err
	}
	_, err = cmd.Call(t.Context(), core.NoInput{})
	return err
}

func TestContract(t *testing.T) { imagetest.Run(t, image.GoProcessor) }

func TestPendingIsImmutable(t *testing.T) {
	err := run(t, nil, func(ctx context.Context) {
		data := imagetest.PNG(100, 100)
		base := func() image.Pending { return image.From(bytes.NewReader(data)).Orient().Scale(50, 50).Scale(40, 40) }
		first := base()
		a := first.Cover(10, 10)
		_ = first.Cover(20, 20) // extends the same steps, not those of a
		out, err := a.Bytes(ctx)
		if err != nil {
			t.Fatal(err)
		}
		imagetest.AssertSize(t, out, 10, 10)
		var w bytes.Buffer
		if err := base().ToJPEG().Quality(10).WriteTo(ctx, &w); err != nil {
			t.Fatal(err)
		}
		imagetest.AssertSize(t, w.Bytes(), 40, 40)
		w.Reset()
		if err := image.From(strings.NewReader("no image")).WriteTo(ctx, &w); !errors.Is(err, image.Invalid{}) || w.Len() != 0 {
			t.Errorf("WriteTo of a bad file: %v, %d bytes written", err, w.Len())
		}
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestReaderReadTwice(t *testing.T) {
	err := run(t, nil, func(ctx context.Context) {
		photo := image.From(bytes.NewReader(imagetest.PNG(100, 100))).Orient()
		if _, err := photo.Cover(0, 1).Bytes(ctx); err == nil {
			t.Error("Cover(0, 1) worked")
		}
		if _, err := photo.Cover(20, 20).Bytes(ctx); err != nil {
			t.Fatal(err)
		}
		_, err := photo.Scale(50, 50).Bytes(ctx)
		if err == nil || errors.Is(err, image.Invalid{}) || !strings.Contains(err.Error(), "call From for each result") {
			t.Errorf("a second result: err = %v, want a plain error", err)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestDimensions(t *testing.T) {
	err := run(t, map[string]string{"IMAGE_MAX_PIXELS": "900000"}, func(ctx context.Context) {
		data := imagetest.JPEG(1200, 800) // above the limit
		w, h, err := image.Dimensions(ctx, bytes.NewReader(data[:len(data)/2]))
		if w != 1200 || h != 800 || err != nil {
			t.Errorf("Dimensions = %d, %d, %v", w, h, err)
		}
		if _, _, err := image.Dimensions(ctx, strings.NewReader("no image")); !errors.Is(err, image.Invalid{}) {
			t.Errorf("Dimensions of a text: %v", err)
		}
		comments := bytes.Repeat(append([]byte("\xff\xfe\xff\xff"), make([]byte, 65533)...), 40)
		data = slices.Concat(data[:2], comments, data[2:]) // 2.6 MB before the size
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		w, h, err = image.Dimensions(ctx, bytes.NewReader(data))
		runtime.ReadMemStats(&after)
		if w != 1200 || h != 800 || err != nil {
			t.Errorf("Dimensions after long metadata = %d, %d, %v", w, h, err)
		}
		if n := after.TotalAlloc - before.TotalAlloc; n > 1<<20 {
			t.Errorf("reading the size allocated %d bytes", n)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
}

// chunk returns a PNG chunk.
func chunk(kind string, data []byte) []byte {
	b := binary.BigEndian.AppendUint32(nil, uint32(len(data)))
	b = append(append(b, kind...), data...)
	return binary.BigEndian.AppendUint32(b, crc32.ChecksumIEEE(b[4:]))
}

func TestDecompressionBomb(t *testing.T) {
	ihdr := binary.BigEndian.AppendUint32(nil, 100_000)
	ihdr = binary.BigEndian.AppendUint32(ihdr, 100_000)
	bomb := append([]byte("\x89PNG\r\n\x1a\n"), chunk("IHDR", append(ihdr, 8, 6, 0, 0, 0))...)
	bomb = append(bomb, chunk("IDAT", []byte("x\x9c"))...)
	err := run(t, nil, func(ctx context.Context) {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		_, err := image.From(bytes.NewReader(bomb)).Bytes(ctx)
		runtime.ReadMemStats(&after)
		if !errors.Is(err, image.Invalid{}) {
			t.Errorf("err = %v, want Invalid", err)
		}
		if n := after.TotalAlloc - before.TotalAlloc; n > 1<<20 {
			t.Errorf("refusing it allocated %d bytes", n)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
}

// A picture of one column takes as many rows as there are pixels; resizing it must
// not take memory for each of them.
func TestThinImage(t *testing.T) {
	const rows = 1_000_000
	var b bytes.Buffer
	if err := png.Encode(&b, stdimage.NewGray(stdimage.Rect(0, 0, 1, rows))); err != nil {
		t.Fatal(err)
	}
	err := run(t, nil, func(ctx context.Context) {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		out, err := image.From(&b).Scale(256, 256).Bytes(ctx)
		runtime.ReadMemStats(&after)
		if err != nil {
			t.Fatal(err)
		}
		imagetest.AssertSize(t, out, 1, 256)
		if n := after.TotalAlloc - before.TotalAlloc; n > 32*rows {
			t.Errorf("a file of %d rows allocated %d bytes", rows, n)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestLimitsAndMistakes(t *testing.T) {
	errDisk := errors.New("disk failed")
	err := run(t, map[string]string{"IMAGE_MAX_PIXELS": "10000"}, func(ctx context.Context) {
		half := func() io.Reader { return bytes.NewReader(imagetest.PNG(90, 90)[:60]) }
		endless := append(imagetest.JPEG(10, 10)[:2], bytes.Repeat(append([]byte("\xff\xe2\xff\xff"), make([]byte, 65533)...), 40)...)
		for _, tc := range []struct {
			name    string
			pending image.Pending
			want    error
		}{
			{"at the limit", image.From(bytes.NewReader(imagetest.PNG(100, 100))), nil},
			{"above the limit", image.From(bytes.NewReader(imagetest.PNG(101, 100))), image.Invalid{}},
			{"endless metadata", image.From(bytes.NewReader(endless)), image.Invalid{}},
			{"crop outside", image.From(bytes.NewReader(imagetest.PNG(9, 9))).Crop(1<<62, 9, 1<<62, 5), image.Invalid{}},
			{"failing reader", image.From(io.MultiReader(half(), iotest.ErrReader(errDisk))), errDisk},
		} {
			if _, err := tc.pending.Bytes(ctx); !errors.Is(err, tc.want) {
				t.Errorf("%s: err = %v, want %v", tc.name, err, tc.want)
			}
		}
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		if _, err := image.From(half()).Bytes(canceled); !errors.Is(err, context.Canceled) {
			t.Errorf("canceled: err = %v", err)
		}
		for want, p := range map[string]image.Pending{
			"Quality is 0":        image.From(half()).Quality(0),
			"Quality is 101":      image.From(half()).Quality(101),
			"Scale to 0 x 5":      image.From(half()).Scale(0, 5),
			"Crop to 5 x -1":      image.From(half()).Crop(1, 1, 5, -1),
			"Cover to 200 x 51":   image.From(half()).Cover(200, 51),
			"above IMAGE_MAX_PIX": image.From(half()).Cover(1<<62, 1<<62),
		} {
			_, err := p.Bytes(ctx)
			if err == nil || !strings.Contains(err.Error(), want) || errors.Is(err, image.Invalid{}) {
				t.Errorf("%s: err = %v, want a plain error", want, err)
			}
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := image.From(nil).Bytes(t.Context()); err == nil {
		t.Error("Bytes worked outside an app")
	}
}

func TestJPEGSideLimit(t *testing.T) {
	err := run(t, nil, func(ctx context.Context) {
		if _, err := image.From(bytes.NewReader(imagetest.PNG(65_536, 1))).ToJPEG().Bytes(ctx); !errors.Is(err, image.Invalid{}) {
			t.Errorf("err = %v, want Invalid", err)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
}

// The first frame of a GIF may cover a part of the picture only.
func TestGIFFrameSmallerThanPicture(t *testing.T) {
	frame := stdimage.NewPaletted(stdimage.Rect(5, 5, 10, 10), color.Palette{color.RGBA{R: 255, A: 255}})
	var b bytes.Buffer
	if err := gif.EncodeAll(&b, &gif.GIF{Image: []*stdimage.Paletted{frame}, Delay: []int{0}, Config: stdimage.Config{Width: 20, Height: 10}}); err != nil {
		t.Fatal(err)
	}
	err := run(t, nil, func(ctx context.Context) {
		out, err := image.From(&b).ToPNG().Bytes(ctx)
		if err != nil {
			t.Fatal(err)
		}
		img, err := png.Decode(bytes.NewReader(out))
		if err != nil {
			t.Fatal(err)
		}
		_, _, _, outside := img.At(0, 0).RGBA()
		if r, _, _, _ := img.At(7, 7).RGBA(); img.Bounds().Dx() != 20 || r != 0xffff || outside != 0 {
			t.Errorf("bounds %v, red %x inside, alpha %x outside", img.Bounds(), r, outside)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
}

// blocking is a processor that counts the images it holds until release is closed.
type blocking struct {
	running, most atomic.Int32
	release       chan struct{}
}

func (b *blocking) Process(context.Context, io.Reader, image.Plan) ([]byte, error) {
	n := b.running.Add(1)
	defer b.running.Add(-1)
	for m := b.most.Load(); n > m && !b.most.CompareAndSwap(m, n); m = b.most.Load() {
		continue
	}
	<-b.release
	return []byte("done"), nil
}

func TestConcurrency(t *testing.T) {
	env := map[string]string{"IMAGE_DRIVER": "blocking", "IMAGE_CONCURRENCY": "2", "IMAGE_URL": "blocking://"}
	synctest.Test(t, func(t *testing.T) {
		b := &blocking{release: make(chan struct{})}
		d := image.Driver{Name: "blocking", Open: func(url string) (image.Processor, error) {
			if url != "blocking://" {
				t.Errorf("Open got the URL %q", url)
			}
			return b, nil
		}}
		err := run(t, env, func(ctx context.Context) {
			var wg sync.WaitGroup
			for range 5 {
				wg.Go(func() {
					if out, err := image.From(nil).Bytes(ctx); string(out) != "done" || err != nil {
						t.Errorf("Bytes = %q, %v", out, err)
					}
				})
			}
			synctest.Wait()
			waiting, cancel := context.WithCancel(ctx)
			cancel()
			if _, err := image.From(nil).Bytes(waiting); !errors.Is(err, context.Canceled) {
				t.Errorf("a canceled wait: %v", err)
			}
			close(b.release)
			wg.Wait()
		}, d)
		if err != nil {
			t.Fatal(err)
		}
		if n := b.most.Load(); n != 2 {
			t.Errorf("%d images were processed at once, want 2", n)
		}
	})
}

func TestConfiguration(t *testing.T) {
	broken := image.Driver{Name: "broken", Open: func(string) (image.Processor, error) { return nil, errors.New("no library") }}
	for _, tc := range []struct {
		env  map[string]string
		want string
	}{
		{map[string]string{"IMAGE_CONCURRENCY": "0", "IMAGE_MAX_PIXELS": "0"}, ""},
		{map[string]string{"IMAGE_DRIVER": "vips"}, `IMAGE_DRIVER is "vips": use go, broken`},
		{map[string]string{"IMAGE_DRIVER": "broken"}, "no library"},
		{map[string]string{"IMAGE_URL": "secret"}, "IMAGE_URL is set"},
		{map[string]string{"IMAGE_MAX_PIXELS": "-1"}, "IMAGE_MAX_PIXELS"},
		{map[string]string{"IMAGE_MAX_PIXELS": "2147483647"}, ""},
		{map[string]string{"IMAGE_MAX_PIXELS": "2147483648"}, "IMAGE_MAX_PIXELS must not be above"},
		{map[string]string{"IMAGE_CONCURRENCY": "-1"}, "IMAGE_CONCURRENCY"},
	} {
		err := run(t, tc.env, func(ctx context.Context) {
			if _, err := image.From(bytes.NewReader(imagetest.PNG(4, 4))).Bytes(ctx); err != nil {
				t.Errorf("%v: %v", tc.env, err)
			}
		}, broken)
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%v: err = %v, want %q", tc.env, err, tc.want)
		}
		if err != nil && strings.Contains(err.Error(), "secret") {
			t.Errorf("the error quotes the URL: %v", err)
		}
	}
}

// photo is a picture with smooth and with fine parts.
func photo(width, height int) stdimage.Image {
	img := stdimage.NewYCbCr(stdimage.Rect(0, 0, width, height), stdimage.YCbCrSubsampleRatio420)
	for y := range height {
		for x := range width {
			v := 255 * x / width
			if y > height/2 && (x*40/width+y*30/height)%2 == 0 {
				v = 255 - v
			}
			img.Y[img.YOffset(x, y)] = uint8(v)
			img.Cb[img.COffset(x, y)] = uint8(255 * y / height)
			img.Cr[img.COffset(x, y)] = uint8(128 + 100*x/width)
		}
	}
	return img
}

func TestGolden(t *testing.T) {
	var src bytes.Buffer
	if err := png.Encode(&src, photo(1600, 1200)); err != nil {
		t.Fatal(err)
	}
	alpha, err := os.ReadFile("testdata/alpha.webp") // lossy, with transparency
	if err != nil {
		t.Fatal(err)
	}
	from := func(b []byte) image.Pending { return image.From(bytes.NewReader(b)) }
	err = run(t, nil, func(ctx context.Context) {
		for name, p := range map[string]image.Pending{
			"cover":   from(src.Bytes()).Cover(64, 64),
			"scale":   from(src.Bytes()).Scale(90, 90),
			"slight":  from(src.Bytes()).Crop(1000, 700, 120, 90).Scale(80, 80),
			"enlarge": from(src.Bytes()).Crop(385, 705, 30, 20).Cover(90, 60),
			"alpha":   from(alpha).Cover(48, 48).ToPNG(),
			"white":   from(alpha).Cover(48, 48).ToJPEG(),
		} {
			out, err := p.Bytes(ctx)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			got, _, err := stdimage.Decode(bytes.NewReader(out))
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			file := filepath.Join("testdata", name+".png")
			if *update {
				var b bytes.Buffer
				if err := png.Encode(&b, got); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(file, b.Bytes(), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := compare(file, got); err != nil {
				t.Errorf("%s: %v", name, err)
			}
		}
	})
	if err != nil {
		t.Fatal(err)
	}
}

// compare allows a small difference: floating point rounds differently on each CPU.
func compare(file string, got stdimage.Image) error {
	raw, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	want, err := png.Decode(bytes.NewReader(raw))
	if err != nil {
		return err
	}
	if got.Bounds() != want.Bounds() {
		return fmt.Errorf("bounds %v, want %v", got.Bounds(), want.Bounds())
	}
	for y := range want.Bounds().Dy() {
		for x := range want.Bounds().Dx() {
			r, g, b, a := got.At(x, y).RGBA()
			wr, wg, wb, wa := want.At(x, y).RGBA()
			for _, c := range [][2]uint32{{r, wr}, {g, wg}, {b, wb}, {a, wa}} {
				if max(c[0], c[1])-min(c[0], c[1]) > 3*0x101 {
					return fmt.Errorf("the pixel %d, %d is %v, want %v", x, y, got.At(x, y), want.At(x, y))
				}
			}
		}
	}
	return nil
}

// BenchmarkAvatar makes an avatar of a photo of 12 megapixels.
func BenchmarkAvatar(b *testing.B) {
	var src bytes.Buffer
	if err := jpeg.Encode(&src, photo(4000, 3000), &jpeg.Options{Quality: 90}); err != nil {
		b.Fatal(err)
	}
	err := run(b, nil, func(ctx context.Context) {
		for _, bench := range []struct {
			name string
			p    func(image.Pending) image.Pending
		}{
			{"cover256", func(p image.Pending) image.Pending { return p.Orient().Cover(256, 256) }},
			{"scale2048", func(p image.Pending) image.Pending { return p.Orient().Scale(2048, 2048) }},
		} {
			b.Run(bench.name, func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					if _, err := bench.p(image.From(bytes.NewReader(src.Bytes()))).ToJPEG().Bytes(ctx); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	})
	if err != nil {
		b.Fatal(err)
	}
}
