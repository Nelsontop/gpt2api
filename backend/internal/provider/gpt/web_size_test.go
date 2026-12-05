package gpt

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"testing"
)

func TestWebSizeLabel(t *testing.T) {
	cases := []struct {
		name         string
		tier         string
		requested    string
		providerSize string
		want         string
	}{
		{name: "tier wins", tier: "2K", requested: "1248x1248", providerSize: "1054x1492", want: "2K"},
		{name: "tier lowercase normalized", tier: " 4k ", requested: "2480x2480", providerSize: "2048x2048", want: "4K"},
		{name: "no tier falls back to measured size", tier: "", requested: "1248x1248", providerSize: "1054x1492", want: "1054x1492"},
		{name: "no tier no measurement falls back to requested", tier: "   ", requested: "1248x1248", providerSize: "", want: "1248x1248"},
		{name: "all empty", tier: "", requested: "  ", providerSize: "", want: ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := webSizeLabel(c.tier, c.requested, c.providerSize); got != c.want {
				t.Fatalf("webSizeLabel(%q,%q,%q) = %q, want %q", c.tier, c.requested, c.providerSize, got, c.want)
			}
		})
	}
}

func TestDecodeImageSize(t *testing.T) {
	var buf bytes.Buffer
	img := image.NewRGBA(image.Rect(0, 0, 7, 11))
	img.Set(0, 0, color.RGBA{R: 255, A: 255})
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	pngBytes := buf.Bytes()

	cases := []struct {
		name  string
		data  []byte
		wantW int
		wantH int
	}{
		{name: "valid png", data: pngBytes, wantW: 7, wantH: 11},
		{name: "nil data", data: nil, wantW: 0, wantH: 0},
		{name: "empty data", data: []byte{}, wantW: 0, wantH: 0},
		{name: "not an image", data: []byte("definitely not an image"), wantW: 0, wantH: 0},
		{name: "truncated png header", data: pngBytes[:8], wantW: 0, wantH: 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w, h := decodeImageSize(c.data)
			if w != c.wantW || h != c.wantH {
				t.Fatalf("decodeImageSize len=%d = (%d,%d), want (%d,%d)", len(c.data), w, h, c.wantW, c.wantH)
			}
		})
	}
}
