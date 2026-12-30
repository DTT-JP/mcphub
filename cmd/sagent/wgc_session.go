// WGC (Windows Graphics Capture) のキャプチャセッションをターゲット (HWND /
// HMONITOR) 単位で保持・再利用するためのプラットフォーム非依存な部分。
//
// Windows 実装 (wgc_windows.go) は 1 セッションにつき 1 本の OS スレッド
// (runtime.LockOSThread) を立て、そのスレッド上で
//
//	D3D11 デバイス → Direct3D11CaptureFramePool → GraphicsCaptureSession
//
// を作成・維持してフレームを読み出す。スレッド非依存の状態遷移 (再利用・
// ターゲット切替・アイドル解放・エラー時の破棄・クローズ順) はここに置き、
// Linux のテストでも同じ判断を通せるようにしている。
package main

import (
	"strconv"
	"sync"
	"time"
)

// wgcSessionIdleTimeout is how long a cached WGC capture session stays alive
// after its last frame. セッションを開いたままにすると D3D11 デバイスと
// (Windows 11 の) キャプチャの黄色い枠が残り続けるため、使い終わってから
// この時間で自動的に閉じる。
var wgcSessionIdleTimeout = 10 * time.Second

// wgcTargetKind は撮影対象の種類 (ウィンドウ or モニタ)。
type wgcTargetKind int

const (
	wgcTargetWindow wgcTargetKind = iota
	wgcTargetMonitor
)

// wgcSessionKey builds the cache key for one capture target.
func wgcSessionKey(target wgcTargetKind, handle uintptr) string {
	prefix := "w:"
	if target == wgcTargetMonitor {
		prefix = "m:"
	}
	return prefix + strconv.FormatUint(uint64(handle), 16)
}

// wgcParseSessionKey splits a key built by wgcSessionKey.
func wgcParseSessionKey(key string) (wgcTargetKind, uintptr, bool) {
	if len(key) < 3 || key[1] != ':' {
		return 0, 0, false
	}
	var target wgcTargetKind
	switch key[0] {
	case 'w':
		target = wgcTargetWindow
	case 'm':
		target = wgcTargetMonitor
	default:
		return 0, 0, false
	}
	v, err := strconv.ParseUint(key[2:], 16, 64)
	if err != nil || v == 0 {
		return 0, 0, false
	}
	return target, uintptr(v), true
}

// wgcSessionResource is the OS-side resource bundle of one cached WGC session.
// Close must run IClosable::Close then Release in reverse creation order
// (session → pool → device → item) and must be safe to call more than once.
type wgcSessionResource interface {
	Close()
}

// wgcSessionEntry is one cached session inside wgcSessionCache.
type wgcSessionEntry struct {
	Key      string
	Res      wgcSessionResource
	Gen      uint64
	OpenedAt time.Time
	LastUsed time.Time
}

// wgcSessionCache keeps at most one WGC capture session open.
//
// 状態遷移:
//   - Acquire(同じキー): 開いているセッションをそのまま再利用 (LastUsed 更新)
//   - Acquire(別のキー): 古いセッションを閉じてから新しいセッションを開く (ターゲット切替・設定変更)
//   - Acquire(同じキーだがアイドル超過): 古いセッションを閉じて開き直す
//   - Invalidate(gen): エラーで壊れたセッションを閉じて捨てる
//   - Forget(gen): セッション自身が (アイドルタイマーで) 閉じたあとキャッシュから外す
//   - SweepIdle(): アイドル超過のセッションを閉じる (バックストップ)
//   - CloseAll(): 全部閉じる
type wgcSessionCache struct {
	opMu sync.Mutex // Acquire と CloseAll を直列化する
	mu   sync.Mutex
	now  func() time.Time
	idle time.Duration
	open func(key string) (wgcSessionResource, error)

	entry   *wgcSessionEntry
	nextGen uint64

	opens      int
	reuses     int
	evictions  int
	errorClose int
	idleCloses int
	selfCloses int
	closes     int
}

func newWGCSessionCache(now func() time.Time, idle time.Duration, open func(key string) (wgcSessionResource, error)) *wgcSessionCache {
	if now == nil {
		now = time.Now
	}
	if idle <= 0 {
		idle = wgcSessionIdleTimeout
	}
	return &wgcSessionCache{now: now, idle: idle, open: open}
}

// Acquire returns the cached session for key, reusing it when it is the same
// target and still fresh; otherwise the previous session is closed first and a
// new one is opened.
func (c *wgcSessionCache) Acquire(key string) (gen uint64, res wgcSessionResource, err error) {
	c.opMu.Lock()
	defer c.opMu.Unlock()
	now := c.now()
	c.mu.Lock()
	old := c.entry
	if old != nil {
		if old.Key == key && now.Sub(old.LastUsed) < c.idle {
			old.LastUsed = now
			c.reuses++
			gen, res = old.Gen, old.Res
			c.mu.Unlock()
			return gen, res, nil
		}
		c.entry = nil
		if old.Key == key {
			c.idleCloses++
		} else {
			c.evictions++
		}
	}
	c.mu.Unlock()
	if old != nil {
		old.Res.Close()
		c.mu.Lock()
		c.closes++
		c.mu.Unlock()
	}
	r, oerr := c.open(key)
	if oerr != nil {
		return 0, nil, oerr
	}
	c.mu.Lock()
	c.nextGen++
	gen = c.nextGen
	c.entry = &wgcSessionEntry{Key: key, Res: r, Gen: gen, OpenedAt: now, LastUsed: now}
	c.opens++
	c.mu.Unlock()
	return gen, r, nil
}

// Touch marks the session gen as used now (after a successful frame).
func (c *wgcSessionCache) Touch(gen uint64) {
	c.mu.Lock()
	if c.entry != nil && c.entry.Gen == gen {
		c.entry.LastUsed = c.now()
	}
	c.mu.Unlock()
}

// Invalidate drops and closes the session gen after a capture error so the
// next capture starts from a fresh session (or falls back to GDI).
func (c *wgcSessionCache) Invalidate(gen uint64) {
	c.mu.Lock()
	e := c.entry
	if e == nil || e.Gen != gen {
		c.mu.Unlock()
		return
	}
	c.entry = nil
	c.errorClose++
	c.closes++
	c.mu.Unlock()
	e.Res.Close()
}

// Forget drops the session gen that already closed itself (the worker's idle
// timer) without closing it again.
func (c *wgcSessionCache) Forget(gen uint64) {
	c.mu.Lock()
	if c.entry != nil && c.entry.Gen == gen {
		c.entry = nil
		c.selfCloses++
	}
	c.mu.Unlock()
}

// SweepIdle closes the session when it has been idle for at least the idle
// timeout. Returns true when a session was closed.
func (c *wgcSessionCache) SweepIdle() bool {
	c.mu.Lock()
	e := c.entry
	if e == nil || c.now().Sub(e.LastUsed) < c.idle {
		c.mu.Unlock()
		return false
	}
	c.entry = nil
	c.idleCloses++
	c.closes++
	c.mu.Unlock()
	e.Res.Close()
	return true
}

// CloseAll closes and drops any cached session.
func (c *wgcSessionCache) CloseAll() {
	c.opMu.Lock()
	defer c.opMu.Unlock()
	c.mu.Lock()
	e := c.entry
	c.entry = nil
	if e != nil {
		c.closes++
	}
	c.mu.Unlock()
	if e != nil {
		e.Res.Close()
	}
}

// Current reports the cached session key/gen, if any (for tests and status).
func (c *wgcSessionCache) Current() (key string, gen uint64, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entry == nil {
		return "", 0, false
	}
	return c.entry.Key, c.entry.Gen, true
}

// Stats returns counters for tests and diagnostics.
func (c *wgcSessionCache) Stats() (opens, reuses, evictions, errorClose, idleCloses, selfCloses, closes int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.opens, c.reuses, c.evictions, c.errorClose, c.idleCloses, c.selfCloses, c.closes
}

// wgcResourceStack records close actions in creation order and runs them in
// reverse order (last created first). Each action must close one COM/WinRT
// object with IClosable::Close followed by Release. Close is idempotent and
// safe on an empty stack.
type wgcResourceStack struct {
	names   []string
	closers []func()
}

// Push registers one resource's closer. Creation order matters: the first
// pushed is closed last.
func (s *wgcResourceStack) Push(name string, closer func()) {
	s.names = append(s.names, name)
	s.closers = append(s.closers, closer)
}

// CloseOrder lists resource names in the order Close will run them.
func (s *wgcResourceStack) CloseOrder() []string {
	out := make([]string, 0, len(s.names))
	for i := len(s.names) - 1; i >= 0; i-- {
		out = append(out, s.names[i])
	}
	return out
}

// Len reports how many resources are still registered.
func (s *wgcResourceStack) Len() int { return len(s.closers) }

// Close closes every registered resource in reverse creation order and empties
// the stack so a second call does nothing.
func (s *wgcResourceStack) Close() {
	for i := len(s.closers) - 1; i >= 0; i-- {
		if fn := s.closers[i]; fn != nil {
			fn()
		}
	}
	s.names = nil
	s.closers = nil
}
