package main

import (
	"os"
	"strings"
	"sync"
)

type ovRect struct{ X, Y, W, H int }

type overlayCmd struct {
	show  bool
	label string
	rect  *ovRect
}

// overlaySlot is a single-slot mailbox for overlay commands. Posting replaces
// any unsent previous command, so the newest command (in particular "hide")
// always reaches the UI loop: the old buffered channel dropped commands with
// default: when the loop was busy, and a lost hide left the AI border on
// screen forever (v0.3.0-Suzume.7).
type overlaySlot struct {
	mu     sync.Mutex
	cmd    overlayCmd
	has    bool
	notify chan struct{}
}

func newOverlaySlot() *overlaySlot {
	return &overlaySlot{notify: make(chan struct{}, 1)}
}

// post stores c as the latest command and wakes the consumer. It never blocks.
func (s *overlaySlot) post(c overlayCmd) {
	s.mu.Lock()
	s.cmd = c
	s.has = true
	s.mu.Unlock()
	select {
	case s.notify <- struct{}{}:
	default:
	}
}

// take returns the latest unsent command, if any.
func (s *overlaySlot) take() (overlayCmd, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.has {
		return overlayCmd{}, false
	}
	c := s.cmd
	s.has = false
	return c, true
}

// actorOverlay shows a subtle click-through, non-activating, topmost border +
// label while AI-attributed input is being sent (SNP actor.overlay=true).
// It can be disabled with SAGENT_OVERLAY=0 / off / false (then std.input.overlay
// is not advertised and attributed input fails closed with OPS709).
type actorOverlay struct {
	enabled bool
	impl    overlayImpl
}

type overlayImpl interface {
	supported() bool
	show(label string, rect *ovRect)
	hide()
}

func overlayEnvEnabled() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("SAGENT_OVERLAY")))
	switch v {
	case "0", "off", "false", "no", "disable", "disabled":
		return false
	}
	return true // default: enabled
}

func newActorOverlay() *actorOverlay {
	o := &actorOverlay{enabled: overlayEnvEnabled()}
	o.impl = newOverlayImpl()
	if !o.enabled {
		return o
	}
	return o
}

func (o *actorOverlay) supported() bool {
	if o == nil || !o.enabled || o.impl == nil {
		return false
	}
	return o.impl.supported()
}

func (o *actorOverlay) show(label string, rect *ovRect) {
	if o == nil || o.impl == nil || !o.enabled {
		return
	}
	o.impl.show(label, rect)
}

func (o *actorOverlay) hide() {
	if o == nil || o.impl == nil {
		return
	}
	o.impl.hide()
}

var globalOverlay = newActorOverlay()
