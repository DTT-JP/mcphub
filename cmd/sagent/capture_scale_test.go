package main

import (
	"image"
	"testing"
)

func TestDownscaleNRGBA(t *testing.T) {
	src := image.NewNRGBA(image.Rect(0, 0, 8, 4))
	for i := 0; i < len(src.Pix); i += 4 {
		src.Pix[i], src.Pix[i+1], src.Pix[i+2], src.Pix[i+3] = 10, 20, 30, 255
	}
	dst := downscaleNRGBA(src, 4)
	if dst.Rect.Dx() != 4 || dst.Rect.Dy() != 2 {
		t.Fatalf("size = %dx%d, want 4x2", dst.Rect.Dx(), dst.Rect.Dy())
	}
	if dst.Pix[0] != 10 || dst.Pix[1] != 20 || dst.Pix[2] != 30 || dst.Pix[3] != 255 {
		t.Fatalf("pixel = %v", dst.Pix[:4])
	}
	// 幅が maxWidth 以下ならそのまま返す (拡大しない)
	if same := downscaleNRGBA(src, 16); same != src {
		t.Fatal("must not upscale")
	}
	if same := downscaleNRGBA(src, 0); same != src {
		t.Fatal("maxWidth=0 must be a no-op")
	}
}
