// 画面操作の共通ロジック。OS 固有の呼び出しは Backend(Windows実装は screen_windows.go)に任せる。
// capture_id の照合・stale_capture・obscured・secure_desktop・座標の範囲・キー名の解釈は
// ここで行い、Linux 上のテストでも同じ判断を通る。
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"strconv"
	"strings"
	"sync"
	"time"
	"unsafe"
)

type Rect struct {
	X      int `json:"x"`
	Y      int `json:"y"`
	Width  int `json:"width"`
	Height int `json:"height"`
}

type Window struct {
	WindowID   string `json:"window_id"`
	Title      string `json:"title"`
	Process    string `json:"process"`
	Rect       Rect   `json:"rect"`
	Foreground bool   `json:"foreground"`
	Minimized  bool   `json:"minimized"`
	Elevated   bool   `json:"elevated"`
	Monitor    int    `json:"monitor"`
	DPI        int    `json:"dpi"`
}

type Capture struct {
	CaptureID   string `json:"capture_id"`
	Rect        Rect   `json:"rect"`
	ImageBase64 string `json:"image_base64"`
	MimeType    string `json:"mime_type"`
	WindowTitle string `json:"window_title,omitempty"`
	App         string `json:"app,omitempty"`
	// Width/Height はエンコード後の実画像の寸法 (max_width で縮小した値)。Rect は元のウィンドウ矩形。
	Width  int `json:"width,omitempty"`
	Height int `json:"height,omitempty"`
	// CaptureMode は実際に使われた撮影方式 ("wgc" = Windows Graphics Capture / "gdi" = PrintWindow・BitBlt)。
	// 追加フィールドなので、知らないクライアントは無視してよい。
	CaptureMode string `json:"capture_mode,omitempty"`
	// CaptureFallbackReason は WGC を使えず GDI に落ちた理由 (短いコード。例: wgc_unsupported / wgc_timeout)。
	CaptureFallbackReason string `json:"capture_fallback_reason,omitempty"`
	// Raw は生の画像バイト列 (JSON には出さない)。ライブ撮影の raw 送信で使う。
	Raw []byte `json:"-"`
}

// imageDimensions は画像バイト列の幅・高さを返す。読めなければ 0, 0。
func imageDimensions(data []byte) (w, h int) {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return 0, 0
	}
	return cfg.Width, cfg.Height
}

// CaptureOpts は撮影の形式・画質・最大幅・撮影方式の指定 (#26, #75)。
type CaptureOpts struct {
	Format   string // "png" | "jpeg" (空なら PNG 優先、上限超過時のみ JPEG)
	Quality  int    // JPEG 品質 1..100 (0 なら既定)
	MaxWidth int    // 320..3840 (0 なら縮小しない)
	Mode     string // "wgc" | "gdi" (空は auto: WGC を試して駄目なら GDI)
}

// downscaleNRGBA は幅 maxWidth に収まるよう縦横比を保って縮小する (最近傍サンプリング)。
func downscaleNRGBA(src *image.NRGBA, maxWidth int) *image.NRGBA {
	sw, sh := src.Rect.Dx(), src.Rect.Dy()
	if maxWidth <= 0 || sw <= maxWidth || sh <= 0 {
		return src
	}
	dw := maxWidth
	dh := sh * dw / sw
	if dh < 1 {
		dh = 1
	}
	dst := image.NewNRGBA(image.Rect(0, 0, dw, dh))
	downscaleNRGBAInto(src, dst)
	return dst
}

// downscaleNRGBAInto writes the nearest-neighbour downscale of src into dst
// (dst's Rect defines the target size, e.g. a reused scratch buffer). 列の対応表
// を事前計算し、4 バイトを uint32 単位でコピーする (以前は 1 ピクセルずつ
// copy() を呼んでいた)。
func downscaleNRGBAInto(src, dst *image.NRGBA) {
	sw, sh := src.Rect.Dx(), src.Rect.Dy()
	dw, dh := dst.Rect.Dx(), dst.Rect.Dy()
	if sw <= 0 || sh <= 0 || dw <= 0 || dh <= 0 {
		return
	}
	var table [256]uint32
	var xmap []uint32
	if dw <= len(table) {
		xmap = table[:dw]
	} else {
		xmap = make([]uint32, dw)
	}
	for x := 0; x < dw; x++ {
		xmap[x] = uint32(x) * uint32(sw) / uint32(dw)
	}
	dStride, sStride := dst.Stride, src.Stride
	for y := 0; y < dh; y++ {
		sy := y * sh / dh
		srow := src.Pix[sy*sStride:]
		drow := dst.Pix[y*dStride:]
		for x := 0; x < dw; x++ {
			sx := int(xmap[x]) * 4
			*(*uint32)(unsafe.Pointer(&drow[x*4])) = *(*uint32)(unsafe.Pointer(&srow[sx]))
		}
	}
}

// staticEncodeCache は同じ撮影条件での直前フレームの画素とエンコード結果を覚えておく。
// 次のフレームの画素が 1 バイトも違わなければ (静止画面)、縮小も JPEG/PNG
// エンコードもやり直さず前回のエンコード結果をそのまま返す。
type staticEncodeCache struct {
	mu     sync.Mutex
	key    string
	pixels []byte
	w, h   int
	image  []byte
	mime   string
	hits   int64
	misses int64
}

// get returns the cached encoded image when the pixels are identical to the
// previous frame for the same key.
func (c *staticEncodeCache) get(key string, pixels []byte, w, h int) (image []byte, mime string, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.key == key && c.w == w && c.h == h && len(c.pixels) == len(pixels) && bytes.Equal(c.pixels, pixels) {
		c.hits++
		return c.image, c.mime, true
	}
	c.misses++
	return nil, "", false
}

// put remembers the pixels and encoded image of the latest frame.
func (c *staticEncodeCache) put(key string, pixels []byte, w, h int, image []byte, mime string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.pixels) != len(pixels) {
		c.pixels = make([]byte, len(pixels))
	}
	copy(c.pixels, pixels)
	c.key, c.w, c.h = key, w, h
	c.image = image
	c.mime = mime
}

// stats returns hit/miss counters (tests and diagnostics).
func (c *staticEncodeCache) stats() (hits, misses int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.hits, c.misses
}

// normalizeCaptureOpts は要求の format / quality / max_width を検証して正規化する。
// 撮影方式は指定なし (auto) になる。
func normalizeCaptureOpts(format string, quality, maxWidth int) (CaptureOpts, error) {
	return normalizeCaptureOptsMode(format, quality, maxWidth, "")
}

// normalizeCaptureOptsMode は capture_mode (auto / wgc / gdi) も含めて正規化する。
// 空文字と "auto" は「指定なし (auto)」として Mode="" になる。
func normalizeCaptureOptsMode(format string, quality, maxWidth int, mode string) (CaptureOpts, error) {
	f := strings.ToLower(strings.TrimSpace(format))
	if f == "jpg" {
		f = "jpeg"
	}
	if f != "" && f != "png" && f != "jpeg" {
		return CaptureOpts{}, jobErr("bad_args", "format は png または jpeg にしてください")
	}
	if quality < 0 || quality > 100 {
		return CaptureOpts{}, jobErr("bad_args", "quality は 1..100 にしてください")
	}
	if maxWidth != 0 && (maxWidth < 320 || maxWidth > 3840) {
		return CaptureOpts{}, jobErr("bad_args", "max_width は 320..3840 にしてください")
	}
	m, err := normalizeCaptureMode(mode)
	if err != nil {
		return CaptureOpts{}, err
	}
	// quality 未指定 (0) のときの既定は Hub が settings から決めて引数で渡す
	return CaptureOpts{Format: f, Quality: quality, MaxWidth: maxWidth, Mode: m}, nil
}

type Point struct {
	X int `json:"x"`
	Y int `json:"y"`
}

type InputOp struct {
	WindowID  string
	CaptureID string
	Action    string
	Button    string
	At        *Point
	To        *Point
	DeltaX    int
	DeltaY    int
	Keys      []string
	Text      string
	// type_keys: 文字どうしの待ち時間 (ms)。nil なら既定 15ms (0..200 に丸める)。
	DelayMs *int
	// paste: 貼り付け後に元のクリップボードの文字列へ戻すか。nil なら true。
	RestoreClipboard *bool
}

type WindowStateOp struct {
	WindowID      string
	Action        string
	X, Y          *int
	Width, Height *int
}

type CommandReq struct {
	Command  string
	Cwd      string
	Elevated bool
}

// Backend は OS ごとに実装する。
type Backend interface {
	Windows() ([]Window, error)
	// WindowRect は今の見た目の矩形。ウィンドウが無ければ false。
	WindowRect(windowID string) (Rect, bool)
	WindowMeta(windowID string) (title, app string)
	// Capture は撮る。最小化中は戻してから。既定は PNG (大きければJPEG)、opts で形式・画質・最大幅・撮影方式を指定する。
	// 実際に使われた撮影方式 (WGC / GDI) とフォールバック理由は CaptureFrame で返す。
	Capture(windowID string, maxBytes int64, opts CaptureOpts) (CaptureFrame, error)
	Input(op InputOp, rect Rect) error
	WindowState(op WindowStateOp) error
	// Obscured は画面上の点がそのウィンドウ(または子)で覆われているか。
	Obscured(windowID string, screen Point) bool
	SecureDesktop() bool
	Command(ctx context.Context, req CommandReq, emit func(stream string, data []byte)) (exitCode int, err error)
}

// ---- capture_id ----

// windowMetaTTL is how long window title/app lookups are cached. Live captures
// read the metadata for every frame; opening the target process token per
// frame is wasted work when the title rarely changes.
const windowMetaTTL = 2 * time.Second

// windowMetaCached returns the window title/app name of windowID, cached for a
// short TTL (a.now() is the agent clock so tests can advance it).
func (a *Agent) windowMetaCached(windowID string) (title, app string) {
	now := a.now()
	a.metaMu.Lock()
	ttl := a.metaTTL
	if ttl <= 0 {
		ttl = windowMetaTTL
	}
	if e, ok := a.metaCache[windowID]; ok && now.Sub(e.at) < ttl {
		a.metaMu.Unlock()
		return e.title, e.app
	}
	a.metaMu.Unlock()
	title, app = a.backend.WindowMeta(windowID)
	a.metaMu.Lock()
	if a.metaCache == nil || len(a.metaCache) > 256 {
		a.metaCache = map[string]windowMetaEntry{}
	}
	a.metaCache[windowID] = windowMetaEntry{title: title, app: app, at: now}
	a.metaMu.Unlock()
	return title, app
}

type captureEntry struct {
	windowID string
	rect     Rect
	at       time.Time
}

type captureRegistry struct {
	mu    sync.Mutex
	m     map[string]captureEntry
	order []string // 挿入順 (古い順)。先頭から時間順に追い出す
	now   func() time.Time
	life  time.Duration
}

// captureRegistryMax は登録しておく capture_id の最大件数。
const captureRegistryMax = 512

func newCaptureRegistry() *captureRegistry {
	return &captureRegistry{m: map[string]captureEntry{}, now: time.Now, life: 10 * time.Minute}
}

// add records one capture and returns its capture_id. 以前は追加のたびに全マップを
// 走査して 512 件を超えると任意の 1 件を消していた (ライブ閲覧中に直近の
// capture_id が消え、入力操作が stale_capture になる副作用があった)。
// 挿入順のキュー (order) の先頭から、期限切れ・上限超過分だけを時間順に落とす。
func (c *captureRegistry) add(windowID string, rect Rect) string {
	b := make([]byte, 12)
	rand.Read(b)
	id := base64.RawURLEncoding.EncodeToString(b)
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	for len(c.order) > 0 {
		k := c.order[0]
		e, ok := c.m[k]
		if ok && now.Sub(e.at) <= c.life && len(c.m) < captureRegistryMax {
			break
		}
		delete(c.m, k)
		c.order = c.order[1:]
	}
	// 期限切れで削除済みのキーが order に残っていても上のループで消える。
	c.m[id] = captureEntry{windowID: windowID, rect: rect, at: now}
	c.order = append(c.order, id)
	return id
}

func (c *captureRegistry) check(windowID, id string) (Rect, *jobError) {
	c.mu.Lock()
	e, ok := c.m[id]
	c.mu.Unlock()
	if !ok || e.windowID != windowID || c.now().Sub(e.at) > c.life {
		return Rect{}, jobErr("stale_capture", "capture_id が無効です。撮影し直してください")
	}
	return e.rect, nil
}

// checkSNP is check() with the SNP v0.2 capture_id TTL (maximum 300 seconds).
func (c *captureRegistry) checkSNP(windowID, id string) (Rect, *jobError) {
	c.mu.Lock()
	e, ok := c.m[id]
	c.mu.Unlock()
	if !ok || e.windowID != windowID || c.now().Sub(e.at) > 300*time.Second {
		return Rect{}, jobErr("stale_capture", "capture_id が無効です。撮影し直してください")
	}
	return e.rect, nil
}

func inRect(r Rect, p Point) bool {
	return p.X >= 0 && p.Y >= 0 && p.X < r.Width && p.Y < r.Height
}

// ---- キー名の表(Windows の仮想キーコード。名前の解釈は共通) ----

var namedKeys = map[string]uint16{
	"ctrl": 0x11, "control": 0x11, "alt": 0x12, "menu": 0x12, "shift": 0x10, "win": 0x5B, "lwin": 0x5B, "meta": 0x5B,
	"enter": 0x0D, "return": 0x0D, "esc": 0x1B, "escape": 0x1B, "tab": 0x09, "space": 0x20,
	"backspace": 0x08, "bs": 0x08, "delete": 0x2E, "del": 0x2E, "insert": 0x2D, "ins": 0x2D,
	"home": 0x24, "end": 0x23, "pageup": 0x21, "pgup": 0x21, "pagedown": 0x22, "pgdn": 0x22,
	"up": 0x26, "arrowup": 0x26, "down": 0x28, "arrowdown": 0x28, "left": 0x25, "arrowleft": 0x25, "right": 0x27, "arrowright": 0x27,
	"printscreen": 0x2C, "prtsc": 0x2C, "capslock": 0x14, "numlock": 0x90, "scrolllock": 0x91, "pause": 0x13,
	"numpad0": 0x60, "numpad1": 0x61, "numpad2": 0x62, "numpad3": 0x63, "numpad4": 0x64,
	"numpad5": 0x65, "numpad6": 0x66, "numpad7": 0x67, "numpad8": 0x68, "numpad9": 0x69,
	"numpad*": 0x6A, "numpad+": 0x6B, "numpad-": 0x6D, "numpad.": 0x6E, "numpad/": 0x6F,
	"-": 0xBD, "=": 0xBB, "[": 0xDB, "]": 0xDD, `\`: 0xDC, ";": 0xBA, "'": 0xDE, ",": 0xBC, ".": 0xBE, "/": 0xBF, "`": 0xC0,
	"minus": 0xBD, "plus": 0xBB, "comma": 0xBC, "period": 0xBE, "slash": 0xBF,
	// SNP canonical key names + documented aliases (operations.json $defs/key_name)
	"super": 0x5B, "cmd": 0x5B, "command": 0x5B,
	"apps": 0x5D, "page_up": 0x21, "page_down": 0x22, "equal": 0xBB, "backslash": 0xDC,
	"semicolon": 0xBA, "quote": 0xDE, "bracket_left": 0xDB, "bracket_right": 0xDD, "backquote": 0xC0,
	"numpad_add": 0x6B, "numpad_subtract": 0x6D, "numpad_multiply": 0x6A, "numpad_divide": 0x6F,
	"numpad_decimal": 0x6E, "numpad_enter": 0x0D,
}

func resolveKey(name string) (uint16, bool) {
	n := strings.ToLower(strings.TrimSpace(name))
	if v, ok := namedKeys[n]; ok {
		return v, true
	}
	if len(n) == 1 {
		c := n[0]
		if c >= 'a' && c <= 'z' {
			return uint16(c - 'a' + 'A'), true
		}
		if c >= '0' && c <= '9' {
			return uint16(c), true
		}
	}
	if len(n) >= 2 && n[0] == 'f' {
		ok := true
		num := 0
		for _, c := range n[1:] {
			if c < '0' || c > '9' {
				ok = false
				break
			}
			num = num*10 + int(c-'0')
		}
		if ok && num >= 1 && num <= 24 {
			return uint16(0x70 + num - 1), true
		}
	}
	return 0, false
}

// parseKeys は ["ctrl","shift"] や ["ctrl+c"] を押す順の仮想キーコード列にする。
func parseKeys(keys []string) ([]uint16, error) {
	if len(keys) == 0 || len(keys) > 8 {
		return nil, jobErr("bad_args", "keys は1〜8個にしてください")
	}
	var out []uint16
	for _, k := range keys {
		for _, part := range strings.Split(k, "+") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			v, ok := resolveKey(part)
			if !ok {
				return nil, jobErr("bad_args", "知らないキー名です: "+part)
			}
			out = append(out, v)
		}
	}
	if len(out) == 0 || len(out) > 16 {
		return nil, jobErr("bad_args", "keys が不正です")
	}
	return out, nil
}

// ---- Agent 側の画面操作(共通の判断) ----

func (a *Agent) screenGate() *jobError {
	if a.isStopped() {
		return jobErr("stopped", "PC側で停止中です")
	}
	if !a.online() {
		return jobErr("offline", "Hubと一定時間つながらないため画面操作を止めています")
	}
	return nil
}

func (a *Agent) windowsList() ([]Window, error) {
	if e := a.screenGate(); e != nil {
		return nil, e
	}
	return a.backend.Windows()
}

// parseScreenTarget は window_id が「画面全体」の撮影指定かどうかを返す。
//
//	"screen"      … 主モニタ
//	"screen:all"  … 全モニタをあわせた仮想デスクトップ
//	"monitor:<n>" … n 番目のモニタ (0 から。範囲内かどうかは OS 側のバックエンドが確かめる)
//
// 画面全体の指定なら special=true。monitor: の後ろが番号でなければ je に bad_args を入れる。
func parseScreenTarget(windowID string) (kind string, index int, special bool, je *jobError) {
	switch windowID {
	case "screen":
		return "screen", 0, true, nil
	case "screen:all":
		return "all", 0, true, nil
	}
	if rest, ok := strings.CutPrefix(windowID, "monitor:"); ok {
		if rest == "" || len(rest) > 3 {
			return "", 0, true, jobErr("bad_args", "monitor: のあとは 0 以上のモニタ番号にしてください")
		}
		for _, c := range rest {
			if c < '0' || c > '9' {
				return "", 0, true, jobErr("bad_args", "monitor: のあとは 0 以上のモニタ番号にしてください")
			}
		}
		n, err := strconv.Atoi(rest)
		if err != nil || n < 0 {
			return "", 0, true, jobErr("bad_args", "monitor: のあとは 0 以上のモニタ番号にしてください")
		}
		return "monitor", n, true, nil
	}
	return "", 0, false, nil
}

// hitMeansObscured は、点を含む一番上の見えるウィンドウ (hitRoot。見つからなければ found=false) が
// 対象を覆っているかどうかを返す。対象と同じトップレベルウィンドウなら覆われていない。
func hitMeansObscured(targetRoot, hitRoot uintptr, found bool) bool {
	if !found || hitRoot == 0 {
		return true // 何も見えていないなら操作しない (安全側)
	}
	return hitRoot != targetRoot
}

func (a *Agent) screenshot(windowID string) (*Capture, error) {
	return a.screenshotWithOpts(windowID, CaptureOpts{})
}

func (a *Agent) screenshotWithOpts(windowID string, opts CaptureOpts) (*Capture, error) {
	if e := a.screenGate(); e != nil {
		return nil, e
	}
	// 画面全体の撮影でも、UAC確認画面・ロック画面では絶対に撮らない
	if a.backend.SecureDesktop() {
		return nil, jobErr("secure_desktop", "UAC確認画面またはロック画面では操作しません")
	}
	if windowID == "" || len(windowID) > 128 {
		return nil, jobErr("bad_args", "window_id が必要です")
	}
	if _, _, special, je := parseScreenTarget(windowID); special && je != nil {
		return nil, je
	}
	max := a.maxScreenshotBytes()
	frame, err := a.backend.Capture(windowID, max, opts)
	if err != nil {
		return nil, asJobError(err)
	}
	img, mime, rect := frame.Image, frame.MimeType, frame.Rect
	if int64(len(img)) > max {
		return nil, jobErr("too_large", "撮影画像が大きすぎます")
	}
	id := a.captures.add(windowID, rect)
	var title, app string
	if _, _, special, _ := parseScreenTarget(windowID); !special {
		title, app = a.windowMetaCached(windowID)
	}
	c := &Capture{CaptureID: id, Rect: rect, ImageBase64: base64.StdEncoding.EncodeToString(img), MimeType: mime, WindowTitle: title, App: app,
		CaptureMode: frame.Mode, CaptureFallbackReason: frame.FallbackReason, Raw: img}
	if frame.Width > 0 && frame.Height > 0 {
		c.Width, c.Height = frame.Width, frame.Height
	} else if fw, fh := imageDimensions(img); fw > 0 && fh > 0 {
		c.Width, c.Height = fw, fh
	} else {
		c.Width, c.Height = rect.Width, rect.Height
	}
	return c, nil
}

func (a *Agent) inputOp(op InputOp) error {
	if e := a.screenGate(); e != nil {
		return e
	}
	if a.backend.SecureDesktop() {
		return jobErr("secure_desktop", "UAC確認画面またはロック画面では操作しません")
	}
	if op.WindowID == "" || op.CaptureID == "" {
		return jobErr("bad_args", "window_id と capture_id が必要です")
	}
	// 画面全体 (screen / screen:all / monitor:n) の撮影は入力に使わない (対象ウィンドウと座標の対応が取れないため)
	if _, _, special, _ := parseScreenTarget(op.WindowID); special {
		return jobErr("bad_args", "画面全体の撮影は入力に使えません。操作するウィンドウの window_id を指定してください")
	}
	rect, je := a.captures.check(op.WindowID, op.CaptureID)
	if je != nil {
		return je
	}
	cur, ok := a.backend.WindowRect(op.WindowID)
	if !ok {
		return jobErr("stale_capture", "ウィンドウがもうありません")
	}
	if cur != rect {
		return jobErr("stale_capture", "撮影後にウィンドウが移動・リサイズされました")
	}
	if op.Button == "" {
		op.Button = "left"
	}
	if op.Button != "left" && op.Button != "right" && op.Button != "middle" {
		return jobErr("bad_args", "button が不正です")
	}
	obscuredAt := func(p Point) bool {
		return a.backend.Obscured(op.WindowID, Point{X: rect.X + p.X, Y: rect.Y + p.Y})
	}
	switch op.Action {
	case "move", "click", "double_click":
		if op.At == nil || !inRect(rect, *op.At) {
			return jobErr("bad_args", "at がウィンドウの範囲外です")
		}
		if obscuredAt(*op.At) {
			return jobErr("obscured", "別のウィンドウが重なっています")
		}
	case "drag":
		if op.At == nil || op.To == nil || !inRect(rect, *op.At) || !inRect(rect, *op.To) {
			return jobErr("bad_args", "at と to がウィンドウの範囲外です")
		}
		if obscuredAt(*op.At) || obscuredAt(*op.To) {
			return jobErr("obscured", "別のウィンドウが重なっています")
		}
	case "scroll":
		if op.DeltaX == 0 && op.DeltaY == 0 {
			return jobErr("bad_args", "delta_x か delta_y が必要です")
		}
		if op.DeltaX < -100 || op.DeltaX > 100 || op.DeltaY < -100 || op.DeltaY > 100 {
			return jobErr("bad_args", "スクロール量が大きすぎます")
		}
		if op.At != nil {
			if !inRect(rect, *op.At) {
				return jobErr("bad_args", "at がウィンドウの範囲外です")
			}
			if obscuredAt(*op.At) {
				return jobErr("obscured", "別のウィンドウが重なっています")
			}
		}
	case "keys":
		if _, err := parseKeys(op.Keys); err != nil {
			return err
		}
	case "text":
		if op.Text == "" || len(op.Text) > 4096 {
			return jobErr("bad_args", "text が空か長すぎます")
		}
	case "paste":
		// クリップボード経由の貼り付け (MS-IME や Electron で分割されない)
		if e := validatePasteText(op.Text); e != nil {
			return e
		}
	case "type_keys":
		// ASCII 文字を仮想キーで 1 文字ずつ送る (JS ゲームやローカル操作向け)
		if e := validateTypeKeysText(op.Text); e != nil {
			return e
		}
	default:
		return jobErr("bad_args", "知らない action です")
	}
	err := a.backend.Input(op, rect)
	if err != nil {
		return asJobError(err)
	}
	return nil
}

func (a *Agent) windowStateOp(op WindowStateOp) error {
	if e := a.screenGate(); e != nil {
		return e
	}
	if a.backend.SecureDesktop() {
		return jobErr("secure_desktop", "UAC確認画面またはロック画面では操作しません")
	}
	if op.WindowID == "" {
		return jobErr("bad_args", "window_id が必要です")
	}
	switch op.Action {
	case "focus", "minimize", "maximize", "restore", "close":
	case "move":
		if op.X == nil || op.Y == nil {
			return jobErr("bad_args", "move には x と y が必要です")
		}
	case "resize":
		if op.Width == nil || op.Height == nil || *op.Width <= 0 || *op.Height <= 0 || *op.Width > 32768 || *op.Height > 32768 {
			return jobErr("bad_args", "resize には正しい width と height が必要です")
		}
	default:
		return jobErr("bad_args", "知らない action です")
	}
	if err := a.backend.WindowState(op); err != nil {
		return asJobError(err)
	}
	return nil
}
