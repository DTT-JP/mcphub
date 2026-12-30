package main

import (
	"encoding/binary"
	"strings"
	"testing"
	"time"
	"unsafe"
)

// ---- v0.1.5: 絶対座標の正規化 ----

func TestNormalizeVirtualDeskSingleMonitor(t *testing.T) {
	vd := virtualDeskRect{X: 0, Y: 0, W: 1920, H: 1080}
	cases := []struct {
		x, y   int
		wx, wy int32
	}{
		{0, 0, 0, 0},
		{1919, 1079, 65535, 65535},
		{960, 540, 32785, 32798},
		{1, 1, 34, 61},
	}
	for _, c := range cases {
		nx, ny := normalizeVirtualDesk(c.x, c.y, vd)
		if nx != c.wx || ny != c.wy {
			t.Errorf("normalize(%d,%d) = (%d,%d), want (%d,%d)", c.x, c.y, nx, ny, c.wx, c.wy)
		}
	}
	// 範囲外は 0..65535 に丸める (以前のように相対移動で吹き飛ばさない)
	if nx, ny := normalizeVirtualDesk(-100, 5000, vd); nx != 0 || ny != 65535 {
		t.Errorf("clamp: (%d,%d)", nx, ny)
	}
}

func TestNormalizeVirtualDeskMultiMonitorNegativeOrigin(t *testing.T) {
	// 左にサブモニタ (1920x1080)、右に主モニタ (原点 0,0) がある仮想デスクトップ
	vd := virtualDeskRect{X: -1920, Y: 0, W: 3840, H: 1080}
	if nx, ny := normalizeVirtualDesk(-1920, 0, vd); nx != 0 || ny != 0 {
		t.Errorf("left-top = (%d,%d), want (0,0)", nx, ny)
	}
	if nx, ny := normalizeVirtualDesk(0, 0, vd); nx != 32776 || ny != 0 {
		t.Errorf("primary origin = (%d,%d), want (32776,0)", nx, ny)
	}
	if nx, ny := normalizeVirtualDesk(1919, 1079, vd); nx != 65535 || ny != 65535 {
		t.Errorf("right-bottom = (%d,%d), want (65535,65535)", nx, ny)
	}

	// 上下に積んだモニタ (上のモニタが負の Y)
	vd2 := virtualDeskRect{X: 0, Y: -1080, W: 1920, H: 2160}
	if _, ny := normalizeVirtualDesk(0, -1080, vd2); ny != 0 {
		t.Errorf("top monitor origin y = %d, want 0", ny)
	}
	if _, ny := normalizeVirtualDesk(0, 0, vd2); ny != 32783 {
		t.Errorf("primary origin y = %d, want 32783", ny)
	}
	if _, ny := normalizeVirtualDesk(0, 1079, vd2); ny != 65535 {
		t.Errorf("bottom y = %d, want 65535", ny)
	}

	// 2560x1440 の中央
	vd3 := virtualDeskRect{W: 2560, H: 1440}
	if nx, ny := normalizeVirtualDesk(1280, 720, vd3); nx != 32780 || ny != 32790 {
		t.Errorf("2560x1440 center = (%d,%d), want (32780,32790)", nx, ny)
	}
	// 幅や高さが 1 以下でも 0 を返すだけ (ゼロ除算しない)
	if nx, ny := normalizeVirtualDesk(5, 5, virtualDeskRect{W: 1, H: 0}); nx != 0 || ny != 0 {
		t.Errorf("degenerate: (%d,%d)", nx, ny)
	}
}

func TestAbsMouseInputHasAbsoluteVirtualDeskFlags(t *testing.T) {
	vd := virtualDeskRect{X: -1920, Y: 0, W: 3840, H: 1080}
	nx, ny := normalizeVirtualDesk(-480, 540, vd)
	in := absMouseInput(mouseLeftDown, nx, ny, 0)
	raw := (*[40]byte)(unsafe.Pointer(&in))
	if binary.LittleEndian.Uint32(raw[0:]) != inputMouse {
		t.Fatalf("type = %d", binary.LittleEndian.Uint32(raw[0:]))
	}
	// MOUSEINPUT は offset 8 から: dx(4) dy(4) mouseData(4) flags(4)
	if got := int32(binary.LittleEndian.Uint32(raw[8:])); got != nx {
		t.Errorf("dx = %d, want %d", got, nx)
	}
	if got := int32(binary.LittleEndian.Uint32(raw[12:])); got != ny {
		t.Errorf("dy = %d, want %d", got, ny)
	}
	flags := binary.LittleEndian.Uint32(raw[20:])
	want := uint32(mouseLeftDown | mouseMove | mouseAbsolute | mouseVirtualDesk)
	if flags != want {
		t.Errorf("flags = %#x, want %#x (ABSOLUTE|VIRTUALDESK が無いと相対移動になる)", flags, want)
	}
	if flags&mouseAbsolute == 0 || flags&mouseVirtualDesk == 0 {
		t.Fatalf("absolute/virtualdesk フラグが立っていない: %#x", flags)
	}
	// move 単体 (ボタン無し)
	mv := absMouseInput(mouseMove, 0, 0, 0)
	mflags := binary.LittleEndian.Uint32((*[40]byte)(unsafe.Pointer(&mv))[20:])
	if mflags != mouseMove|mouseAbsolute|mouseVirtualDesk {
		t.Errorf("move flags = %#x", mflags)
	}
}

// ---- v0.1.5: type_keys の文字 → 仮想キー / Shift ----

func TestCharToKeyStroke(t *testing.T) {
	cases := []struct {
		r     rune
		vk    uint16
		shift bool
		ok    bool
	}{
		{'a', 0x41, false, true},
		{'z', 0x5A, false, true},
		{'A', 0x41, true, true},
		{'Z', 0x5A, true, true},
		{'0', 0x30, false, true},
		{'9', 0x39, false, true},
		{' ', 0x20, false, true},
		{'\n', 0x0D, false, true},
		{'\t', 0x09, false, true},
		{'-', 0xBD, false, true},
		{'=', 0xBB, false, true},
		{'[', 0xDB, false, true},
		{']', 0xDD, false, true},
		{'\\', 0xDC, false, true},
		{';', 0xBA, false, true},
		{'\'', 0xDE, false, true},
		{',', 0xBC, false, true},
		{'.', 0xBE, false, true},
		{'/', 0xBF, false, true},
		{'`', 0xC0, false, true},
		{'!', 0x31, true, true},
		{'@', 0x32, true, true},
		{'#', 0x33, true, true},
		{'$', 0x34, true, true},
		{'%', 0x35, true, true},
		{'^', 0x36, true, true},
		{'&', 0x37, true, true},
		{'*', 0x38, true, true},
		{'(', 0x39, true, true},
		{')', 0x30, true, true},
		{'_', 0xBD, true, true},
		{'+', 0xBB, true, true},
		{'{', 0xDB, true, true},
		{'}', 0xDD, true, true},
		{'|', 0xDC, true, true},
		{':', 0xBA, true, true},
		{'"', 0xDE, true, true},
		{'<', 0xBC, true, true},
		{'>', 0xBE, true, true},
		{'?', 0xBF, true, true},
		{'~', 0xC0, true, true},
		// 使えない文字
		{'あ', 0, false, false},
		{'é', 0, false, false},
		{'€', 0, false, false},
		{0x00, 0, false, false},
		{0x7F, 0, false, false},
	}
	for _, c := range cases {
		ks, ok := charToKeyStroke(c.r)
		if ok != c.ok {
			t.Errorf("charToKeyStroke(%q) ok=%v, want %v", c.r, ok, c.ok)
			continue
		}
		if !ok {
			continue
		}
		if ks.Vk != c.vk || ks.Shift != c.shift {
			t.Errorf("charToKeyStroke(%q) = {vk:%#x shift:%v}, want {vk:%#x shift:%v}", c.r, ks.Vk, ks.Shift, c.vk, c.shift)
		}
	}
	// ASCII の印字可能文字は全部変換できる
	for r := rune(0x20); r <= 0x7E; r++ {
		if _, ok := charToKeyStroke(r); !ok {
			t.Errorf("印字可能文字 %q が変換できない", r)
		}
	}
}

func TestTypeKeysDelayClamp(t *testing.T) {
	ptr := func(v int) *int { return &v }
	cases := []struct {
		in   *int
		want time.Duration
	}{
		{nil, 15 * time.Millisecond},
		{ptr(-10), 0},
		{ptr(0), 0},
		{ptr(25), 25 * time.Millisecond},
		{ptr(200), 200 * time.Millisecond},
		{ptr(999), 200 * time.Millisecond},
	}
	for _, c := range cases {
		if got := clampTypeKeysDelay(c.in); got != c.want {
			t.Errorf("clampTypeKeysDelay(%v) = %v, want %v", c.in, got, c.want)
		}
	}
}

func TestTypeKeyInputsWithAndWithoutShift(t *testing.T) {
	// Shift なし: 2 イベント (押す → 離す)
	ks, _ := charToKeyStroke('a')
	list := typeKeyInputs(ks)
	if len(list) != 2 {
		t.Fatalf("len = %d, want 2", len(list))
	}
	vkOf := func(in winINPUT) uint16 { return binary.LittleEndian.Uint16((*[40]byte)(unsafe.Pointer(&in))[8:]) }
	flOf := func(in winINPUT) uint32 { return binary.LittleEndian.Uint32((*[40]byte)(unsafe.Pointer(&in))[12:]) }
	if vkOf(list[0]) != 0x41 || flOf(list[0]) != 0 {
		t.Errorf("down: vk=%#x flags=%#x", vkOf(list[0]), flOf(list[0]))
	}
	if vkOf(list[1]) != 0x41 || flOf(list[1]) != keyUp {
		t.Errorf("up: vk=%#x flags=%#x", vkOf(list[1]), flOf(list[1]))
	}

	// Shift あり: Shift 押下 → キー押下 → キー離す → Shift 離す
	ksS, _ := charToKeyStroke('A')
	listS := typeKeyInputs(ksS)
	if len(listS) != 4 {
		t.Fatalf("shift len = %d, want 4", len(listS))
	}
	wantVK := []uint16{vkShift, 0x41, 0x41, vkShift}
	wantFlags := []uint32{0, 0, keyUp, keyUp}
	for i := range wantVK {
		if vkOf(listS[i]) != wantVK[i] || flOf(listS[i]) != wantFlags[i] {
			t.Errorf("shift[%d]: vk=%#x flags=%#x, want vk=%#x flags=%#x", i, vkOf(listS[i]), flOf(listS[i]), wantVK[i], wantFlags[i])
		}
	}
}

func TestValidateTypeKeysAndPasteText(t *testing.T) {
	if e := validateTypeKeysText(""); e == nil || e.Code != "bad_args" {
		t.Errorf("空 text は bad_args のはず: %v", e)
	}
	if e := validateTypeKeysText("Hello, world!\n\t123"); e != nil {
		t.Errorf("正しい text が通らない: %v", e)
	}
	if e := validateTypeKeysText("あいう"); e == nil || e.Code != "bad_args" {
		t.Errorf("非 ASCII は bad_args のはず: %v", e)
	}
	long := make([]byte, 4097)
	for i := range long {
		long[i] = 'a'
	}
	if e := validateTypeKeysText(string(long)); e == nil || e.Code != "bad_args" {
		t.Errorf("長すぎる text は bad_args のはず: %v", e)
	}

	if e := validatePasteText(""); e == nil || e.Code != "bad_args" {
		t.Errorf("空 paste は bad_args のはず: %v", e)
	}
	if e := validatePasteText("a\x00b"); e == nil || e.Code != "bad_args" {
		t.Errorf("NUL 入り paste は bad_args のはず: %v", e)
	}
	if e := validatePasteText("こんにちは、ペイント"); e != nil {
		t.Errorf("日本語 paste が通らない: %v", e)
	}
}

// ---- v0.1.5: screen.go の検証 (paste / type_keys) ----

func TestInputOpPasteAndTypeKeysValidation(t *testing.T) {
	h := newFakeHub(t)
	rect := Rect{X: 10, Y: 20, Width: 200, Height: 100}
	be := &fakeBackend{rects: map[string]Rect{"101": rect}, captureImg: []byte("PNGDATA")}
	a := newTestAgent(t, h, be)
	cap1, err := a.screenshot("101")
	if err != nil {
		t.Fatal(err)
	}
	base := InputOp{WindowID: "101", CaptureID: cap1.CaptureID}

	// paste: 空はダメ、日本語は OK、restore_clipboard の指定も通る
	op := base
	op.Action = "paste"
	if err := a.inputOp(op); err == nil {
		t.Fatal("空 text の paste が通った")
	} else {
		wantCode(t, err, "bad_args")
	}
	op.Text = "ペイント桃子消したけど"
	if err := a.inputOp(op); err != nil {
		t.Fatal(err)
	}
	op.Text = "a\x00b"
	if err := a.inputOp(op); err == nil {
		wantCode(t, err, "bad_args")
	}
	restore := false
	op2 := base
	op2.Action = "paste"
	op2.Text = "hello"
	op2.RestoreClipboard = &restore
	if err := a.inputOp(op2); err != nil {
		t.Fatal(err)
	}

	// type_keys: ASCII は OK、空・日本語はダメ、delay_ms も通る
	op3 := base
	op3.Action = "type_keys"
	if err := a.inputOp(op3); err == nil {
		t.Fatal("空 text の type_keys が通った")
	} else {
		wantCode(t, err, "bad_args")
	}
	delay := 20
	op3.Text = "WASD 123!?"
	op3.DelayMs = &delay
	if err := a.inputOp(op3); err != nil {
		t.Fatal(err)
	}
	op3.Text = "日本語"
	if err := a.inputOp(op3); err == nil {
		t.Fatal("日本語の type_keys が通った")
	} else {
		wantCode(t, err, "bad_args")
	}

	// parseInputOp が delay_ms / restore_clipboard を読む
	args := map[string]any{
		"window_id": "101", "capture_id": cap1.CaptureID, "action": "type_keys",
		"text": "abc", "delay_ms": float64(30), "restore_clipboard": false,
	}
	parsed, err := parseInputOp(args)
	if err != nil {
		t.Fatal(err)
	}
	if parsed.DelayMs == nil || *parsed.DelayMs != 30 {
		t.Errorf("delay_ms = %v, want 30", parsed.DelayMs)
	}
	if parsed.RestoreClipboard == nil || *parsed.RestoreClipboard {
		t.Errorf("restore_clipboard = %v, want false", parsed.RestoreClipboard)
	}
	if parsed.Text != "abc" || parsed.Action != "type_keys" {
		t.Errorf("parsed = %+v", parsed)
	}
	// 指定が無ければ nil (既定は backend 側で 15ms / true)
	parsed2, _ := parseInputOp(map[string]any{"window_id": "101", "action": "paste", "text": "x"})
	if parsed2.DelayMs != nil || parsed2.RestoreClipboard != nil {
		t.Errorf("既定が nil でない: %+v", parsed2)
	}
}

// ---- v0.1.5: 状態判定と UI 文言 (ui_common.go) ----

func TestAgentStatusKey(t *testing.T) {
	a := newAgent(nil, &fakeBackend{}, nil)
	now := time.Date(2026, 12, 26, 18, 0, 0, 0, time.UTC)
	a.now = func() time.Time { return now }
	a.lastContact = now
	a.settings.OfflineStopSec = 30

	if key, label, _ := a.agentStatusKey(); key != statusKeyOnline || label != "稼働中（オンライン）" {
		t.Errorf("online: %s / %s", key, label)
	}
	// 一時停止中は通信があっても paused
	a.SetLocalStop(true)
	if key, label, _ := a.agentStatusKey(); key != statusKeyPaused || label != "一時停止中" {
		t.Errorf("paused: %s / %s", key, label)
	}
	a.SetLocalStop(false)
	a.setHubStopOnly(true)
	if key, _, _ := a.agentStatusKey(); key != statusKeyPaused {
		t.Errorf("hub stop: %s", key)
	}
	a.setHubStopOnly(false)
	// 30 秒を超えて通信が無いと offline (切断・再接続中)
	a.lastContact = now.Add(-31 * time.Second)
	if key, label, _ := a.agentStatusKey(); key != statusKeyOffline || label != "切断・再接続中" {
		t.Errorf("offline: %s / %s", key, label)
	}
	// ちょうど 30 秒はまだ online
	a.lastContact = now.Add(-30 * time.Second)
	if key, _, _ := a.agentStatusKey(); key != statusKeyOnline {
		t.Errorf("boundary: %s", key)
	}
}

func TestStatusAndPairTexts(t *testing.T) {
	if got := statusToggleLabel(true); got != "再開する" {
		t.Errorf("toggle(true) = %q", got)
	}
	if got := statusToggleLabel(false); got != "一時停止する" {
		t.Errorf("toggle(false) = %q", got)
	}
	if got := approveCommand("p_abc123", "ABCD-2345"); got != "shubctl snp approve p_abc123 ABCD-2345" {
		t.Errorf("approveCommand = %q", got)
	}
	if got := trayStateTip("稼働中（オンライン）"); got != "sMCPHub Agent — 稼働中（オンライン）" {
		t.Errorf("trayStateTip = %q", got)
	}
	if got := trayStateTip(""); got != "sMCPHub Agent" {
		t.Errorf("trayStateTip empty = %q", got)
	}
	if !strings.Contains(pairStatusWaiting(), "承認を待っています") {
		t.Errorf("pairStatusWaiting = %q", pairStatusWaiting())
	}
	if !strings.Contains(pairStatusApproved(), "接続しました") || !strings.Contains(pairStatusApproved(), "常駐") {
		t.Errorf("pairStatusApproved = %q", pairStatusApproved())
	}
	if !strings.Contains(pairStatusExpired(), "有効期限") {
		t.Errorf("pairStatusExpired = %q", pairStatusExpired())
	}
	if !strings.Contains(pairStatusFailed("boom"), "boom") || !strings.Contains(pairStatusFailed(""), "登録できませんでした") {
		t.Errorf("pairStatusFailed: %q / %q", pairStatusFailed("boom"), pairStatusFailed(""))
	}

	now := time.Date(2026, 12, 26, 18, 0, 10, 0, time.UTC)
	if got := formatContactTime(now.Add(-3*time.Second), now); got != "最終通信: 18:00:07 (3秒前)" {
		t.Errorf("formatContactTime 3s = %q", got)
	}
	if got := formatContactTime(now.Add(-2*time.Minute), now); got != "最終通信: 17:58:10 (2分前)" {
		t.Errorf("formatContactTime 2m = %q", got)
	}
	if got := formatContactTime(time.Time{}, now); got != "最終通信: —" {
		t.Errorf("formatContactTime zero = %q", got)
	}
	hub, pc, ver := statusInfoLines("https://hub.example.com", "VR-PC")
	if hub != "Hub の URL:  https://hub.example.com" || pc != "PC の名前:   VR-PC" || ver != "バージョン:  "+agentVersion {
		t.Errorf("statusInfoLines = %q / %q / %q", hub, pc, ver)
	}
	if agentVersion != "0.3.0-Suzume.6" {
		t.Errorf("agentVersion = %q, want 0.3.0-Suzume.6", agentVersion)
	}
}
