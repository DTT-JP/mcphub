// 撮影バックエンド (WGC / 従来 GDI) の選択・フォールバック・メタデータの判断。
// OS に依存しないので Linux 上のテストでも同じ判断を通る。
// Windows 実装 (Windows Graphics Capture 本体) は wgc_windows.go にある。
package main

import (
	"errors"
	"log"
	"os"
	"strings"
	"sync"
	"time"
)

const (
	// captureModeAuto は WGC を試して、使えなければ従来の GDI 経路に落ちる既定の方式。
	captureModeAuto = "auto"
	// captureModeWGC は Windows Graphics Capture を優先する指定。
	captureModeWGC = "wgc"
	// captureModeGDI は従来の PrintWindow / BitBlt を使う指定。
	captureModeGDI = "gdi"

	// captureModeEnvVar はエージェント常駐プロセス全体で撮影方式を固定する環境変数。
	// 値は auto / wgc / gdi。知らない値は無視して auto 扱い。
	captureModeEnvVar = "SAGENT_CAPTURE_MODE"

	// 撮影対象の種類 (capturePlan.TargetKind)。
	captureTargetWindow  = "window"
	captureTargetMonitor = "monitor"
	captureTargetAll     = "all" // 全モニタをあわせた仮想デスクトップ (WGC では1項目にできない)
)

// WGC を試せなかった / 失敗して GDI に落ちた理由 (capture_fallback_reason に出る短いコード)。
const (
	wgcReasonUnsupported   = "wgc_unsupported"               // OS が未対応・IsSupported=false・API なし
	wgcReasonMultiMonitor  = "wgc_multi_monitor_unsupported" // screen:all は WGC の1項目にできない
	wgcReasonInitFailed    = "wgc_init_failed"               // WinRT/D3D11 の初期化に失敗
	wgcReasonDenied        = "wgc_denied"                    // アクセス拒否 (E_ACCESSDENIED)
	wgcReasonTimeout       = "wgc_timeout"                   // 最初のフレームが時間内に届かない
	wgcReasonCaptureFailed = "wgc_capture_failed"            // セッション作成・開始の失敗
	wgcReasonFrameInvalid  = "wgc_frame_invalid"             // フレームの画素を取り出せない
	wgcReasonBackoff       = "wgc_backoff"                   // 連続失敗後のクールダウン中
	wgcReasonFailed        = "wgc_failed"                    // 上記以外
)

// CaptureFrame は Backend.Capture の戻り値。画像・MIME・元のウィンドウ矩形に加えて、
// 実際に使われた撮影方式 (Mode: "wgc" | "gdi") と、WGC から GDI に落ちた理由を返す。
type CaptureFrame struct {
	Image    []byte
	MimeType string
	Rect     Rect
	// Width/Height はエンコード後の実画像寸法 (max_width で縮小した値)。
	// 0 のときは未設定 (呼び出し側が DecodeConfig で補う)。
	Width          int
	Height         int
	Mode           string
	FallbackReason string
}

// wgcAttemptError は WGC の試行をあきらめた理由付きのエラー。
type wgcAttemptError struct {
	Reason string
	Err    error
}

func (e *wgcAttemptError) Error() string {
	if e.Err == nil {
		return e.Reason
	}
	return e.Reason + ": " + e.Err.Error()
}

func (e *wgcAttemptError) Unwrap() error { return e.Err }

func wgcFail(reason string, err error) error { return &wgcAttemptError{Reason: reason, Err: err} }

// wgcErrorReason は WGC のエラーから capture_fallback_reason 用の短いコードを取り出す。
func wgcErrorReason(err error) string {
	var we *wgcAttemptError
	if errors.As(err, &we) && we.Reason != "" {
		return we.Reason
	}
	return wgcReasonFailed
}

// normalizeCaptureMode は capture_mode 引数 / 環境変数の値を正規化する。
// 空文字と "auto" は「指定なし (auto)」として空のまま返す。
func normalizeCaptureMode(mode string) (string, error) {
	m := strings.ToLower(strings.TrimSpace(mode))
	switch m {
	case "", captureModeAuto:
		return "", nil
	case captureModeWGC, captureModeGDI:
		return m, nil
	}
	return "", jobErr("bad_args", "capture_mode は auto / wgc / gdi にしてください")
}

// captureModeFromEnv は環境変数 SAGENT_CAPTURE_MODE を読む。
// 知らない値は無視して「指定なし」にする (エージェントの起動を止めない)。
func captureModeFromEnv() string {
	m, err := normalizeCaptureMode(os.Getenv(captureModeEnvVar))
	if err != nil {
		return ""
	}
	return m
}

// effectiveCaptureMode はジョブ引数と環境変数から実際に使う撮影方式を決める。
// 優先順位: ジョブ引数 (wgc/gdi) > 環境変数 (wgc/gdi) > auto。
func effectiveCaptureMode(argMode, envMode string) string {
	if argMode == captureModeWGC || argMode == captureModeGDI {
		return argMode
	}
	if envMode == captureModeWGC || envMode == captureModeGDI {
		return envMode
	}
	return captureModeAuto
}

// capturePlan は 1 回の撮影で WGC を試すかどうかの判断材料。
type capturePlan struct {
	RequestedMode string      // effectiveCaptureMode の結果: auto | wgc | gdi
	TargetKind    string      // window | monitor | all
	Supported     bool        // GraphicsCaptureSession.IsSupported の結果
	Breaker       *wgcBreaker // nil なら休止なし
}

// tryWGC は WGC を試すか (true) と、試さない場合の理由コードを返す。
// 明示的に gdi が指定されているときは「フォールバック」ではないので理由は空。
func (p capturePlan) tryWGC() (bool, string) {
	if p.RequestedMode == captureModeGDI {
		return false, ""
	}
	if p.TargetKind == captureTargetAll {
		return false, wgcReasonMultiMonitor
	}
	if !p.Supported {
		return false, wgcReasonUnsupported
	}
	if p.Breaker != nil && !p.Breaker.allow() {
		return false, wgcReasonBackoff
	}
	return true, ""
}

// wgcFallbackLogged は同じ理由のログを1回だけ出すためのもの。
var wgcFallbackLogged sync.Map

func logWGCFallback(reason string, err error) {
	if _, loaded := wgcFallbackLogged.LoadOrStore(reason, true); !loaded {
		log.Printf("WGC 撮影を使えず GDI にフォールバックします: %s (%v)", reason, err)
	}
}

// runCapture は plan に従って WGC (wgcFn) を試し、失敗・タイムアウト・不支持のときは
// 従来の GDI 経路 (gdiFn) に自動でフォールバックする。
// 戻り値の CaptureFrame.Mode / FallbackReason でどちらを使ったかを呼び出し元に返す。
func runCapture(plan capturePlan, wgcFn, gdiFn func() (CaptureFrame, error)) (CaptureFrame, error) {
	try, skipReason := plan.tryWGC()
	if try {
		frame, err := wgcFn()
		if err == nil {
			if plan.Breaker != nil {
				plan.Breaker.success()
			}
			frame.Mode = captureModeWGC
			frame.FallbackReason = ""
			return frame, nil
		}
		reason := wgcErrorReason(err)
		if plan.Breaker != nil {
			plan.Breaker.failure()
		}
		logWGCFallback(reason, err)
		frame, gerr := gdiFn()
		if gerr != nil {
			return CaptureFrame{}, gerr
		}
		frame.Mode = captureModeGDI
		frame.FallbackReason = reason
		return frame, nil
	}
	frame, err := gdiFn()
	if err != nil {
		return CaptureFrame{}, err
	}
	frame.Mode = captureModeGDI
	frame.FallbackReason = skipReason
	return frame, nil
}

// wgcBreaker は WGC の連続失敗が続いたときに一定時間 WGC を休ませる簡易サーキットブレーカー。
// ライブ撮影で WGC がタイムアウトし続けたとき、毎回タイムアウトを待たずに GDI へ落とすため。
type wgcBreaker struct {
	mu        sync.Mutex
	now       func() time.Time
	threshold int
	cooldown  time.Duration
	fails     int
	openUntil time.Time
}

func newWGCBreaker(threshold int, cooldown time.Duration, now func() time.Time) *wgcBreaker {
	if threshold <= 0 {
		threshold = 3
	}
	if now == nil {
		now = time.Now
	}
	return &wgcBreaker{now: now, threshold: threshold, cooldown: cooldown}
}

// allow は今 WGC を試してよいかを返す。クールダウン中だけ false。
func (b *wgcBreaker) allow() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.openUntil.IsZero() {
		return true
	}
	return !b.now().Before(b.openUntil)
}

// success は連続失敗をリセットする。
func (b *wgcBreaker) success() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.fails = 0
	b.openUntil = time.Time{}
}

// failure は失敗を数え、しきい値に達したらクールダウンを開始する。
func (b *wgcBreaker) failure() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.fails++
	if b.fails >= b.threshold {
		b.openUntil = b.now().Add(b.cooldown)
	}
}
