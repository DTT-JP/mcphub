//go:build windows

package main

import (
	"bytes"
	_ "embed"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/png"
	"sync"
	"unsafe"
)

// deploy/windows/icons/ で生成した .ico をそのまま埋め込む (動的にトレイアイコンを切り替えるため)。
//
//go:embed icons/sagent-online.ico
var icoOnline []byte

//go:embed icons/sagent-paused.ico
var icoPaused []byte

//go:embed icons/sagent-offline.ico
var icoOffline []byte

var (
	hiconCacheMu sync.Mutex
	hiconCache   = map[string]uintptr{}
)

func iconDataFor(state string) []byte {
	switch state {
	case statusKeyPaused:
		return icoPaused
	case statusKeyOffline:
		return icoOffline
	default:
		return icoOnline
	}
}

func toNRGBA(img image.Image) *image.NRGBA {
	if n, ok := img.(*image.NRGBA); ok {
		return n
	}
	b := img.Bounds()
	out := image.NewNRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	for y := 0; y < b.Dy(); y++ {
		for x := 0; x < b.Dx(); x++ {
			r16, g16, b16, a16 := img.At(b.Min.X+x, b.Min.Y+y).RGBA()
			if a16 > 0 && a16 < 0xffff {
				r16 = r16 * 0xffff / a16
				g16 = g16 * 0xffff / a16
				b16 = b16 * 0xffff / a16
			}
			i := out.PixOffset(x, y)
			out.Pix[i], out.Pix[i+1], out.Pix[i+2], out.Pix[i+3] = uint8(r16>>8), uint8(g16>>8), uint8(b16>>8), uint8(a16>>8)
		}
	}
	return out
}

// decodeICO は .ico データから大きさが want に一番近い 1 枚を NRGBA で取り出す。
// 256px は PNG 圧縮、それ以下は 32bit BMP (DIB) で入っている。
func decodeICO(data []byte, want int) (*image.NRGBA, error) {
	if len(data) < 6 {
		return nil, errors.New("ico too short")
	}
	count := int(binary.LittleEndian.Uint16(data[4:6]))
	if count <= 0 || len(data) < 6+16*count {
		return nil, errors.New("ico directory broken")
	}
	bestIdx, bestDiff := -1, 1<<30
	for i := 0; i < count; i++ {
		off := 6 + 16*i
		w, h := int(data[off]), int(data[off+1])
		if w == 0 {
			w = 256
		}
		if h == 0 {
			h = 256
		}
		if w != h {
			continue
		}
		d := w - want
		if d < 0 {
			d = -d
		}
		if d < bestDiff {
			bestDiff, bestIdx = d, i
		}
	}
	if bestIdx < 0 {
		return nil, errors.New("ico has no square image")
	}
	e := data[6+16*bestIdx : 6+16*bestIdx+16]
	size := int(binary.LittleEndian.Uint32(e[8:12]))
	offset := int(binary.LittleEndian.Uint32(e[12:16]))
	if size <= 0 || offset < 0 || offset+size > len(data) {
		return nil, errors.New("ico entry out of range")
	}
	blob := data[offset : offset+size]
	if bytes.HasPrefix(blob, []byte("\x89PNG\r\n\x1a\n")) {
		im, err := png.Decode(bytes.NewReader(blob))
		if err != nil {
			return nil, err
		}
		return toNRGBA(im), nil
	}
	// BMP: BITMAPINFOHEADER (40 バイト) + XOR (32bit BGRA, 下から上) + AND マスク
	if len(blob) < 40 {
		return nil, errors.New("ico bitmap too short")
	}
	w := int(int32(binary.LittleEndian.Uint32(blob[4:8])))
	h2 := int(int32(binary.LittleEndian.Uint32(blob[8:12])))
	bpp := int(binary.LittleEndian.Uint16(blob[14:16]))
	if w <= 0 || h2 <= 0 || bpp != 32 {
		return nil, errors.New("ico bitmap format unsupported")
	}
	h := h2 / 2
	pix := blob[40:]
	if len(pix) < w*h*4 {
		return nil, errors.New("ico bitmap pixels short")
	}
	out := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		src := pix[(h-1-y)*w*4 : (h-y)*w*4]
		dst := out.Pix[y*out.Stride : y*out.Stride+w*4]
		for x := 0; x < w; x++ {
			b, g, r, a := src[x*4], src[x*4+1], src[x*4+2], src[x*4+3]
			dst[x*4], dst[x*4+1], dst[x*4+2], dst[x*4+3] = r, g, b, a
		}
	}
	return out, nil
}

// hiconFromNRGBA は RGBA の画像から 32bit の HICON を作る (CreateIconIndirect)。
func hiconFromNRGBA(img *image.NRGBA) uintptr {
	w, h := img.Bounds().Dx(), img.Bounds().Dy()
	if w <= 0 || h <= 0 {
		return 0
	}
	bmi := makeTopDownBMI(w, h)
	hdc, _, _ := pGetDC.Call(0)
	if hdc == 0 {
		return 0
	}
	defer pReleaseDC.Call(0, hdc)
	var bits uintptr
	hbmColor, _, _ := pCreateDIBSection.Call(hdc, uintptr(unsafe.Pointer(&bmi[0])), 0, /*DIB_RGB_COLORS*/
		uintptr(unsafe.Pointer(&bits)), 0, 0)
	if hbmColor == 0 || bits == 0 {
		return 0
	}
	dst := unsafeSlice[byte](bits, w*h*4)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			i := img.PixOffset(x, y)
			r, g, b, a := img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3]
			o := (y*w + x) * 4
			dst[o], dst[o+1], dst[o+2], dst[o+3] = b, g, r, a
		}
	}
	// 32bit アイコンはアルファチャンネルで合成されるので、マスクは全 0 (不透明扱い)
	maskRowBytes := ((w + 15) / 16) * 2
	maskBits := make([]byte, maskRowBytes*h)
	hbmMask, _, _ := pCreateBitmap.Call(uintptr(w), uintptr(h), 1, 1, uintptr(unsafe.Pointer(&maskBits[0])))
	if hbmMask == 0 {
		pDeleteObject.Call(hbmColor)
		return 0
	}
	type iconInfo struct {
		fIcon    int32
		xHotspot uint32
		yHotspot uint32
		hbmMask  uintptr
		hbmColor uintptr
	}
	ii := iconInfo{fIcon: 1, hbmMask: hbmMask, hbmColor: hbmColor}
	hicon, _, _ := pCreateIconIndirect.Call(uintptr(unsafe.Pointer(&ii)))
	pDeleteObject.Call(hbmMask)
	pDeleteObject.Call(hbmColor)
	return hicon
}

// stateHICON は状態 (online/paused/offline) と大きさの HICON を返す (キャッシュ)。
func stateHICON(state string, size int) uintptr {
	hiconCacheMu.Lock()
	defer hiconCacheMu.Unlock()
	key := fmt.Sprintf("%s@%d", state, size)
	if h, ok := hiconCache[key]; ok {
		return h
	}
	img, err := decodeICO(iconDataFor(state), size)
	if err != nil {
		return 0
	}
	h := hiconFromNRGBA(img)
	if h != 0 {
		hiconCache[key] = h
	}
	return h
}
