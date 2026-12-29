// WGC (Windows Graphics Capture) と WinRT / D3D11 の interop で使う GUID (COM IID)。
// Windows 実装 (wgc_windows.go) から使うが、値の書き間違いを Linux のテストで
// 見つけられるよう、この非 Windows ファイルに置いている。
package main

import (
	"fmt"
	"strconv"
	"strings"
)

// wgcGuid は Windows の GUID と同じ 16 バイトのメモリ配置。
// (golang.org/x/sys/windows.GUID と同じ形だが、non-Windows でもビルドできるよう独自に持つ)
type wgcGuid struct {
	Data1 uint32
	Data2 uint16
	Data3 uint16
	Data4 [8]byte
}

// String は "xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx" 形式 (小文字) で返す。
func (g wgcGuid) String() string {
	return fmt.Sprintf("%08x-%04x-%04x-%02x%02x-%02x%02x%02x%02x%02x%02x",
		g.Data1, g.Data2, g.Data3,
		g.Data4[0], g.Data4[1], g.Data4[2], g.Data4[3], g.Data4[4], g.Data4[5], g.Data4[6], g.Data4[7])
}

// parseWGCGuid は "xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx" (波括弧なし) を解析する。
func parseWGCGuid(s string) (wgcGuid, error) {
	var g wgcGuid
	parts := strings.Split(strings.TrimSpace(strings.Trim(strings.TrimSpace(s), "{}")), "-")
	if len(parts) != 5 || len(parts[0]) != 8 || len(parts[1]) != 4 || len(parts[2]) != 4 || len(parts[3]) != 4 || len(parts[4]) != 12 {
		return g, fmt.Errorf("GUID の形が不正です: %q", s)
	}
	d1, err := strconv.ParseUint(parts[0], 16, 32)
	if err != nil {
		return g, err
	}
	d2, err := strconv.ParseUint(parts[1], 16, 16)
	if err != nil {
		return g, err
	}
	d3, err := strconv.ParseUint(parts[2], 16, 16)
	if err != nil {
		return g, err
	}
	rest := parts[3] + parts[4]
	var d4 [8]byte
	for i := 0; i < 8; i++ {
		v, err := strconv.ParseUint(rest[i*2:i*2+2], 16, 8)
		if err != nil {
			return g, err
		}
		d4[i] = byte(v)
	}
	g.Data1 = uint32(d1)
	g.Data2 = uint16(d2)
	g.Data3 = uint16(d3)
	g.Data4 = d4
	return g, nil
}

func mustWGCGuid(s string) wgcGuid {
	g, err := parseWGCGuid(s)
	if err != nil {
		panic(err)
	}
	return g
}

// IID は Windows SDK (windows.graphics.capture.h / windows.graphics.directx.direct3d11.interop.h /
// d3d11.h / dxgi.h / inspectable.h) の定義と一致させている。
var (
	// デスクトップ interop: GraphicsCaptureItem のアクティベーションファクトリを
	// CreateForWindow / CreateForMonitor 用に QI するインターフェース。
	iidGraphicsCaptureItemInterop = mustWGCGuid("3628e81b-3cac-4c60-b7f4-23ce0e0c3356")
	// IGraphicsCaptureItem: Size 等。
	iidGraphicsCaptureItem = mustWGCGuid("79c3f95b-31f7-4ec2-a464-632ef5d30760")
	// IGraphicsCaptureSession2: IsCursorCaptureEnabled (Windows 10 2004+)。
	iidGraphicsCaptureSession2 = mustWGCGuid("2c39ae40-7d2e-5044-804e-8b6799d4cf9e")
	// IGraphicsCaptureSession3: IsBorderRequired (Windows 11 22H2+)。
	iidGraphicsCaptureSession3 = mustWGCGuid("f2cdd966-22ae-5ea1-9596-3a289344c3be")
	// IGraphicsCaptureSessionStatics: IsSupported (対応 OS 判定)。
	iidGraphicsCaptureSessionStatics = mustWGCGuid("2224a540-5974-49aa-b232-0882536f4cb5")
	// IDirect3D11CaptureFramePoolStatics: Create。
	iidDirect3D11CaptureFramePoolStatics = mustWGCGuid("7784056a-67aa-4d53-ae54-1088d5a8ca21")
	// IDirect3DDevice: WinRT の Direct3D11 デバイス (フレームプールの Create に渡す)。
	iidDirect3DDevice = mustWGCGuid("a37624ab-8d5f-4650-9d3e-9eae3d9bc670")
	// IDirect3DDxgiInterfaceAccess: WinRT の IDirect3DSurface から ID3D11Texture2D を取り出す。
	iidDirect3DDxgiInterfaceAccess = mustWGCGuid("a9b3d012-3df2-4ee3-b8d1-8695f457d3c1")
	// Windows.Foundation.IClosable: Close (セッション・フレームプールの明示的な解放)。
	iidIClosable = mustWGCGuid("30d5a829-7fa4-4026-83bb-d75bae4ea99e")
	// ID3D11Texture2D: フレームのテクスチャ。
	iidID3D11Texture2D = mustWGCGuid("6f15aaf2-d208-4e89-9ab4-489535d34f9c")
	// IDXGIDevice: ID3D11Device から WinRT の IDirect3DDevice を作るのに使う。
	iidIDXGIDevice = mustWGCGuid("54ec77fa-1377-44e6-8c32-88fd5f44c84c")
)
