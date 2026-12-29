package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"strings"
	"testing"
	"time"
)

func TestNormalizeCaptureMode(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"", ""},
		{"auto", ""},
		{" AUTO ", ""},
		{"wgc", captureModeWGC},
		{"WGC", captureModeWGC},
		{" gdi ", captureModeGDI},
	}
	for _, c := range cases {
		got, err := normalizeCaptureMode(c.in)
		if err != nil || got != c.want {
			t.Fatalf("normalizeCaptureMode(%q) = %q, %v; want %q", c.in, got, err, c.want)
		}
	}
	if _, err := normalizeCaptureMode("dxgi"); err == nil {
		t.Fatal("知らない capture_mode はエラー")
	} else {
		wantCode(t, err, "bad_args")
	}

	// normalizeCaptureOptsMode は format/quality/max_width の検証もそのまま通す
	opts, err := normalizeCaptureOptsMode("JPG", 0, 1280, "wgc")
	if err != nil || opts.Format != "jpeg" || opts.MaxWidth != 1280 || opts.Mode != captureModeWGC {
		t.Fatalf("normalizeCaptureOptsMode = %+v, %v", opts, err)
	}
	// capture_mode 未指定なら Mode は空 (auto) で、従来の normalizeCaptureOpts と一致する
	base, err := normalizeCaptureOpts("png", 80, 0)
	if err != nil {
		t.Fatal(err)
	}
	withAuto, err := normalizeCaptureOptsMode("png", 80, 0, "auto")
	if err != nil {
		t.Fatal(err)
	}
	if base != withAuto || base.Mode != "" {
		t.Fatalf("auto = %+v, 従来 = %+v", withAuto, base)
	}
	if _, err := normalizeCaptureOptsMode("png", 80, 0, "bogus"); err == nil {
		t.Fatal("知らない capture_mode は bad_args")
	} else {
		wantCode(t, err, "bad_args")
	}
}

func TestEffectiveCaptureMode(t *testing.T) {
	cases := []struct{ arg, env, want string }{
		{"", "", captureModeAuto},
		{"", captureModeWGC, captureModeWGC},
		{"", captureModeGDI, captureModeGDI},
		{captureModeWGC, captureModeGDI, captureModeWGC}, // ジョブ引数が環境変数より優先
		{captureModeGDI, captureModeWGC, captureModeGDI},
	}
	for _, c := range cases {
		if got := effectiveCaptureMode(c.arg, c.env); got != c.want {
			t.Fatalf("effectiveCaptureMode(%q,%q) = %q; want %q", c.arg, c.env, got, c.want)
		}
	}

	t.Setenv(captureModeEnvVar, "gdi")
	if got := captureModeFromEnv(); got != captureModeGDI {
		t.Fatalf("captureModeFromEnv = %q, want gdi", got)
	}
	t.Setenv(captureModeEnvVar, "nonsense")
	if got := captureModeFromEnv(); got != "" {
		t.Fatalf("知らない環境変数値は無視される: %q", got)
	}
}

func TestCapturePlanTryWGC(t *testing.T) {
	ok := capturePlan{RequestedMode: captureModeAuto, TargetKind: captureTargetWindow, Supported: true}
	if try, reason := ok.tryWGC(); !try || reason != "" {
		t.Fatalf("auto+window+supported: try=%v reason=%q", try, reason)
	}
	if try, reason := (capturePlan{RequestedMode: captureModeGDI, TargetKind: captureTargetWindow, Supported: true}).tryWGC(); try || reason != "" {
		t.Fatalf("gdi 指定: try=%v reason=%q (理由は空のはず)", try, reason)
	}
	if try, reason := (capturePlan{RequestedMode: captureModeAuto, TargetKind: captureTargetWindow, Supported: false}).tryWGC(); try || reason != wgcReasonUnsupported {
		t.Fatalf("不支持: try=%v reason=%q", try, reason)
	}
	if try, reason := (capturePlan{RequestedMode: captureModeAuto, TargetKind: captureTargetAll, Supported: true}).tryWGC(); try || reason != wgcReasonMultiMonitor {
		t.Fatalf("screen:all: try=%v reason=%q", try, reason)
	}
	// 明示 wgc でも screen:all は WGC にできないので GDI に落ちる理由が付く
	if try, reason := (capturePlan{RequestedMode: captureModeWGC, TargetKind: captureTargetAll, Supported: true}).tryWGC(); try || reason != wgcReasonMultiMonitor {
		t.Fatalf("wgc+all: try=%v reason=%q", try, reason)
	}
	if try, reason := (capturePlan{RequestedMode: captureModeWGC, TargetKind: captureTargetMonitor, Supported: true}).tryWGC(); !try || reason != "" {
		t.Fatalf("wgc+monitor: try=%v reason=%q", try, reason)
	}
}

func TestRunCaptureWGCSuccess(t *testing.T) {
	gdiCalled := false
	plan := capturePlan{RequestedMode: captureModeAuto, TargetKind: captureTargetWindow, Supported: true}
	frame, err := runCapture(plan,
		func() (CaptureFrame, error) { return CaptureFrame{Image: []byte("wgc"), MimeType: "image/png"}, nil },
		func() (CaptureFrame, error) { gdiCalled = true; return CaptureFrame{Image: []byte("gdi")}, nil })
	if err != nil {
		t.Fatal(err)
	}
	if gdiCalled {
		t.Fatal("WGC が成功したら GDI は呼ばない")
	}
	if frame.Mode != captureModeWGC || frame.FallbackReason != "" || string(frame.Image) != "wgc" {
		t.Fatalf("frame = %+v", frame)
	}
}

func TestRunCaptureFallbackOnWGCFailure(t *testing.T) {
	wgcCalls, gdiCalls := 0, 0
	plan := capturePlan{RequestedMode: captureModeAuto, TargetKind: captureTargetWindow, Supported: true}
	frame, err := runCapture(plan,
		func() (CaptureFrame, error) {
			wgcCalls++
			return CaptureFrame{}, wgcFail(wgcReasonTimeout, errors.New("no frame"))
		},
		func() (CaptureFrame, error) {
			gdiCalls++
			return CaptureFrame{Image: []byte("gdi"), MimeType: "image/png"}, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	if wgcCalls != 1 || gdiCalls != 1 {
		t.Fatalf("wgcCalls=%d gdiCalls=%d", wgcCalls, gdiCalls)
	}
	if frame.Mode != captureModeGDI || frame.FallbackReason != wgcReasonTimeout || string(frame.Image) != "gdi" {
		t.Fatalf("frame = %+v", frame)
	}
}

func TestRunCaptureFallbackUnknownErrorReason(t *testing.T) {
	plan := capturePlan{RequestedMode: captureModeWGC, TargetKind: captureTargetMonitor, Supported: true}
	frame, err := runCapture(plan,
		func() (CaptureFrame, error) { return CaptureFrame{}, errors.New("素のエラー") },
		func() (CaptureFrame, error) { return CaptureFrame{Image: []byte("gdi")}, nil })
	if err != nil {
		t.Fatal(err)
	}
	if frame.Mode != captureModeGDI || frame.FallbackReason != wgcReasonFailed {
		t.Fatalf("frame = %+v", frame)
	}
}

func TestRunCaptureSkipWGC(t *testing.T) {
	cases := []struct {
		name   string
		plan   capturePlan
		reason string
	}{
		{"gdi 指定", capturePlan{RequestedMode: captureModeGDI, TargetKind: captureTargetWindow, Supported: true}, ""},
		{"WGC 不支持", capturePlan{RequestedMode: captureModeAuto, TargetKind: captureTargetWindow, Supported: false}, wgcReasonUnsupported},
		{"screen:all", capturePlan{RequestedMode: captureModeAuto, TargetKind: captureTargetAll, Supported: true}, wgcReasonMultiMonitor},
	}
	for _, c := range cases {
		wgcCalls := 0
		frame, err := runCapture(c.plan,
			func() (CaptureFrame, error) { wgcCalls++; return CaptureFrame{}, nil },
			func() (CaptureFrame, error) { return CaptureFrame{Image: []byte("gdi")}, nil })
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if wgcCalls != 0 {
			t.Fatalf("%s: WGC を試してはいけない", c.name)
		}
		if frame.Mode != captureModeGDI || frame.FallbackReason != c.reason {
			t.Fatalf("%s: frame = %+v, want reason %q", c.name, frame, c.reason)
		}
	}
}

func TestRunCaptureBothFail(t *testing.T) {
	plan := capturePlan{RequestedMode: captureModeAuto, TargetKind: captureTargetWindow, Supported: true}
	_, err := runCapture(plan,
		func() (CaptureFrame, error) { return CaptureFrame{}, wgcFail(wgcReasonDenied, errors.New("denied")) },
		func() (CaptureFrame, error) { return CaptureFrame{}, jobErr("io_error", "BitBlt 失敗") })
	if err == nil {
		t.Fatal("両方失敗ならエラー")
	}
	wantCode(t, err, "io_error") // GDI 経路のエラーコードは従来どおり
}

func TestWGCBreaker(t *testing.T) {
	now := time.Unix(1_000, 0)
	clock := func() time.Time { return now }
	b := newWGCBreaker(2, 30*time.Second, clock)
	if !b.allow() {
		t.Fatal("最初は許可")
	}
	b.failure()
	if !b.allow() {
		t.Fatal("しきい値未満はまだ許可")
	}
	b.failure() // 2 回目で開く
	if b.allow() {
		t.Fatal("しきい値到達後はクールダウン中なので不許可")
	}
	now = now.Add(31 * time.Second)
	if !b.allow() {
		t.Fatal("クールダウン経過後は再試行を許可")
	}
	b.failure() // 半開状態での失敗: すぐまた開く
	if b.allow() {
		t.Fatal("再失敗でまたクールダウン")
	}
	now = now.Add(31 * time.Second)
	b.success()
	if !b.allow() {
		t.Fatal("成功したらリセット")
	}
	// 成功後は再度しきい値まで連続失敗しないと開かない
	b.failure()
	if !b.allow() {
		t.Fatal("成功後 1 回目の失敗では開かない")
	}
}

func TestRunCaptureBreakerSkipsWGC(t *testing.T) {
	now := time.Unix(2_000, 0)
	b := newWGCBreaker(1, time.Minute, func() time.Time { return now })
	plan := capturePlan{RequestedMode: captureModeAuto, TargetKind: captureTargetWindow, Supported: true, Breaker: b}
	wgcCalls := 0
	wgcFailFn := func() (CaptureFrame, error) { wgcCalls++; return CaptureFrame{}, wgcFail(wgcReasonTimeout, nil) }
	gdiFn := func() (CaptureFrame, error) { return CaptureFrame{Image: []byte("gdi")}, nil }

	frame, err := runCapture(plan, wgcFailFn, gdiFn)
	if err != nil || frame.FallbackReason != wgcReasonTimeout {
		t.Fatalf("1回目: %+v, %v", frame, err)
	}
	// ブレーカーが開いているので 2 回目は WGC を試さずに GDI
	frame, err = runCapture(plan, wgcFailFn, gdiFn)
	if err != nil || frame.Mode != captureModeGDI || frame.FallbackReason != wgcReasonBackoff {
		t.Fatalf("2回目: %+v, %v", frame, err)
	}
	if wgcCalls != 1 {
		t.Fatalf("クールダウン中は WGC を呼ばない (calls=%d)", wgcCalls)
	}
	// クールダウン経過後はまた WGC を試す
	now = now.Add(2 * time.Minute)
	if _, err := runCapture(plan, func() (CaptureFrame, error) {
		wgcCalls++
		return CaptureFrame{Image: []byte("wgc")}, nil
	}, gdiFn); err != nil {
		t.Fatal(err)
	}
	if wgcCalls != 2 {
		t.Fatalf("クールダウン後は再試行する (calls=%d)", wgcCalls)
	}
}

func TestWGCGUIDs(t *testing.T) {
	ids := map[string]wgcGuid{
		"3628e81b-3cac-4c60-b7f4-23ce0e0c3356": iidGraphicsCaptureItemInterop,
		"79c3f95b-31f7-4ec2-a464-632ef5d30760": iidGraphicsCaptureItem,
		"2c39ae40-7d2e-5044-804e-8b6799d4cf9e": iidGraphicsCaptureSession2,
		"f2cdd966-22ae-5ea1-9596-3a289344c3be": iidGraphicsCaptureSession3,
		"2224a540-5974-49aa-b232-0882536f4cb5": iidGraphicsCaptureSessionStatics,
		"7784056a-67aa-4d53-ae54-1088d5a8ca21": iidDirect3D11CaptureFramePoolStatics,
		"a37624ab-8d5f-4650-9d3e-9eae3d9bc670": iidDirect3DDevice,
		"a9b3d012-3df2-4ee3-b8d1-8695f457d3c1": iidDirect3DDxgiInterfaceAccess,
		"30d5a829-7fa4-4026-83bb-d75bae4ea99e": iidIClosable,
		"6f15aaf2-d208-4e89-9ab4-489535d34f9c": iidID3D11Texture2D,
		"54ec77fa-1377-44e6-8c32-88fd5f44c84c": iidIDXGIDevice,
	}
	for want, got := range ids {
		if got.String() != want {
			t.Fatalf("GUID = %s, want %s", got.String(), want)
		}
		if again, err := parseWGCGuid(strings.ToUpper(want)); err != nil || again != got {
			t.Fatalf("parseWGCGuid(%s) = %v, %v", want, again, err)
		}
	}
	if _, err := parseWGCGuid("not-a-guid"); err == nil {
		t.Fatal("不正な GUID はエラー")
	}
}

func TestScreenshotReportsCaptureMode(t *testing.T) {
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, image.NewNRGBA(image.Rect(0, 0, 4, 2))); err != nil {
		t.Fatal(err)
	}
	be := &fakeBackend{
		rects:           map[string]Rect{"101": {X: 1, Y: 2, Width: 100, Height: 50}},
		captureImg:      pngBuf.Bytes(),
		captureMode:     captureModeWGC,
		captureFallback: "",
		wins:            []Window{{WindowID: "101", Title: "t", Process: "app.exe"}},
	}
	a := newAgent(nil, be, nil)
	c, err := a.screenshotWithOpts("101", CaptureOpts{Mode: captureModeWGC})
	if err != nil {
		t.Fatal(err)
	}
	if c.CaptureMode != captureModeWGC || c.CaptureFallbackReason != "" {
		t.Fatalf("capture metadata = %q / %q", c.CaptureMode, c.CaptureFallbackReason)
	}
	raw, _ := json.Marshal(c)
	if !strings.Contains(string(raw), `"capture_mode":"wgc"`) {
		t.Fatalf("capture_mode が JSON に出ない: %s", raw)
	}
	if strings.Contains(string(raw), "capture_fallback_reason") {
		t.Fatalf("理由が空ならフィールドを出さない: %s", raw)
	}
	if len(be.captureOpts) != 1 || be.captureOpts[0].Mode != captureModeWGC {
		t.Fatalf("CaptureOpts = %+v", be.captureOpts)
	}

	// GDI にフォールバックしたときは理由も返す
	be2 := &fakeBackend{
		rects:           map[string]Rect{"101": {Width: 10, Height: 10}},
		captureImg:      pngBuf.Bytes(),
		captureMode:     captureModeGDI,
		captureFallback: wgcReasonTimeout,
	}
	a2 := newAgent(nil, be2, nil)
	c2, err := a2.screenshot("101")
	if err != nil {
		t.Fatal(err)
	}
	if c2.CaptureMode != captureModeGDI || c2.CaptureFallbackReason != wgcReasonTimeout {
		t.Fatalf("capture metadata = %q / %q", c2.CaptureMode, c2.CaptureFallbackReason)
	}
	raw2, _ := json.Marshal(c2)
	if !strings.Contains(string(raw2), `"capture_fallback_reason":"wgc_timeout"`) {
		t.Fatalf("capture_fallback_reason が JSON に出ない: %s", raw2)
	}

	// 撮影方式の報告がない旧いバックエンドではフィールド自体を出さない (互換)
	be3 := &fakeBackend{rects: map[string]Rect{"101": {Width: 10, Height: 10}}, captureImg: pngBuf.Bytes()}
	a3 := newAgent(nil, be3, nil)
	c3, err := a3.screenshot("101")
	if err != nil {
		t.Fatal(err)
	}
	raw3, _ := json.Marshal(c3)
	if strings.Contains(string(raw3), "capture_mode") || strings.Contains(string(raw3), "capture_fallback_reason") {
		t.Fatalf("空のメタデータは出さない: %s", raw3)
	}
}
