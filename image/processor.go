package image

import (
	"context"
	"fmt"
	"io"

	"github.com/go-origo/origo/internal/drivers"
)

// Driver opens a Processor, selected by its name with IMAGE_DRIVER.
type Driver struct {
	Name string
	// Open returns the processor for IMAGE_URL, which is empty when not set. Its
	// error must never quote url.
	Open func(url string) (Processor, error)
}

// RegisterDriver adds d to the Config.Drivers of every app of the program, and returns d. A
// driver package calls it, so that importing the package is enough:
//
//	var Driver = image.RegisterDriver(image.Driver{...})
func RegisterDriver(d Driver) Driver {
	return drivers.Register(d, func(c *Config) *[]Driver { return &c.Drivers })
}

// Processor carries out a whole Plan at once, so that a native library decodes and
// encodes one time. It is used by several goroutines, at most Config.Concurrency.
type Processor interface {
	// Process reads an image from src and returns the encoded result. It returns
	// Invalid for a file it cannot read, for one with more than p.MaxPixels pixels,
	// which it finds out before it decodes, and for a JPEG with hundreds of scans,
	// which takes minutes. The result has no metadata.
	// It returns the error of ctx when ctx ends, at the latest after the step
	// that is running. When src fails, any error will do: the caller of the
	// app gets the one of src.
	Process(ctx context.Context, src io.Reader, p Plan) ([]byte, error)
}

// Plan is what a Processor does with an image. Its values are checked: sizes are
// positive and Quality is from 1 to 100.
type Plan struct {
	// Steps run in order.
	Steps []Step
	// Format of the result. Empty keeps JPEG and makes PNG of any other format.
	Format Format
	// Quality of a JPEG result.
	Quality int
	// MaxPixels is the largest width times height to decode.
	MaxPixels int
}

// Format is the encoding of a result.
type Format string

// Formats of a result.
const (
	JPEG Format = "jpeg"
	PNG  Format = "png"
)

// Step is one change of the picture. X and Y are for OpCrop, Width and Height for all
// but OpOrient.
type Step struct {
	Op                  Op
	X, Y, Width, Height int
}

// Op says what a Step does, as the method of Pending with the same name.
type Op string

// Operations of a Step.
const (
	OpOrient Op = "Orient"
	OpScale  Op = "Scale"
	OpCover  Op = "Cover"
	OpCrop   Op = "Crop"
)

// check reports arguments that no file could make right: a mistake in the app, so its
// error is not Invalid.
func (p Plan) check() error {
	if p.Quality < 1 || p.Quality > 100 {
		return fmt.Errorf("image: Quality is %d: use 1 to 100", p.Quality)
	}
	for _, s := range p.Steps {
		if s.Op == OpOrient {
			continue
		}
		if s.Width < 1 || s.Height < 1 {
			return fmt.Errorf("image: %s to %d x %d: the width and the height must be positive", s.Op, s.Width, s.Height)
		}
		if s.Op == OpCover && tooLarge(s.Width, s.Height, p.MaxPixels) {
			return fmt.Errorf("image: Cover to %d x %d is above IMAGE_MAX_PIXELS", s.Width, s.Height)
		}
	}
	return nil
}

func tooLarge(width, height, maxPixels int) bool { return width > maxPixels/height }
