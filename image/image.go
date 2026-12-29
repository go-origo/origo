// Package image resizes and converts uploaded pictures for origo apps: a phone
// photo becomes an avatar or a thumbnail in one line, with no cgo and no program
// to install.
//
// Importing the package registers it as an origo module, and it needs no setup.
// Commands use it with their invocation ctx, here on a file that the client sent
// straight to storage with a drive.TemporaryUploadURL:
//
//	type NoUpload struct{ core.NotFound[NoUpload] }
//
//	func SetAvatar(ctx context.Context, in Me) (core.NoOutput, core.Err2[NoUpload, image.Invalid]) {
//		file, _, err := drive.Open(ctx, fmt.Sprintf("incoming/%d", in.User.ID))
//		if errors.Is(err, drive.ErrNotFound) {
//			return core.NoOutput{}, NoUpload{} // the client did not upload it yet
//		}
//		if err != nil {
//			return core.NoOutput{}, err
//		}
//		defer file.Close()
//		data, err := image.From(file).Orient().Cover(256, 256).ToJPEG().Bytes(ctx)
//		if err != nil {
//			return core.NoOutput{}, err
//		}
//		err = drive.Put(ctx, fmt.Sprintf("avatars/%d.jpg", in.User.ID), data)
//		return core.NoOutput{}, err
//	}
//
// A reader gives one result. For two sizes, call From twice:
//
//	photo, err := io.ReadAll(file)
//	// ...
//	small, err := image.From(bytes.NewReader(photo)).Orient().Cover(256, 256).ToJPEG().Bytes(ctx)
//	// ...
//	large, err := image.From(bytes.NewReader(photo)).Orient().Scale(1600, 1600).ToJPEG().Bytes(ctx)
//
// It reads JPEG, PNG, GIF (the first frame) and WebP (not animated), recognized by
// their content and never by a file name, and writes JPEG and PNG. Any other file,
// such as the HEIC an iPhone app may send, a damaged one or one with too many
// pixels fails with Invalid.
//
// # Metadata
//
// The result carries no metadata of the source. The GPS position that phones store
// in a photo is gone, and so is the orientation: call Orient first, or a photo taken
// with the phone upright lies on its side. The color profile is dropped too, without
// a conversion, so photos with a wide gamut, such as Display P3, lose some saturation.
//
// # Limits
//
// The size in the header is checked against IMAGE_MAX_PIXELS before anything is
// decoded, so a small file that declares a huge picture costs nothing. The default
// accepts photos of 12 megapixels. Many phones take 24 or 48: raise it to accept those.
// IMAGE_CONCURRENCY images are processed at once and the others wait, until their
// ctx ends. An image holds its place while its reader is read: pass a stored or
// already received file, not the body of a slow client.
//
// An avatar from a phone photo of 12 megapixels takes about 35 MB while it is made, and
// from one of 48 about 120 MB; a result of 2048 x 2048 takes 220 and 460 MB. The worst
// files take more, also one of less than 1 MB: up to 30 bytes for each pixel of
// IMAGE_MAX_PIXELS, times IMAGE_CONCURRENCY. That is 900 MB at the defaults, and 3 GB with
// IMAGE_MAX_PIXELS=50000000. Raise them only as far as the memory of the server allows:
// deploy:check warns above 1 GB.
//
// Reading stops when ctx ends, but decoding, resizing and encoding do not: ctx is
// checked between them. An avatar takes one CPU for 0.1 to 0.2 seconds from a photo of
// 12 megapixels and for about one from 48. A JPEG with more than 100 scans, which could
// take minutes, is Invalid. When the client need not wait for the result, bind the
// command to a queue.
//
//	IMAGE_DRIVER=go             # the default, or the name of one of Config.Drivers
//	IMAGE_MAX_PIXELS=15000000   # the default
//	IMAGE_CONCURRENCY=2         # the default
//
// Tests make pictures with origo/image/imagetest.
package image

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/drivers"
)

// Go is the built-in driver, the default of IMAGE_DRIVER. It is written in Go and
// needs no C library.
const Go = "go"

// Defaults of Config and Pending.
const (
	DefaultMaxPixels   = 15_000_000
	DefaultConcurrency = 2
	DefaultQuality     = 80
)

// The go driver takes up to worstBytes for a pixel of a crafted file, and deploy warns when
// the limits allow more than deployMemory.
const (
	worstBytes   = 30
	deployMemory = 1_000_000_000
)

// Invalid is the failure of a file that is no image, has an unsupported format, is
// damaged or has too many pixels. Its message says no more than that.
type Invalid struct {
	core.Invalid[Invalid] `code:"invalid_image" message:"the file is not a supported image, is damaged or is too large"`
}

// Config is the image module configuration. Override it in bootstrap with
// origo.Section[image.Config](cfg).
type Config struct {
	// Driver processes the images (IMAGE_DRIVER): Go, or the name of one of Drivers.
	Driver string
	// URL configures a driver of Drivers (IMAGE_URL). Go takes none. Errors never quote it.
	URL string
	// MaxPixels is the largest width times height accepted (IMAGE_MAX_PIXELS), for
	// a file and for the size Cover makes. 0 selects DefaultMaxPixels, and
	// math.MaxInt32 is the most.
	MaxPixels int
	// Concurrency is how many images are processed at once (IMAGE_CONCURRENCY).
	// 0 selects DefaultConcurrency.
	Concurrency int
	// Drivers are additional drivers besides Go. Importing the package of one adds it.
	// Append one of the app's own, which replaces an imported one with its name.
	Drivers []Driver
}

var module = origo.Register(origo.Module[Config, *state]{
	Name:    "image",
	Default: Config{Driver: Go, MaxPixels: DefaultMaxPixels},
	Env: func(c *Config, env *origo.Env) {
		c.Driver = env.String("DRIVER", c.Driver)
		c.URL = env.String("URL", c.URL)
		c.MaxPixels = env.Int("MAX_PIXELS", c.MaxPixels)
		c.Concurrency = env.Int("CONCURRENCY", c.Concurrency)
	},
	Validate: validate,
	Start:    start,
	Deploy:   deploy,
	Describe: func(s *state) string { return s.name },
})

// deploy reports limits that let a few crafted files use up the memory of the server.
func deploy(cfg Config) []string {
	pixels, n := cmp.Or(cfg.MaxPixels, DefaultMaxPixels), cmp.Or(cfg.Concurrency, DefaultConcurrency)
	if cfg.Driver != Go || float64(pixels)*float64(n)*worstBytes <= deployMemory {
		return nil
	}
	return []string{"IMAGE_MAX_PIXELS and IMAGE_CONCURRENCY together let crafted files take more than 1 GB of memory (30 bytes for each pixel of each image): lower one, unless the server has it"}
}

type state struct {
	name      string
	processor Processor
	maxPixels int
	slots     chan struct{}
}

func driver(cfg Config) (Driver, error) {
	all := append([]Driver{{Name: Go, Open: openGo}}, cfg.Drivers...)
	names := make([]string, len(all))
	for i, d := range all {
		if d.Name == cfg.Driver {
			if d.Open == nil {
				return d, fmt.Errorf("the driver %q has no Open", d.Name)
			}
			return d, nil
		}
		names[i] = d.Name
	}
	return Driver{}, fmt.Errorf("IMAGE_DRIVER is %q: use %s, or %s", cfg.Driver, strings.Join(names, ", "), drivers.Import("image", cfg.Driver))
}

func validate(cfg Config) error {
	_, err := driver(cfg)
	errs := []error{err}
	if cfg.Driver == Go && cfg.URL != "" {
		errs = append(errs, errors.New("IMAGE_URL is set, but the go driver takes none"))
	}
	if cfg.MaxPixels < 0 {
		errs = append(errs, errors.New("IMAGE_MAX_PIXELS must not be negative"))
	}
	if cfg.MaxPixels > math.MaxInt32 {
		errs = append(errs, fmt.Errorf("IMAGE_MAX_PIXELS must not be above %d", math.MaxInt32))
	}
	if cfg.Concurrency < 0 {
		errs = append(errs, errors.New("IMAGE_CONCURRENCY must not be negative"))
	}
	return errors.Join(errs...)
}

func start(cfg Config) (*state, error) {
	d, err := driver(cfg)
	if err != nil {
		return nil, err
	}
	p, err := d.Open(cfg.URL)
	if err != nil {
		return nil, err
	}
	return &state{
		name:      d.Name,
		processor: p,
		maxPixels: cmp.Or(cfg.MaxPixels, DefaultMaxPixels),
		slots:     make(chan struct{}, cmp.Or(cfg.Concurrency, DefaultConcurrency)),
	}, nil
}

// Pending is a picture and what to do with it. Its methods return a changed copy, and
// run in the order they are called once Bytes or WriteTo is.
type Pending struct {
	r    io.Reader
	read *atomic.Bool // whether r was, by any copy
	plan Plan
}

// From starts the processing of the image in r. Bytes and WriteTo read r, so a
// Pending makes one result: for several sizes, call From for each with a new reader.
func From(r io.Reader) Pending {
	return Pending{r: r, read: new(atomic.Bool), plan: Plan{Quality: DefaultQuality}}
}

func (p Pending) step(s Step) Pending {
	p.plan.Steps = append(slices.Clip(p.plan.Steps), s)
	return p
}

// Orient turns the picture upright, as the EXIF orientation of a JPEG says. It does
// nothing to a picture without one.
func (p Pending) Orient() Pending { return p.step(Step{Op: OpOrient}) }

// Scale shrinks the picture to fit in maxWidth x maxHeight and keeps its proportions.
// It never enlarges.
func (p Pending) Scale(maxWidth, maxHeight int) Pending {
	return p.step(Step{Op: OpScale, Width: maxWidth, Height: maxHeight})
}

// Cover makes the picture exactly width x height: it is resized to fill that size, a
// small one enlarged, and what sticks out is cut off evenly on both sides.
func (p Pending) Cover(width, height int) Pending {
	return p.step(Step{Op: OpCover, Width: width, Height: height})
}

// Crop keeps the rectangle of width x height whose top left corner is x, y. The parts
// of it outside the picture are left out, and Invalid is returned when none is inside.
func (p Pending) Crop(x, y, width, height int) Pending {
	return p.step(Step{Op: OpCrop, X: x, Y: y, Width: width, Height: height})
}

// ToJPEG writes the result as JPEG, with white behind transparent parts. Without
// ToJPEG or ToPNG a JPEG stays a JPEG, and any other format becomes PNG.
func (p Pending) ToJPEG() Pending {
	p.plan.Format = JPEG
	return p
}

// ToPNG writes the result as PNG, which keeps transparency.
func (p Pending) ToPNG() Pending {
	p.plan.Format = PNG
	return p
}

// Quality sets the JPEG quality, from 1 to 100. The default is DefaultQuality. PNG has
// no loss and ignores it.
func (p Pending) Quality(quality int) Pending {
	p.plan.Quality = quality
	return p
}

// Bytes processes the picture and returns the result. It fails with Invalid for a bad
// file, with the error of the reader when that fails, and with that of ctx. A second
// result from the same reader is a mistake in the app and not Invalid.
func (p Pending) Bytes(ctx context.Context) ([]byte, error) {
	s, err := module.From(ctx)
	if err != nil {
		return nil, err
	}
	p.plan.MaxPixels = s.maxPixels
	if err := p.plan.check(); err != nil {
		return nil, err
	}
	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if p.read.Swap(true) {
		return nil, errors.New("image: this reader was read for another result: call From for each result, with a new reader")
	}
	src := s.source(ctx, p.r)
	out, err := s.processor.Process(ctx, src, p.plan)
	if err != nil {
		return nil, src.cause(err)
	}
	return out, nil
}

// WriteTo processes the picture and writes the result to w. It writes nothing when the
// processing fails.
func (p Pending) WriteTo(ctx context.Context, w io.Writer) error {
	data, err := p.Bytes(ctx)
	if err != nil {
		return err
	}
	_, err = w.Write(data)
	return err
}

// Dimensions returns the size of the image in r in pixels, as stored: before Orient,
// which swaps the two for a photo taken upright. It reads the header only, so it
// accepts a file that is damaged after it or has too many pixels.
func Dimensions(ctx context.Context, r io.Reader) (width, height int, err error) {
	s, err := module.From(ctx)
	if err != nil {
		return 0, 0, err
	}
	src := s.source(ctx, r)
	h, err := readHeader(src)
	if err != nil {
		return 0, 0, src.cause(err)
	}
	return h.width, h.height, nil
}

// source reads an uploaded file until ctx ends or the file is longer than any image of
// the accepted size. It keeps its failure, so that a failing disk is not reported as a
// damaged image.
type source struct {
	ctx  context.Context
	r    io.Reader
	left int64
	err  error
}

// source allows four bytes for each pixel, as much as an uncompressed picture takes,
// and 1 MiB for the metadata of a small one.
func (s *state) source(ctx context.Context, r io.Reader) *source {
	return &source{ctx: ctx, r: r, left: 4*int64(s.maxPixels) + 1<<20}
}

func (s *source) Read(p []byte) (int, error) {
	if s.err == nil {
		s.err = s.ctx.Err()
	}
	if s.err == nil && s.left <= 0 {
		s.err = Invalid{}
	}
	if s.err != nil {
		return 0, s.err
	}
	n, err := s.r.Read(p[:min(int64(len(p)), s.left)])
	s.left -= int64(n)
	if err != nil && !errors.Is(err, io.EOF) {
		s.err = err
	}
	return n, err
}

// cause returns the failure of the source, or err when reading went well.
func (s *source) cause(err error) error {
	if s.err != nil {
		return s.err
	}
	return err
}
