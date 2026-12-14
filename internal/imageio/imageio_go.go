//go:build !darwin

// Package imageio decodes the pictures Go's image packages can't, such as
// HEIC covers: with ImageIO on macOS and iOS, and elsewhere in Go, so that
// a Windows or a Linux needs no codec of its own for them.
package imageio

import (
	"bytes"
	"errors"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"

	_ "github.com/gen2brain/h265/heic"
	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp"
)

// maxPixels is the largest picture Decode takes: covers are far smaller,
// and a header that claims more would have it allocate what it says.
const maxPixels = 64 << 20

// Decode decodes a HEIC, JPEG, PNG, WebP or GIF picture into sRGB pixels,
// scaled down to at most maxWidth pixels wide when maxWidth > 0.
func Decode(data []byte, maxWidth int) (*image.RGBA, error) {
	if len(data) == 0 {
		return nil, errors.New("imageio: no data")
	}
	if cfg, _, err := image.DecodeConfig(bytes.NewReader(data)); err != nil {
		return nil, err
	} else if cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > maxPixels/cfg.Height {
		return nil, errors.New("imageio: bad picture size")
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return nil, errors.New("imageio: empty image")
	}
	if maxWidth <= 0 || w <= maxWidth {
		out := image.NewRGBA(image.Rect(0, 0, w, h))
		draw.Draw(out, out.Bounds(), img, b.Min, draw.Src)
		return out, nil
	}
	h = max(1, h*maxWidth/w)
	out := image.NewRGBA(image.Rect(0, 0, maxWidth, h))
	draw.CatmullRom.Scale(out, out.Bounds(), img, b, draw.Src, nil)
	return out, nil
}
