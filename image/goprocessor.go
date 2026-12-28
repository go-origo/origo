package image

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"math"

	"golang.org/x/image/draw"
	"golang.org/x/image/webp"
)

// decoders are the formats the go driver reads. The table replaces the registry of the
// image package, to which any import of the app may add a decoder.
var decoders = []struct {
	format Format
	magic  string // ? matches any byte
	config func(io.Reader) (image.Config, error)
	decode func(io.Reader) (image.Image, error)
}{
	{JPEG, "\xff\xd8\xff", jpeg.DecodeConfig, jpeg.Decode},
	{PNG, "\x89PNG\r\n\x1a\n", png.DecodeConfig, png.Decode},
	{"gif", "GIF8?a", gif.DecodeConfig, gif.Decode},
	{"webp", "RIFF????WEBPVP8", webp.DecodeConfig, webp.Decode},
}

const longestMagic = 15

func matches(b []byte, magic string) bool {
	if len(b) < len(magic) {
		return false
	}
	for i := range len(magic) {
		if magic[i] != '?' && magic[i] != b[i] {
			return false
		}
	}
	return true
}

// header is the start of an image file.
type header struct {
	format        Format
	width, height int
	decode        func(io.Reader) (image.Image, error)
}

// maxHeader is how far into a file its size may be. Photos with a second picture in
// their metadata, such as a depth map, need some megabytes.
const maxHeader = 16 << 20

func readHeader(r io.Reader) (header, error) {
	var h header
	r = io.LimitReader(r, maxHeader)
	start := make([]byte, longestMagic)
	if _, err := io.ReadFull(r, start); err != nil {
		return h, Invalid{}
	}
	for _, d := range decoders {
		if !matches(start, d.magic) {
			continue
		}
		cfg, err := d.config(io.MultiReader(bytes.NewReader(start), r))
		if err != nil || cfg.Width < 1 || cfg.Height < 1 {
			return h, Invalid{}
		}
		h.format, h.width, h.height, h.decode = d.format, cfg.Width, cfg.Height, d.decode
		return h, nil
	}
	return h, Invalid{}
}

func openGo(string) (Processor, error) { return goProcessor{}, nil }

type goProcessor struct{}

func (goProcessor) Process(ctx context.Context, src io.Reader, p Plan) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var read bytes.Buffer // what readHeader takes from src
	h, err := readHeader(io.TeeReader(src, &read))
	if err != nil {
		return nil, err
	}
	if tooLarge(h.width, h.height, p.MaxPixels) {
		return nil, Invalid{}
	}
	orientation := 1
	file := io.MultiReader(&read, src)
	if h.format == JPEG {
		orientation = jpegOrientation(read.Bytes())
		file = &scanLimit{r: file}
	}
	img, err := h.decode(file)
	if err != nil {
		return nil, Invalid{}
	}
	// The first frame of a GIF may be smaller than the picture.
	if whole := image.Rect(0, 0, h.width, h.height); img.Bounds() != whole {
		canvas := image.NewRGBA(whole)
		draw.Draw(canvas, img.Bounds(), img, img.Bounds().Min, draw.Src)
		img = canvas
	}
	pic := &picture{img: img, visible: img.Bounds(), orientation: 1}
	for _, s := range p.Steps {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		switch s.Op {
		case OpOrient:
			pic.orientation = orientation
		case OpScale:
			err = pic.scale(ctx, s.Width, s.Height)
		case OpCover:
			err = pic.cover(ctx, s.Width, s.Height)
		case OpCrop:
			err = pic.crop(image.Rect(s.X, s.Y, end(s.X, s.Width), end(s.Y, s.Height)))
		}
		if err != nil {
			return nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	format := p.Format
	if format == "" && h.format == JPEG {
		format = JPEG
	}
	return encode(pic.render(), format, p.Quality)
}

// end returns start + length, or the largest int when that is larger.
func end(start, length int) int { return start + min(length, math.MaxInt-max(start, 0)) }

func encode(img image.Image, format Format, quality int) ([]byte, error) {
	var out bytes.Buffer
	if format != JPEG {
		err := png.Encode(&out, img)
		return out.Bytes(), err
	}
	const longestSide = 1<<16 - 1 // of a JPEG
	b := img.Bounds()
	if b.Dx() > longestSide || b.Dy() > longestSide {
		return nil, Invalid{}
	}
	if o, ok := img.(interface{ Opaque() bool }); !ok || !o.Opaque() {
		flat := image.NewRGBA(b)
		draw.Draw(flat, b, image.NewUniform(color.White), image.Point{}, draw.Src)
		draw.Draw(flat, b, img, b.Min, draw.Over)
		img = flat
	}
	err := jpeg.Encode(&out, img, &jpeg.Options{Quality: quality})
	return out.Bytes(), err
}

// picture is an image between two steps. Cutting and turning only change its fields:
// render does the work, once and, after a resize, on fewer pixels.
type picture struct {
	img         image.Image
	visible     image.Rectangle // the part of img to show
	orientation int             // how to turn it, as in EXIF
}

// turned says what an EXIF orientation does to the stored picture: mirror its columns,
// mirror its rows, then swap columns and rows.
func turned(orientation int) (mirrorX, mirrorY, swap bool) {
	switch orientation {
	case 2:
		return true, false, false
	case 3:
		return true, true, false
	case 4:
		return false, true, false
	case 5:
		return false, false, true
	case 6:
		return false, true, true
	case 7:
		return true, true, true
	case 8:
		return true, false, true
	}
	return false, false, false
}

// size returns the width and the height as shown.
func (p *picture) size() (w, h int) {
	if _, _, swap := turned(p.orientation); swap {
		return p.visible.Dy(), p.visible.Dx()
	}
	return p.visible.Dx(), p.visible.Dy()
}

// mulDiv returns a * b / c, rounded, and at least 1.
func mulDiv(a, b, c int) int {
	return max(1, int((int64(a)*int64(b)+int64(c)/2)/int64(c)))
}

func (p *picture) scale(ctx context.Context, maxW, maxH int) error {
	w, h := p.size()
	maxW, maxH = min(maxW, w), min(maxH, h)
	return p.resize(ctx, min(maxW, mulDiv(w, maxH, h)), min(maxH, mulDiv(h, maxW, w)))
}

func (p *picture) cover(ctx context.Context, w, h int) error {
	fullW, fullH := p.size()
	cutW, cutH := min(fullW, mulDiv(fullH, w, h)), min(fullH, mulDiv(fullW, h, w))
	corner := image.Pt((fullW-cutW)/2, (fullH-cutH)/2)
	if err := p.crop(image.Rectangle{Min: corner, Max: corner.Add(image.Pt(cutW, cutH))}); err != nil {
		return err
	}
	return p.resize(ctx, w, h)
}

// crop keeps the part r of the picture as shown.
func (p *picture) crop(r image.Rectangle) error {
	w, h := p.size()
	r = r.Intersect(image.Rect(0, 0, w, h))
	if r.Empty() {
		return Invalid{}
	}
	mirrorX, mirrorY, swap := turned(p.orientation)
	if swap {
		r = image.Rect(r.Min.Y, r.Min.X, r.Max.Y, r.Max.X)
	}
	if mirrorX {
		r.Min.X, r.Max.X = p.visible.Dx()-r.Max.X, p.visible.Dx()-r.Min.X
	}
	if mirrorY {
		r.Min.Y, r.Max.Y = p.visible.Dy()-r.Max.Y, p.visible.Dy()-r.Min.Y
	}
	p.visible = r.Add(p.visible.Min)
	return nil
}

// resize makes the picture w x h as shown.
func (p *picture) resize(ctx context.Context, w, h int) error {
	if _, _, swap := turned(p.orientation); swap {
		w, h = h, w
	}
	if p.visible.Dx() == w && p.visible.Dy() == h {
		return nil
	}
	// CatmullRom needs memory for the width of the result times the height of the
	// source, and for each row and column of the source, which a file of 1 x
	// 50,000,000 pixels turns into gigabytes. Halving first, where ApproxBiLinear is
	// the average of the pixels it joins, bounds that and is three times faster.
	for p.visible.Dx() >= 4*w || p.visible.Dy() >= 4*h {
		halfW, halfH := p.visible.Dx(), p.visible.Dy()
		if halfW >= 4*w {
			halfW /= 2
		}
		if halfH >= 4*h {
			halfH /= 2
		}
		p.draw(draw.ApproxBiLinear, halfW, halfH)
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	p.draw(draw.CatmullRom, w, h)
	return nil
}

func (p *picture) draw(s draw.Scaler, w, h int) {
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	s.Scale(dst, dst.Bounds(), p.img, p.visible, draw.Src, nil)
	p.img, p.visible = dst, dst.Bounds()
}

// render returns the picture as shown.
func (p *picture) render() image.Image {
	if p.orientation == 1 && p.visible == p.img.Bounds() {
		return p.img
	}
	w, h := p.size()
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	mirrorX, mirrorY, swap := turned(p.orientation)
	row := image.NewRGBA(image.Rect(0, 0, p.visible.Dx(), 1))
	for y := range p.visible.Dy() {
		draw.Draw(row, row.Rect, p.img, p.visible.Min.Add(image.Pt(0, y)), draw.Src)
		for x := range p.visible.Dx() {
			dx, dy := x, y
			if mirrorX {
				dx = p.visible.Dx() - 1 - x
			}
			if mirrorY {
				dy = p.visible.Dy() - 1 - y
			}
			if swap {
				dx, dy = dy, dx
			}
			copy(dst.Pix[dst.PixOffset(dx, dy):][:4], row.Pix[4*x:])
		}
	}
	return dst
}
