package imageio

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"os"
	"testing"

	"github.com/gen2brain/h265/heic"
)

// A picture comes out scaled to the width asked for, its colors in the
// right channels, whether it is a PNG or the HEIC the CDN serves.
func TestDecodeScales(t *testing.T) {
	src := image.NewRGBA(image.Rect(0, 0, 800, 200))
	for y := 0; y < 200; y++ {
		for x := 0; x < 800; x++ {
			c := color.RGBA{230, 20, 20, 255} // red on the left
			if x >= 400 {
				c = color.RGBA{20, 20, 230, 255} // blue on the right
			}
			src.SetRGBA(x, y, c)
		}
	}
	for name, encode := range map[string]func(*bytes.Buffer) error{
		"png":  func(b *bytes.Buffer) error { return png.Encode(b, src) },
		"heic": func(b *bytes.Buffer) error { return heic.Encode(b, src, heic.EncodeOptions{Quality: 90}) },
	} {
		t.Run(name, func(t *testing.T) {
			var buf bytes.Buffer
			if err := encode(&buf); err != nil {
				t.Fatal(err)
			}
			img, err := Decode(buf.Bytes(), 400)
			if err != nil {
				t.Fatal(err)
			}
			if b := img.Bounds(); b.Dx() != 400 || b.Dy() != 100 {
				t.Fatalf("size %v", b)
			}
			if c := img.RGBAAt(50, 50); c.R < 180 || c.B > 80 || c.A != 255 {
				t.Fatalf("left is %v, not red", c)
			}
			if c := img.RGBAAt(350, 50); c.B < 180 || c.R > 80 || c.A != 255 {
				t.Fatalf("right is %v, not blue", c)
			}
		})
	}
}

// What is no picture is an error, not a panic.
func TestDecodeGarbage(t *testing.T) {
	for _, data := range [][]byte{nil, []byte("not a picture"), []byte("\x00\x00\x00\x18ftypheic\x00\x00\x00\x00")} {
		if img, err := Decode(data, 400); err == nil {
			t.Errorf("Decode(%q) = %v, no error", data, img.Bounds())
		}
	}
}

// TestSample decodes the HEIC file IMAGEIO_SAMPLE names.
func TestSample(t *testing.T) {
	path := os.Getenv("IMAGEIO_SAMPLE")
	if path == "" {
		t.Skip("IMAGEIO_SAMPLE is not set")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	img, err := Decode(data, 200)
	if err != nil {
		t.Fatal(err)
	}
	if out := os.Getenv("IMAGEIO_OUT"); out != "" {
		f, err := os.Create(out)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if err := png.Encode(f, img); err != nil {
			t.Fatal(err)
		}
	}
	b := img.Bounds()
	if b.Dx() != 200 || b.Dy() < 100 {
		t.Fatalf("size %v", b)
	}
	// A cover is not one flat color.
	first := img.RGBAAt(0, 0)
	same := true
	for y := 0; y < b.Dy() && same; y += 7 {
		for x := 0; x < b.Dx(); x += 7 {
			if img.RGBAAt(x, y) != first {
				same = false
				break
			}
		}
	}
	if same {
		t.Fatal("decoded a flat picture")
	}
}
