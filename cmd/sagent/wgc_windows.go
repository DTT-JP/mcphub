//go:build windows

// Windows Graphics Capture (WGC) によるウィンドウ / モニタ撮影の本実装。
//
// CGO を使わず、combase.dll (WinRT) と d3d11.dll (Direct3D 11) を syscall で直接呼ぶ。
//
// v0.3.0-Suzume.6: 1 フレームごとに作り直していた WGC の
// デバイス・フレームプール・キャプチャセッションを、ターゲット (HWND / HMONITOR)
// 単位で保持して使い回す。1 セッションにつき runtime.LockOSThread した 1 本の OS スレッド
// (ワーカー goroutine) が付き、そのスレッド上で
//
//	GraphicsCaptureItem (CreateForWindow / CreateForMonitor)
//	  → D3D11 デバイス (BGRA 対応) → WinRT IDirect3DDevice
//	  → Direct3D11CaptureFramePool (Create: 同じスレッドで TryGetNextFrame できる)
//	  → GraphicsCaptureSession.StartCapture
//	  → Direct3D11CaptureFramePool.TryGetNextFrame で次のフレームを待つ
//	  → フレームの IDirect3D11CaptureFrame → IDirect3DSurface → ID3D11Texture2D
//	  → ステージングテクスチャに CopyResource → Map で BGRA 画素を読む
//
// を作っておき、フレーム要求のたびに TryGetNextFrame で最新フレームだけを読む。
// ウィンドウ閉鎖・リサイズ・ターゲット切替・エラーでは取得の逆順 (session → pool →
// device → item) に IClosable::Close → Release で閉じてから作り直すか、
// 理由付き wgcAttemptError を返して runCapture (capture_mode.go) 側で
// 従来の PrintWindow / BitBlt (GDI) にフォールバックさせる。使われないセッションは
// wgcSessionIdleTimeout (10 秒) で自動的に閉じる (黄色いキャプチャ枠を残さない)。
// 状態遷移 (再利用・ターゲット切替・アイドル解放・クローズ順) はプラットフォーム非依存の
// wgc_session.go にあり、Linux のテストでも検証される。
package main

import (
	"errors"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

// ---- DLL と関数ポインタ ----

var (
	wgcModCombase = syscall.NewLazyDLL("combase.dll")
	wgcModD3D11   = syscall.NewLazyDLL("d3d11.dll")

	pWgcRoInitialize           = wgcModCombase.NewProc("RoInitialize")
	pWgcRoUninitialize         = wgcModCombase.NewProc("RoUninitialize")
	pWgcWindowsCreateString    = wgcModCombase.NewProc("WindowsCreateString")
	pWgcWindowsDeleteString    = wgcModCombase.NewProc("WindowsDeleteString")
	pWgcRoGetActivationFactory = wgcModCombase.NewProc("RoGetActivationFactory")

	pWgcD3D11CreateDevice                    = wgcModD3D11.NewProc("D3D11CreateDevice")
	pWgcCreateDirect3D11DeviceFromDXGIDevice = wgcModD3D11.NewProc("CreateDirect3D11DeviceFromDXGIDevice")

	// MonitorFromPoint は主モニタ (screen) の HMONITOR を取るのに使う。
	pWgcMonitorFromPoint = modUser32.NewProc("MonitorFromPoint")
)

type wgcProcs struct {
	roInitialize           uintptr
	roUninitialize         uintptr
	windowsCreateString    uintptr
	windowsDeleteString    uintptr
	roGetActivationFactory uintptr
	d3d11CreateDevice      uintptr
	createDeviceFromDxgi   uintptr
}

var (
	wgcProcsOnce   sync.Once
	wgcLoadedProcs wgcProcs
	wgcProcsErr    error
)

// loadWGCProcs は必要なエクスポートがこの OS に揃っているかを確かめる。
// 古い Windows では見つからず、wgc_unsupported として GDI にフォールバックする。
func loadWGCProcs() (*wgcProcs, error) {
	wgcProcsOnce.Do(func() {
		entries := []struct {
			name string
			proc *syscall.LazyProc
			dst  *uintptr
		}{
			{"combase.dll!RoInitialize", pWgcRoInitialize, &wgcLoadedProcs.roInitialize},
			{"combase.dll!RoUninitialize", pWgcRoUninitialize, &wgcLoadedProcs.roUninitialize},
			{"combase.dll!WindowsCreateString", pWgcWindowsCreateString, &wgcLoadedProcs.windowsCreateString},
			{"combase.dll!WindowsDeleteString", pWgcWindowsDeleteString, &wgcLoadedProcs.windowsDeleteString},
			{"combase.dll!RoGetActivationFactory", pWgcRoGetActivationFactory, &wgcLoadedProcs.roGetActivationFactory},
			{"d3d11.dll!D3D11CreateDevice", pWgcD3D11CreateDevice, &wgcLoadedProcs.d3d11CreateDevice},
			{"d3d11.dll!CreateDirect3D11DeviceFromDXGIDevice", pWgcCreateDirect3D11DeviceFromDXGIDevice, &wgcLoadedProcs.createDeviceFromDxgi},
		}
		for _, e := range entries {
			if err := e.proc.Find(); err != nil {
				wgcProcsErr = fmt.Errorf("%s が見つかりません: %w", e.name, err)
				return
			}
			*e.dst = e.proc.Addr()
		}
		if err := pWgcMonitorFromPoint.Find(); err != nil {
			wgcProcsErr = fmt.Errorf("user32.dll!MonitorFromPoint が見つかりません: %w", err)
		}
	})
	if wgcProcsErr != nil {
		return nil, wgcProcsErr
	}
	return &wgcLoadedProcs, nil
}

// ---- HRESULT / COM 呼び出しの小道具 ----

func hrFailed(hr uintptr) bool { return int32(uint32(hr)) < 0 }

func hrHex(hr uintptr) string { return fmt.Sprintf("0x%08X", uint32(hr)) }

const hresultAccessDenied = 0x80070005 // E_ACCESSDENIED

// wgcSyscall は関数ポインタを直接呼ぶ (syscall.SyscallN の薄いラッパ)。
func wgcSyscall(fn uintptr, args ...uintptr) uintptr {
	r, _, _ := syscall.SyscallN(fn, args...)
	return r
}

// wgcPtrAt は任意アドレスを unsafe.Pointer として扱うための変換。
// uintptr を直接 unsafe.Pointer にせず変数のアドレス経由にするのは go vet (unsafeptr) 対策。
func wgcPtrAt(p uintptr) unsafe.Pointer {
	if p == 0 {
		return nil
	}
	return *(*unsafe.Pointer)(unsafe.Pointer(&p))
}

// comCall は COM インターフェース p の vtable の slot 番目を呼ぶ (slot 0 = QueryInterface)。
func comCall(p uintptr, slot int, args ...uintptr) uintptr {
	if p == 0 {
		return 0x80004003 // E_POINTER
	}
	vtbl := *(*uintptr)(wgcPtrAt(p))
	fn := *(*uintptr)(wgcPtrAt(vtbl + uintptr(slot)*unsafe.Sizeof(uintptr(0))))
	return wgcSyscall(fn, append([]uintptr{p}, args...)...)
}

// comRelease は AddRef に対応する Release (slot 2)。
func comRelease(p uintptr) {
	if p != 0 {
		comCall(p, wgcSlotRelease)
	}
}

// comQI は QueryInterface して iid のインターフェースを取る。取得できたら true。
func comQI(p uintptr, iid *wgcGuid) (uintptr, bool) {
	if p == 0 {
		return 0, false
	}
	var out uintptr
	hr := comCall(p, wgcSlotQueryInterface, uintptr(unsafe.Pointer(iid)), uintptr(unsafe.Pointer(&out)))
	if hrFailed(hr) || out == 0 {
		return 0, false
	}
	return out, true
}

// ---- COM スロット番号 (windows.graphics.capture.h / d3d11.h の宣言順) ----
//
// IInspectable 継承の WinRT インターフェースは、IUnknown の 3 つ (QI/AddRef/Release) と
// IInspectable の 3 つ (GetIids/GetRuntimeClassName/GetTrustLevel) の後、slot 6 からメソッドが並ぶ。
const (
	wgcSlotQueryInterface = 0
	wgcSlotRelease        = 2

	wgcSlotIClosableClose = 6 // IClosable::Close

	// IGraphicsCaptureItemInterop (IUnknown 継承)
	wgcSlotCreateForWindow  = 3
	wgcSlotCreateForMonitor = 4

	// IGraphicsCaptureItem: DisplayName(6), Size(7), Closed(8,9)
	wgcSlotItemSize = 7

	// IDirect3D11CaptureFramePool: Recreate(6), TryGetNextFrame(7), FrameArrived(8,9),
	// CreateCaptureSession(10), DispatcherQueue(11)
	wgcSlotFramePoolTryGetNextFrame      = 7
	wgcSlotFramePoolCreateCaptureSession = 10
	// IDirect3D11CaptureFramePoolStatics / Statics2: Create / CreateFreeThreaded が slot 6
	wgcSlotFramePoolStaticsCreate = 6

	// IDirect3D11CaptureFrame: Surface(6), SystemRelativeTime(7), ContentSize(8)
	wgcSlotCaptureFrameSurface = 6

	// IGraphicsCaptureSession: StartCapture(6)
	wgcSlotSessionStart = 6
	// IGraphicsCaptureSession2: get_IsCursorCaptureEnabled(6), put_IsCursorCaptureEnabled(7)
	wgcSlotSession2SetCursor = 7
	// IGraphicsCaptureSession3: get_IsBorderRequired(6), put_IsBorderRequired(7)
	wgcSlotSession3SetBorder = 7
	// IGraphicsCaptureSessionStatics: IsSupported(6)
	wgcSlotSessionStaticsIsSupported = 6

	// IDirect3DDxgiInterfaceAccess (IUnknown 継承): GetInterface(3)
	wgcSlotDxgiInterfaceAccessGetInterface = 3

	// ID3D11Device: CreateTexture2D(5)
	wgcSlotDeviceCreateTexture2D = 5
	// ID3D11DeviceContext: Map(14), Unmap(15), CopyResource(47)
	wgcSlotContextMap          = 14
	wgcSlotContextUnmap        = 15
	wgcSlotContextCopyResource = 47
	// ID3D11Texture2D: GetDesc(10)
	wgcSlotTexture2DGetDesc = 10
)

// ---- WinRT の文字列 (HSTRING) とアクティベーションファクトリ ----

func wgcHString(api *wgcProcs, s string) (uintptr, error) {
	u16, err := syscall.UTF16FromString(s)
	if err != nil {
		return 0, err
	}
	var h uintptr
	hr := wgcSyscall(api.windowsCreateString, uintptr(unsafe.Pointer(&u16[0])), uintptr(len(u16)-1), uintptr(unsafe.Pointer(&h)))
	if hrFailed(hr) || h == 0 {
		return 0, fmt.Errorf("WindowsCreateString(%q): %s", s, hrHex(hr))
	}
	return h, nil
}

func wgcHStringFree(api *wgcProcs, h uintptr) {
	if h != 0 {
		wgcSyscall(api.windowsDeleteString, h)
	}
}

// wgcActivationFactory は WinRT クラス名から iid のアクティベーションファクトリを取る。
func wgcActivationFactory(api *wgcProcs, class string, iid wgcGuid) (uintptr, error) {
	h, err := wgcHString(api, class)
	if err != nil {
		return 0, err
	}
	defer wgcHStringFree(api, h)
	var factory uintptr
	hr := wgcSyscall(api.roGetActivationFactory, h, uintptr(unsafe.Pointer(&iid)), uintptr(unsafe.Pointer(&factory)))
	if hrFailed(hr) || factory == 0 {
		return 0, fmt.Errorf("RoGetActivationFactory(%s): %s", class, hrHex(hr))
	}
	return factory, nil
}

// wgcInitThread はこのスレッドで WinRT (MTA) を初期化する。
// 戻り値 true はこの呼び出しで初期化した (終了時に RoUninitialize を呼ぶ) ことを表す。
func wgcInitThread(api *wgcProcs) (bool, error) {
	hr := wgcSyscall(api.roInitialize, 1 /*RO_INIT_MULTITHREADED*/)
	switch hr {
	case 0: // S_OK
		return true, nil
	case 1: // S_FALSE: このスレッドは既に初期化済み
		return false, nil
	}
	return false, fmt.Errorf("RoInitialize: %s", hrHex(hr))
}

// ---- WinRT / Direct3D 11 の構造体 ----

type wgcSizeInt32 struct {
	Width  int32
	Height int32
}

type wgcSampleDesc struct {
	Count   uint32
	Quality uint32
}

// wgcTexture2DDesc は D3D11_TEXTURE2D_DESC (44 バイト) と同じ配置。
type wgcTexture2DDesc struct {
	Width          uint32
	Height         uint32
	MipLevels      uint32
	ArraySize      uint32
	Format         uint32
	SampleDesc     wgcSampleDesc
	Usage          uint32
	BindFlags      uint32
	CPUAccessFlags uint32
	MiscFlags      uint32
}

// wgcMappedSubresource は D3D11_MAPPED_SUBRESOURCE と同じ配置。
type wgcMappedSubresource struct {
	Data       uintptr
	RowPitch   uint32
	DepthPitch uint32
}

const (
	dxgiFormatB8G8R8A8UNorm     = 87 // DirectXPixelFormat.B8G8R8A8UIntNormalized と同じ値
	dxgiFormatB8G8R8A8UNormSrgb = 91
	dxgiFormatR8G8B8A8UNorm     = 28
	dxgiFormatR8G8B8A8UNormSrgb = 29

	d3d11UsageStaging  = 3
	d3d11CPUAccessRead = 0x20000
	d3d11MapRead       = 1
)

// ---- D3D11 デバイス ----

type wgcDevice struct {
	device   uintptr // ID3D11Device
	context  uintptr // ID3D11DeviceContext (immediate context)
	rtDevice uintptr // WinRT の IDirect3DDevice (IInspectable)
}

func (d *wgcDevice) release() {
	if d == nil {
		return
	}
	comRelease(d.rtDevice)
	comRelease(d.context)
	comRelease(d.device)
}

// wgcCreateDevice は WGC のフレーム受け取りに使う D3D11 デバイスを作る。
// ハードウェアが使えない環境 (リモート・VM など) では WARP も試す。
// WGC は BGRA 対応 (D3D11_CREATE_DEVICE_BGRA_SUPPORT) のデバイスを要求する。
func wgcCreateDevice(api *wgcProcs) (*wgcDevice, error) {
	const (
		d3dDriverTypeHardware = 1
		d3dDriverTypeWARP     = 5
		createDeviceBGRA      = 0x20 // D3D11_CREATE_DEVICE_BGRA_SUPPORT
		d3d11SDKVersion       = 7    // D3D11_SDK_VERSION
	)
	var lastErr error
	for _, driverType := range []uintptr{d3dDriverTypeHardware, d3dDriverTypeWARP} {
		var dev, ctx uintptr
		var featureLevel uint32
		hr := wgcSyscall(api.d3d11CreateDevice,
			0, driverType, 0, createDeviceBGRA,
			0, 0, d3d11SDKVersion,
			uintptr(unsafe.Pointer(&dev)), uintptr(unsafe.Pointer(&featureLevel)), uintptr(unsafe.Pointer(&ctx)))
		if hrFailed(hr) || dev == 0 || ctx == 0 {
			lastErr = fmt.Errorf("D3D11CreateDevice(driver=%d): %s", driverType, hrHex(hr))
			continue
		}
		dxgi, ok := comQI(dev, &iidIDXGIDevice)
		if !ok {
			comRelease(ctx)
			comRelease(dev)
			lastErr = errors.New("ID3D11Device から IDXGIDevice を取得できません")
			continue
		}
		var rtInspectable uintptr
		hr = wgcSyscall(api.createDeviceFromDxgi, dxgi, uintptr(unsafe.Pointer(&rtInspectable)))
		comRelease(dxgi)
		if hrFailed(hr) || rtInspectable == 0 {
			comRelease(ctx)
			comRelease(dev)
			lastErr = fmt.Errorf("CreateDirect3D11DeviceFromDXGIDevice: %s", hrHex(hr))
			continue
		}
		// CreateDirect3D11DeviceFromDXGIDevice は IInspectable* を返すので、
		// フレームプールに渡す前に IDirect3DDevice へ QI する。
		rtDev, ok := comQI(rtInspectable, &iidDirect3DDevice)
		comRelease(rtInspectable)
		if !ok {
			comRelease(ctx)
			comRelease(dev)
			lastErr = errors.New("IDirect3DDevice へ QI できません")
			continue
		}
		return &wgcDevice{device: dev, context: ctx, rtDevice: rtDev}, nil
	}
	if lastErr == nil {
		lastErr = errors.New("D3D11 デバイスを作成できません")
	}
	return nil, lastErr
}

// wgcCreateFramePool は Direct3D11CaptureFramePool を作る。
// ここでは CreateFreeThreaded は使わない: FreeThreaded のプールは同一スレッドからの
// TryGetNextFrame が常に null を返す (FrameArrived イベント必須) ため、
// 同じスレッドで TryGetNextFrame を回すこの実装とは組み合わせられない。
// 通常の Create なら、作成したスレッド自身から TryGetNextFrame でフレームを取り出せる。
func wgcCreateFramePool(api *wgcProcs, rtDevice uintptr, width, height int32) (uintptr, error) {
	const (
		pixelFormatBGRA    = dxgiFormatB8G8R8A8UNorm // DirectXPixelFormat.B8G8R8A8UIntNormalized
		bufferCount        = 2
		framePoolClassName = "Windows.Graphics.Capture.Direct3D11CaptureFramePool"
	)
	// SizeInt32{Width, Height} は 8 バイトの構造体で、x64 では 1 レジスタに詰めて値渡しする。
	size := uintptr(uint64(uint32(width)) | uint64(uint32(height))<<32)
	statics, err := wgcActivationFactory(api, framePoolClassName, iidDirect3D11CaptureFramePoolStatics)
	if err != nil {
		return 0, err
	}
	defer comRelease(statics)
	var pool uintptr
	hr := comCall(statics, wgcSlotFramePoolStaticsCreate, rtDevice, pixelFormatBGRA, bufferCount, size, uintptr(unsafe.Pointer(&pool)))
	if hrFailed(hr) || pool == 0 {
		return 0, fmt.Errorf("Direct3D11CaptureFramePool.Create: %s", hrHex(hr))
	}
	return pool, nil
}

// ---- フレームの画素を読む ----

// wgcReadTexture は ID3D11Texture2D の内容をステージングテクスチャへ複写し、
// トップダウンの RGBA (幅×高さ×4 バイト) で返す。
func wgcReadTexture(dev *wgcDevice, tex uintptr, desc wgcTexture2DDesc, w, h int) ([]byte, error) {
	var bgra bool
	switch desc.Format {
	case dxgiFormatB8G8R8A8UNorm, dxgiFormatB8G8R8A8UNormSrgb:
		bgra = true
	case dxgiFormatR8G8B8A8UNorm, dxgiFormatR8G8B8A8UNormSrgb:
		bgra = false
	default:
		return nil, wgcFail(wgcReasonFrameInvalid, fmt.Errorf("未対応の画素形式です: %d", desc.Format))
	}
	if desc.SampleDesc.Count != 1 {
		return nil, wgcFail(wgcReasonFrameInvalid, fmt.Errorf("マルチサンプルのフレームには対応していません (count=%d)", desc.SampleDesc.Count))
	}

	// ステージングテクスチャ (CPU から読める D3D11_USAGE_STAGING)。
	stagingDesc := wgcTexture2DDesc{
		Width:          uint32(w),
		Height:         uint32(h),
		MipLevels:      1,
		ArraySize:      1,
		Format:         desc.Format,
		SampleDesc:     wgcSampleDesc{Count: 1},
		Usage:          d3d11UsageStaging,
		CPUAccessFlags: d3d11CPUAccessRead,
	}
	var staging uintptr
	hr := comCall(dev.device, wgcSlotDeviceCreateTexture2D, uintptr(unsafe.Pointer(&stagingDesc)), 0, uintptr(unsafe.Pointer(&staging)))
	if hrFailed(hr) || staging == 0 {
		return nil, wgcFail(wgcReasonFrameInvalid, fmt.Errorf("ステージングテクスチャを作れません: %s", hrHex(hr)))
	}
	defer comRelease(staging)

	// CopyResource(dst=staging, src=フレームのテクスチャ)
	comCall(dev.context, wgcSlotContextCopyResource, staging, tex)

	var mapped wgcMappedSubresource
	hr = comCall(dev.context, wgcSlotContextMap, staging, 0, d3d11MapRead, 0, uintptr(unsafe.Pointer(&mapped)))
	if hrFailed(hr) || mapped.Data == 0 {
		return nil, wgcFail(wgcReasonFrameInvalid, fmt.Errorf("画素を読み出せません (Map): %s", hrHex(hr)))
	}
	// Unmap は staging の Release より先 (defer は LIFO) に必ず走る。
	defer comCall(dev.context, wgcSlotContextUnmap, staging, 0)

	rowPitch := int(mapped.RowPitch)
	rowBytes := w * 4
	if rowPitch < rowBytes {
		return nil, wgcFail(wgcReasonFrameInvalid, fmt.Errorf("RowPitch が不足しています: %d < %d", rowPitch, rowBytes))
	}
	src := unsafeSlice[byte](mapped.Data, rowPitch*h)
	out := make([]byte, rowBytes*h)
	for y := 0; y < h; y++ {
		s := src[y*rowPitch : y*rowPitch+rowBytes]
		d := out[y*rowBytes : (y+1)*rowBytes]
		if bgra {
			for x := 0; x < rowBytes; x += 4 {
				d[x], d[x+1], d[x+2], d[x+3] = s[x+2], s[x+1], s[x], 0xff
			}
		} else {
			copy(d, s)
			for x := 3; x < rowBytes; x += 4 {
				d[x] = 0xff
			}
		}
	}
	return out, nil
}

// ---- 撮影本体 (セッションを使い回す WGC ワーカー) ----

// wgcFirstFrameTimeout は (再) 開したセッションで最初のフレームを待つ上限。
// 超えたら wgc_timeout として GDI 経路へフォールバックする。
var wgcFirstFrameTimeout = 1500 * time.Millisecond

// wgcNextFrameGrace は 2 枚目以降のフレームを待つ猶予。WGC は通常連続で
// フレームを出すが、静止した画面では次のフレームが来ないことがある。この
// 間に新しいフレームが無ければ最後に読めた画素をそのまま返す (静止画面で
// タイムアウト → GDI フォールバックを繰り返さない)。
var wgcNextFrameGrace = 150 * time.Millisecond

// wgcSessionReplyTimeout はワーカーが 1 枚返すのを待つ上限。COM 呼び出しが
// 固まった場合でも呼び出し元 (撮影ジョブ) を永遠に待たせない。
var wgcSessionReplyTimeout = 5 * time.Second

// wgcCaptureFailed は HRESULT からフォールバック理由を分類する。
func wgcCaptureFailed(hr uintptr, what string) error {
	if uint32(hr) == hresultAccessDenied {
		return wgcFail(wgcReasonDenied, fmt.Errorf("%s: %s", what, hrHex(hr)))
	}
	return wgcFail(wgcReasonCaptureFailed, fmt.Errorf("%s: %s", what, hrHex(hr)))
}

// wgcCloseClosable closes one WinRT object: IClosable::Close (when supported)
// followed by Release.
func wgcCloseClosable(p uintptr) {
	if p == 0 {
		return
	}
	if closer, ok := comQI(p, &iidIClosable); ok {
		comCall(closer, wgcSlotIClosableClose)
		comRelease(closer)
	}
	comRelease(p)
}

// wgcWinState owns the WinRT/D3D11 objects of one cached WGC session
// (item → device → pool → session, closed in the reverse order). All methods
// run on the session's worker thread (one locked OS thread), the same thread
// that created the objects: a non-free-threaded frame pool only yields frames
// through TryGetNextFrame from its creating thread.
type wgcWinState struct {
	api     *wgcProcs
	target  wgcTargetKind
	handle  uintptr
	stack   wgcResourceStack
	item    uintptr
	dev     *wgcDevice
	pool    uintptr
	session uintptr
	size    wgcSizeInt32
	// Last successfully read frame, used when no new frame arrives within
	// wgcNextFrameGrace (static surface).
	lastPixels   []byte
	lastW, lastH int
}

// close releases every object in reverse creation order (session → pool →
// device → item), each with IClosable::Close then Release.
func (st *wgcWinState) close() {
	st.stack.Close()
	st.item, st.pool, st.session = 0, 0, 0
	st.dev = nil
	st.size = wgcSizeInt32{}
	st.lastPixels = nil
	st.lastW, st.lastH = 0, 0
}

// open creates a fresh GraphicsCaptureItem, D3D11 device, frame pool and
// capture session for st.target/st.handle. On failure everything created so
// far is closed in reverse order before returning the error.
func (st *wgcWinState) open() error {
	api := st.api
	// 1. キャプチャ対象の GraphicsCaptureItem (ウィンドウ or モニタ)。
	interop, aerr := wgcActivationFactory(api, "Windows.Graphics.Capture.GraphicsCaptureItem", iidGraphicsCaptureItemInterop)
	if aerr != nil {
		return wgcFail(wgcReasonInitFailed, aerr)
	}
	var item uintptr
	var hr uintptr
	switch st.target {
	case wgcTargetWindow:
		hr = comCall(interop, wgcSlotCreateForWindow, st.handle,
			uintptr(unsafe.Pointer(&iidGraphicsCaptureItem)), uintptr(unsafe.Pointer(&item)))
	case wgcTargetMonitor:
		hr = comCall(interop, wgcSlotCreateForMonitor, st.handle,
			uintptr(unsafe.Pointer(&iidGraphicsCaptureItem)), uintptr(unsafe.Pointer(&item)))
	default:
		comRelease(interop)
		return wgcFail(wgcReasonCaptureFailed, errors.New("知らない撮影対象です"))
	}
	comRelease(interop)
	if hrFailed(hr) || item == 0 {
		return wgcCaptureFailed(hr, "GraphicsCaptureItem を作成できません")
	}
	st.item = item
	st.stack.Push("item", func(p uintptr) func() { return func() { wgcCloseClosable(p) } }(item))

	var size wgcSizeInt32
	hr = comCall(item, wgcSlotItemSize, uintptr(unsafe.Pointer(&size)))
	if hrFailed(hr) || size.Width <= 0 || size.Height <= 0 {
		st.close()
		return wgcCaptureFailed(hr, fmt.Sprintf("キャプチャ対象のサイズを取得できません (%dx%d)", size.Width, size.Height))
	}
	st.size = size

	// 2. フレーム受け取り用の D3D11 デバイス。
	dev, derr := wgcCreateDevice(api)
	if derr != nil {
		st.close()
		return wgcFail(wgcReasonInitFailed, derr)
	}
	st.dev = dev
	st.stack.Push("device", func(d *wgcDevice) func() { return func() { d.release() } }(dev))

	// 3. フレームプール。
	pool, perr := wgcCreateFramePool(api, dev.rtDevice, size.Width, size.Height)
	if perr != nil {
		st.close()
		return wgcFail(wgcReasonInitFailed, perr)
	}
	st.pool = pool
	st.stack.Push("pool", func(p uintptr) func() { return func() { wgcCloseClosable(p) } }(pool))

	// 4. キャプチャセッションを作って開始する。
	var session uintptr
	hr = comCall(pool, wgcSlotFramePoolCreateCaptureSession, item, uintptr(unsafe.Pointer(&session)))
	if hrFailed(hr) || session == 0 {
		st.close()
		return wgcCaptureFailed(hr, "キャプチャセッションを作成できません")
	}
	st.session = session
	st.stack.Push("session", func(p uintptr) func() { return func() { wgcCloseClosable(p) } }(session))
	if s2, ok := comQI(session, &iidGraphicsCaptureSession2); ok {
		// カーソルを画像に含める (既定も true だが、対応 OS では明示する)。失敗しても続行。
		comCall(s2, wgcSlotSession2SetCursor, 1)
		comRelease(s2)
	}
	if s3, ok := comQI(session, &iidGraphicsCaptureSession3); ok {
		// Windows 11 では既定でキャプチャ対象の周りに黄色い枠が描かれ、画像にも写る。
		// 対応 OS (Win11 22H2+) で枠を消す。拒否・失敗しても続行する。
		comCall(s3, wgcSlotSession3SetBorder, 0)
		comRelease(s3)
	}
	hr = comCall(session, wgcSlotSessionStart)
	if hrFailed(hr) {
		st.close()
		return wgcCaptureFailed(hr, "キャプチャを開始できません (StartCapture)")
	}
	return nil
}

// rebuild closes the current objects (reverse order) and opens them again at
// the target's current size.
func (st *wgcWinState) rebuild() error {
	st.close()
	return st.open()
}

// capture reads one frame from the running session, waiting up to
// wgcFirstFrameTimeout for the first frame and wgcNextFrameGrace afterwards.
func (st *wgcWinState) capture() ([]byte, int, int, error) {
	// 1. ウィンドウが閉じられていたら、このセッションは捨てて GDI へ落とす。
	if st.target == wgcTargetWindow {
		if alive, _, _ := pIsWindow.Call(st.handle); alive == 0 {
			return nil, 0, 0, wgcFail(wgcReasonCaptureFailed, errors.New("ウィンドウが閉じられました"))
		}
	}
	// 2. リサイズ検出: item のサイズがプール作成時のサイズと違えば、
	//    逆順で閉じて新しいサイズで作り直す。
	var size wgcSizeInt32
	hr := comCall(st.item, wgcSlotItemSize, uintptr(unsafe.Pointer(&size)))
	if hrFailed(hr) || size.Width <= 0 || size.Height <= 0 {
		return nil, 0, 0, wgcCaptureFailed(hr, fmt.Sprintf("キャプチャ対象のサイズを取得できません (%dx%d)", size.Width, size.Height))
	}
	if size.Width != st.size.Width || size.Height != st.size.Height {
		if rerr := st.rebuild(); rerr != nil {
			return nil, 0, 0, rerr
		}
	}

	// 3. 次のフレームを待つ (TryGetNextFrame を短い間隔で回す)。
	grace := wgcNextFrameGrace
	if st.lastPixels == nil {
		grace = wgcFirstFrameTimeout
	}
	if grace <= 0 {
		grace = 150 * time.Millisecond
	}
	var frame uintptr
	deadline := time.Now().Add(grace)
	for {
		hr = comCall(st.pool, wgcSlotFramePoolTryGetNextFrame, uintptr(unsafe.Pointer(&frame)))
		if hrFailed(hr) {
			return nil, 0, 0, wgcCaptureFailed(hr, "フレームを取得できません (TryGetNextFrame)")
		}
		if frame != 0 {
			break
		}
		if time.Now().After(deadline) {
			if st.lastPixels != nil {
				out := make([]byte, len(st.lastPixels))
				copy(out, st.lastPixels)
				return out, st.lastW, st.lastH, nil
			}
			return nil, 0, 0, wgcFail(wgcReasonTimeout, fmt.Errorf("%s 以内に最初のフレームが届きませんでした", grace))
		}
		time.Sleep(2 * time.Millisecond)
	}
	pixels, w, h, rerr := st.readFrame(frame)
	comRelease(frame)
	if rerr != nil {
		return nil, 0, 0, rerr
	}
	st.lastPixels = pixels
	st.lastW, st.lastH = w, h
	return pixels, w, h, nil
}

// readFrame extracts the RGBA pixels from one captured frame.
func (st *wgcWinState) readFrame(frame uintptr) ([]byte, int, int, error) {
	// フレームのサーフェスから ID3D11Texture2D を取り出して画素を読む。
	var surface uintptr
	hr := comCall(frame, wgcSlotCaptureFrameSurface, uintptr(unsafe.Pointer(&surface)))
	if hrFailed(hr) || surface == 0 {
		return nil, 0, 0, wgcFail(wgcReasonFrameInvalid, fmt.Errorf("フレームのサーフェスを取得できません: %s", hrHex(hr)))
	}
	defer comRelease(surface)

	access, ok := comQI(surface, &iidDirect3DDxgiInterfaceAccess)
	if !ok {
		return nil, 0, 0, wgcFail(wgcReasonFrameInvalid, errors.New("IDirect3DDxgiInterfaceAccess を取得できません"))
	}
	defer comRelease(access)

	var tex uintptr
	hr = comCall(access, wgcSlotDxgiInterfaceAccessGetInterface,
		uintptr(unsafe.Pointer(&iidID3D11Texture2D)), uintptr(unsafe.Pointer(&tex)))
	if hrFailed(hr) || tex == 0 {
		return nil, 0, 0, wgcFail(wgcReasonFrameInvalid, fmt.Errorf("ID3D11Texture2D を取得できません: %s", hrHex(hr)))
	}
	defer comRelease(tex)

	var desc wgcTexture2DDesc
	hr = comCall(tex, wgcSlotTexture2DGetDesc, uintptr(unsafe.Pointer(&desc)))
	if hrFailed(hr) {
		return nil, 0, 0, wgcFail(wgcReasonFrameInvalid, fmt.Errorf("テクスチャ情報を取得できません: %s", hrHex(hr)))
	}
	w, h := int(desc.Width), int(desc.Height)
	if w <= 0 || h <= 0 || w > 16384 || h > 16384 || int64(w)*int64(h) > 64*1024*1024 {
		return nil, 0, 0, wgcFail(wgcReasonFrameInvalid, fmt.Errorf("フレームの寸法が範囲外です: %dx%d", w, h))
	}
	pixels, rerr := wgcReadTexture(st.dev, tex, desc, w, h)
	if rerr != nil {
		return nil, 0, 0, rerr
	}
	return pixels, w, h, nil
}

// wgcCapReply is what the worker returns for one capture request.
type wgcCapReply struct {
	pixels []byte
	w, h   int
	err    error
}

// wgcWinSession is the cached session resource: a worker goroutine pinned to
// one OS thread that owns the WinRT objects and answers capture requests.
type wgcWinSession struct {
	key      string
	gen      atomic.Uint64
	api      *wgcProcs
	target   wgcTargetKind
	handle   uintptr
	reqCh    chan chan wgcCapReply
	stopCh   chan struct{}
	done     chan struct{}
	stopOnce sync.Once
	onExit   func()
}

// Close asks the worker to stop and waits (bounded) until it has closed its
// COM objects in reverse order and exited.
func (s *wgcWinSession) Close() {
	s.stopOnce.Do(func() { close(s.stopCh) })
	select {
	case <-s.done:
	case <-time.After(3 * time.Second):
		// ワーカーが COM 呼び出しで固まっていても呼び出し元は待たせない。
	}
}

// capture sends one capture request to the worker and waits for the reply.
func (s *wgcWinSession) capture() ([]byte, int, int, error) {
	reply := make(chan wgcCapReply, 1)
	timer := time.NewTimer(wgcSessionReplyTimeout)
	defer timer.Stop()
	select {
	case s.reqCh <- reply:
	case <-s.done:
		return nil, 0, 0, wgcFail(wgcReasonCaptureFailed, errors.New("WGC セッションは終了しました"))
	case <-timer.C:
		return nil, 0, 0, wgcFail(wgcReasonTimeout, errors.New("WGC の撮影要求が受け付けられませんでした"))
	}
	select {
	case r := <-reply:
		return r.pixels, r.w, r.h, r.err
	case <-s.done:
		return nil, 0, 0, wgcFail(wgcReasonCaptureFailed, errors.New("WGC セッションは終了しました"))
	case <-timer.C:
		return nil, 0, 0, wgcFail(wgcReasonTimeout, errors.New("WGC の応答待ちがタイムアウトしました"))
	}
}

// run is the worker's main loop. Cleanup order: resources (IClosable::Close →
// Release, reverse creation order) → RoUninitialize → cache forget → done
// (wakes Close) → UnlockOSThread.
func (s *wgcWinSession) run(ready chan error) {
	runtime.LockOSThread()
	uninit, ierr := wgcInitThread(s.api)
	if ierr != nil {
		ready <- wgcFail(wgcReasonInitFailed, ierr)
		if s.onExit != nil {
			s.onExit()
		}
		close(s.done)
		runtime.UnlockOSThread()
		return
	}
	st := &wgcWinState{api: s.api, target: s.target, handle: s.handle}
	if oerr := st.open(); oerr != nil {
		if uninit {
			wgcSyscall(s.api.roUninitialize)
		}
		ready <- oerr
		if s.onExit != nil {
			s.onExit()
		}
		close(s.done)
		runtime.UnlockOSThread()
		return
	}
	ready <- nil
	idle := time.NewTimer(wgcSessionIdleTimeout)
	defer func() {
		idle.Stop()
		st.close()
		if uninit {
			wgcSyscall(s.api.roUninitialize)
		}
		if s.onExit != nil {
			s.onExit()
		}
		close(s.done)
		runtime.UnlockOSThread()
	}()
	for {
		select {
		case reply := <-s.reqCh:
			if !idle.Stop() {
				select {
				case <-idle.C:
				default:
				}
			}
			pixels, w, h, cerr := st.capture()
			reply <- wgcCapReply{pixels: pixels, w: w, h: h, err: cerr}
			idle.Reset(wgcSessionIdleTimeout)
		case <-idle.C:
			return
		case <-s.stopCh:
			return
		}
	}
}

// wgcOpenSession is the cache's open callback: it starts one worker for the
// target encoded in key and waits until its COM objects are ready.
func wgcOpenSession(key string) (wgcSessionResource, error) {
	api, perr := loadWGCProcs()
	if perr != nil {
		return nil, wgcFail(wgcReasonUnsupported, perr)
	}
	target, handle, ok := wgcParseSessionKey(key)
	if !ok {
		return nil, wgcFail(wgcReasonCaptureFailed, errors.New("不正な撮影対象キー: "+key))
	}
	sess := &wgcWinSession{key: key, api: api, target: target, handle: handle,
		reqCh: make(chan chan wgcCapReply), stopCh: make(chan struct{}), done: make(chan struct{})}
	sess.onExit = func() { wgcSessions.Forget(sess.gen.Load()) }
	ready := make(chan error, 1)
	go sess.run(ready)
	if oerr := <-ready; oerr != nil {
		return nil, oerr
	}
	return sess, nil
}

// wgcSessions is the process-wide WGC session cache (one active target).
// Set in init so wgcOpenSession's onExit closure can refer back to it.
var wgcSessions *wgcSessionCache

func init() {
	wgcSessions = newWGCSessionCache(nil, wgcSessionIdleTimeout, wgcOpenSession)
}

// wgcCaptureWindow はウィンドウ (HWND) を WGC で撮り、RGBA 画素と実寸法を返す。
func wgcCaptureWindow(hwnd uintptr) ([]byte, int, int, error) {
	return wgcCapture(wgcTargetWindow, hwnd)
}

// wgcCaptureMonitor はモニタ (HMONITOR) を WGC で撮り、RGBA 画素と実寸法を返す。
func wgcCaptureMonitor(hmon uintptr) ([]byte, int, int, error) {
	return wgcCapture(wgcTargetMonitor, hmon)
}

// wgcCapture returns one frame from the cached session for the target,
// opening/reusing it as needed. Errors invalidate the cached session so the
// next capture recreates it (and runCapture falls back to GDI meanwhile).
func wgcCapture(target wgcTargetKind, handle uintptr) (rgba []byte, width, height int, err error) {
	if _, perr := loadWGCProcs(); perr != nil {
		return nil, 0, 0, wgcFail(wgcReasonUnsupported, perr)
	}
	key := wgcSessionKey(target, handle)
	gen, res, aerr := wgcSessions.Acquire(key)
	if aerr != nil {
		return nil, 0, 0, aerr
	}
	sess, ok := res.(*wgcWinSession)
	if !ok {
		wgcSessions.Invalidate(gen)
		return nil, 0, 0, wgcFail(wgcReasonCaptureFailed, errors.New("WGC セッションの型が不正です"))
	}
	sess.gen.Store(gen)
	pixels, w, h, cerr := sess.capture()
	if cerr != nil {
		wgcSessions.Invalidate(gen)
		return nil, 0, 0, cerr
	}
	wgcSessions.Touch(gen)
	return pixels, w, h, nil
}

// ---- 実行時サポート判定 ----

var wgcSupportState struct {
	once      sync.Once
	supported bool
}

// wgcRuntimeSupported は GraphicsCaptureSession.IsSupported を 1 回だけ確かめて覚えておく。
// Windows 10 1903 未満や API が無い環境では false になり、GDI 経路だけを使う。
func wgcRuntimeSupported() bool {
	wgcSupportState.once.Do(func() {
		wgcSupportState.supported = probeWGCSupport()
	})
	return wgcSupportState.supported
}

func probeWGCSupport() bool {
	api, err := loadWGCProcs()
	if err != nil {
		return false
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	uninit, err := wgcInitThread(api)
	if err != nil {
		return false
	}
	if uninit {
		defer wgcSyscall(api.roUninitialize)
	}
	statics, err := wgcActivationFactory(api, "Windows.Graphics.Capture.GraphicsCaptureSession", iidGraphicsCaptureSessionStatics)
	if err != nil {
		return false
	}
	defer comRelease(statics)
	var supported byte
	hr := comCall(statics, wgcSlotSessionStaticsIsSupported, uintptr(unsafe.Pointer(&supported)))
	if hrFailed(hr) {
		return false
	}
	return supported != 0
}

// ---- 撮影計画 (ウィンドウ実機向けの組み立て) ----

// defaultWGCBreaker は WGC が 3 回続けて失敗したら 60 秒間 WGC を休ませる。
var defaultWGCBreaker = newWGCBreaker(3, 60*time.Second, time.Now)

// newPlatformCapturePlan は Windows 実機の状態 (WGC 対応可否・環境変数・ブレーカー) から
// 1 回の撮影の計画を立てる。
func newPlatformCapturePlan(argMode, targetKind string) capturePlan {
	m, _ := normalizeCaptureMode(argMode)
	return capturePlan{
		RequestedMode: effectiveCaptureMode(m, captureModeFromEnv()),
		TargetKind:    targetKind,
		Supported:     wgcRuntimeSupported(),
		Breaker:       defaultWGCBreaker,
	}
}

// monitorHandleFor は screen (主モニタ) / monitor:<index> の HMONITOR を返す。
// monitor:<index> の範囲は呼び出し前に screenRectFor で検証済み。
func monitorHandleFor(kind string, index int) uintptr {
	switch kind {
	case "screen":
		// POINT{0, 0} は 8 バイトの値渡し (0)。MONITOR_DEFAULTTOPRIMARY = 1。
		h, _, _ := pWgcMonitorFromPoint.Call(0, 1)
		return h
	case "monitor":
		mons := listMonitors()
		if index >= 0 && index < len(mons) {
			return mons[index]
		}
	}
	return 0
}
