package main

import (
	"errors"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeWGCSession records when it is opened/closed for cache tests.
type fakeWGCSession struct {
	key    string
	closes atomic.Int32
	log    *[]string
	logMu  *sync.Mutex
}

func (f *fakeWGCSession) note(s string) {
	if f.log == nil {
		return
	}
	f.logMu.Lock()
	*f.log = append(*f.log, s)
	f.logMu.Unlock()
}

func (f *fakeWGCSession) Close() {
	f.closes.Add(1)
	f.note("close " + f.key)
}

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func newTestWGCCache(clk *fakeClock, log *[]string, logMu *sync.Mutex, opened *[]*fakeWGCSession) *wgcSessionCache {
	return newWGCSessionCache(clk.now, 10*time.Second, func(key string) (wgcSessionResource, error) {
		r := &fakeWGCSession{key: key, log: log, logMu: logMu}
		r.note("open " + key)
		*opened = append(*opened, r)
		return r, nil
	})
}

// 状態遷移: 同じキーは再利用し、別キーへの切替は「古いのを閉じてから新しいのを開く」。
func TestWGCSessionCacheReuseAndTargetSwitch(t *testing.T) {
	clk := &fakeClock{t: time.Unix(1000, 0)}
	var log []string
	var mu sync.Mutex
	var opened []*fakeWGCSession
	c := newTestWGCCache(clk, &log, &mu, &opened)

	g1, r1, err := c.Acquire("w:101")
	if err != nil || r1 == nil {
		t.Fatalf("first acquire: %v %v", r1, err)
	}
	clk.add(time.Second)
	g1b, r1b, err := c.Acquire("w:101")
	if err != nil || g1b != g1 || r1b != r1 {
		t.Fatalf("same target must reuse: gen %d→%d err=%v", g1, g1b, err)
	}
	if opens, reuses, evictions, _, _, _, closes := c.Stats(); opens != 1 || reuses != 1 || evictions != 0 || closes != 0 {
		t.Fatalf("stats after reuse = %d/%d/%d/%d", opens, reuses, evictions, closes)
	}

	// ターゲット切替 (別ウィンドウ): 旧セッションを閉じてから新規作成。
	g2, r2, err := c.Acquire("w:202")
	if err != nil || r2 == nil || g2 == g1 {
		t.Fatalf("switch target: gen %d r=%v err=%v", g2, r2, err)
	}
	if opened[0].closes.Load() != 1 {
		t.Fatalf("old session must be closed on target switch, closes=%d", opened[0].closes.Load())
	}
	wantLog := []string{"open w:101", "close w:101", "open w:202"}
	if !reflect.DeepEqual(log, wantLog) {
		t.Fatalf("close must happen before the new session opens: %v", log)
	}
	if opens, _, evictions, _, _, _, closes := c.Stats(); opens != 2 || evictions != 1 || closes != 1 {
		t.Fatalf("stats after switch = opens %d evictions %d closes %d", opens, evictions, closes)
	}
	if key, gen, ok := c.Current(); !ok || key != "w:202" || gen != g2 {
		t.Fatalf("Current = %q %d %v", key, gen, ok)
	}
}

// アイドル解放: 一定時間使われなかったセッションは SweepIdle で閉じる。
func TestWGCSessionCacheIdleRelease(t *testing.T) {
	clk := &fakeClock{t: time.Unix(2000, 0)}
	var opened []*fakeWGCSession
	c := newTestWGCCache(clk, nil, &sync.Mutex{}, &opened)
	g1, _, err := c.Acquire("w:1")
	if err != nil {
		t.Fatal(err)
	}
	clk.add(9 * time.Second)
	if c.SweepIdle() {
		t.Fatal("session used 9s ago must not be swept (idle is 10s)")
	}
	clk.add(1 * time.Second)
	if !c.SweepIdle() {
		t.Fatal("session idle for 10s must be swept")
	}
	if opened[0].closes.Load() != 1 {
		t.Fatalf("swept session closes = %d, want 1", opened[0].closes.Load())
	}
	if _, _, ok := c.Current(); ok {
		t.Fatal("swept session must be removed from the cache")
	}
	if _, _, _, _, idleCloses, _, _ := c.Stats(); idleCloses != 1 {
		t.Fatalf("idleCloses = %d, want 1", idleCloses)
	}
	// 掃除済みのので、次の Acquire は新しいセッションを開く。
	clk.add(time.Second)
	g2, _, err := c.Acquire("w:1")
	if err != nil || g2 == g1 {
		t.Fatalf("acquire after sweep: gen %d→%d err=%v", g1, g2, err)
	}
	if len(opened) != 2 || opened[1].closes.Load() != 0 {
		t.Fatalf("new session after sweep: n=%d", len(opened))
	}
}

// 同じキーでも上限を超えて古いセッションは Acquire 時に閉じて開き直す。
func TestWGCSessionCacheAcquireAfterIdleReopens(t *testing.T) {
	clk := &fakeClock{t: time.Unix(3000, 0)}
	var opened []*fakeWGCSession
	c := newTestWGCCache(clk, nil, &sync.Mutex{}, &opened)
	g1, _, _ := c.Acquire("m:1")
	clk.add(10 * time.Second)
	g2, _, err := c.Acquire("m:1")
	if err != nil {
		t.Fatal(err)
	}
	if g2 == g1 || opened[0].closes.Load() != 1 || len(opened) != 2 {
		t.Fatalf("stale same-key session must be closed and reopened: gen %d→%d closes=%d n=%d", g1, g2, opened[0].closes.Load(), len(opened))
	}
	if _, _, _, _, idleCloses, _, _ := c.Stats(); idleCloses != 1 {
		t.Fatalf("idleCloses = %d, want 1", idleCloses)
	}
}

// エラー時: Invalidate は壊れたセッションを閉じて捨て、次の Acquire は新規作成。
func TestWGCSessionCacheInvalidateOnError(t *testing.T) {
	clk := &fakeClock{t: time.Unix(4000, 0)}
	var opened []*fakeWGCSession
	c := newTestWGCCache(clk, nil, &sync.Mutex{}, &opened)
	g1, _, _ := c.Acquire("w:7")
	c.Invalidate(g1 + 999) // 別世代の Invalidate は何もしない
	if opened[0].closes.Load() != 0 {
		t.Fatal("stale gen invalidate must not close the current session")
	}
	c.Invalidate(g1)
	if opened[0].closes.Load() != 1 {
		t.Fatalf("invalidate closes = %d, want 1", opened[0].closes.Load())
	}
	if _, _, ok := c.Current(); ok {
		t.Fatal("invalidated session must be gone")
	}
	g2, _, err := c.Acquire("w:7")
	if err != nil || g2 == g1 {
		t.Fatalf("acquire after invalidate: %d→%d err=%v", g1, g2, err)
	}
	if opens, _, _, errorClose, _, _, closes := c.Stats(); opens != 2 || errorClose != 1 || closes != 1 {
		t.Fatalf("stats after invalidate = opens %d errorClose %d closes %d", opens, errorClose, closes)
	}
}

// セッション自身が (ワーカーのアイドルタイマーで) 閉じたときは Forget で
// 二重に閉じずにキャッシュから外す。
func TestWGCSessionCacheForgetSelfClosed(t *testing.T) {
	clk := &fakeClock{t: time.Unix(5000, 0)}
	var opened []*fakeWGCSession
	c := newTestWGCCache(clk, nil, &sync.Mutex{}, &opened)
	g1, r1, _ := c.Acquire("w:9")
	r1.(*fakeWGCSession).Close() // ワーカー自身が閉じた想定
	c.Forget(g1)
	if r1.(*fakeWGCSession).closes.Load() != 1 {
		t.Fatalf("Forget must not close again, closes=%d", r1.(*fakeWGCSession).closes.Load())
	}
	if _, _, ok := c.Current(); ok {
		t.Fatal("forgotten session must be gone")
	}
	if _, _, _, _, _, selfCloses, _ := c.Stats(); selfCloses != 1 {
		t.Fatalf("selfCloses = %d, want 1", selfCloses)
	}
	g2, _, _ := c.Acquire("w:9")
	if g2 == g1 || len(opened) != 2 {
		t.Fatal("acquire after self-close must open a new session")
	}
}

func TestWGCSessionCacheOpenErrorAndCloseAll(t *testing.T) {
	clk := &fakeClock{t: time.Unix(6000, 0)}
	var opened []*fakeWGCSession
	fail := false
	c := newWGCSessionCache(clk.now, 10*time.Second, func(key string) (wgcSessionResource, error) {
		if fail {
			return nil, errors.New("boom")
		}
		r := &fakeWGCSession{key: key}
		opened = append(opened, r)
		return r, nil
	})
	g1, _, err := c.Acquire("w:1")
	if err != nil {
		t.Fatal(err)
	}
	// 別キーに移る時に open が失敗しても、古いセッションは既に閉じられている。
	fail = true
	if _, _, err := c.Acquire("w:2"); err == nil {
		t.Fatal("open error must be returned")
	}
	if opened[0].closes.Load() != 1 {
		t.Fatalf("old session must stay closed after failed switch, closes=%d", opened[0].closes.Load())
	}
	if _, _, ok := c.Current(); ok {
		t.Fatal("no session may be cached after failed open")
	}
	_ = g1
	fail = false
	if _, _, err := c.Acquire("w:3"); err != nil {
		t.Fatal(err)
	}
	c.CloseAll()
	if opened[1].closes.Load() != 1 {
		t.Fatalf("CloseAll closes = %d, want 1", opened[1].closes.Load())
	}
	if _, _, ok := c.Current(); ok {
		t.Fatal("CloseAll must clear the cache")
	}
}

// 同時 Acquire でも開くのは 1 回だけ (生成は opMu で直列化)。
func TestWGCSessionCacheConcurrentAcquire(t *testing.T) {
	clk := &fakeClock{t: time.Unix(7000, 0)}
	var opened []*fakeWGCSession
	var openCount atomic.Int32
	c := newWGCSessionCache(clk.now, 10*time.Second, func(key string) (wgcSessionResource, error) {
		openCount.Add(1)
		r := &fakeWGCSession{key: key}
		opened = append(opened, r)
		return r, nil
	})
	var wg sync.WaitGroup
	gens := make([]uint64, 16)
	for i := range gens {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			g, _, err := c.Acquire("w:55")
			if err != nil {
				t.Errorf("acquire: %v", err)
				return
			}
			gens[i] = g
		}(i)
	}
	wg.Wait()
	if openCount.Load() != 1 {
		t.Fatalf("same target must open once under concurrency, opens=%d", openCount.Load())
	}
	for _, g := range gens {
		if g != gens[0] || g == 0 {
			t.Fatalf("all acquires must share one generation: %v", gens)
		}
	}
}

// クローズ順: 作成順 (item → device → pool → session) の逆順、各 1 回、
// Close は冪等。
func TestWGCResourceStackClosesInReverseOrder(t *testing.T) {
	var st wgcResourceStack
	var order []string
	for _, name := range []string{"item", "device", "pool", "session"} {
		n := name
		st.Push(n, func() { order = append(order, n) })
	}
	if got, want := st.CloseOrder(), []string{"session", "pool", "device", "item"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("CloseOrder = %v, want %v", got, want)
	}
	if st.Len() != 4 {
		t.Fatalf("Len = %d, want 4", st.Len())
	}
	st.Close()
	if want := []string{"session", "pool", "device", "item"}; !reflect.DeepEqual(order, want) {
		t.Fatalf("close order = %v, want %v", order, want)
	}
	if st.Len() != 0 {
		t.Fatalf("stack must be empty after Close, Len=%d", st.Len())
	}
	st.Close() // 2 回目は何もせず、二重クローズしない
	if len(order) != 4 {
		t.Fatalf("second Close must not re-run closers: %v", order)
	}
}

// 途中まで積んだスタックの Close は積んだ分だけを逆順で閉じる (open 失敗時)。
func TestWGCResourceStackPartialClose(t *testing.T) {
	var st wgcResourceStack
	var order []string
	st.Push("item", func() { order = append(order, "item") })
	st.Push("device", func() { order = append(order, "device") })
	st.Close()
	if want := []string{"device", "item"}; !reflect.DeepEqual(order, want) {
		t.Fatalf("partial close order = %v, want %v", order, want)
	}
}

func TestWGCSessionKeyRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		target wgcTargetKind
		handle uintptr
		key    string
	}{
		{wgcTargetWindow, 0x1234, "w:1234"},
		{wgcTargetMonitor, 0xab, "m:ab"},
	} {
		key := wgcSessionKey(tc.target, tc.handle)
		if key != tc.key {
			t.Errorf("key = %q, want %q", key, tc.key)
		}
		gotTarget, gotHandle, ok := wgcParseSessionKey(key)
		if !ok || gotTarget != tc.target || gotHandle != tc.handle {
			t.Errorf("parse %q = (%v, %#x, %v)", key, gotTarget, gotHandle, ok)
		}
	}
	for _, bad := range []string{"", "w:", "x:1", "w:zz", "w:0", "w1"} {
		if _, _, ok := wgcParseSessionKey(bad); ok {
			t.Errorf("parse %q should fail", bad)
		}
	}
}
