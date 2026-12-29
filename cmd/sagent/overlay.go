package main

import (
	"os"
	"strings"
)

type ovRect struct{ X, Y, W, H int }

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
