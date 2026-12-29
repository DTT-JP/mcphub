//go:build !windows

package main

import (
	"context"
	"sync"
)

const maxClipboardBytes = 256 * 1024

var (
	virtualClipboardMu sync.Mutex
	virtualClipboard   string
)

// UIElement represents a structured UI element inside a window or screen.
type UIElement struct {
	ID         string      `json:"id"`
	Role       string      `json:"role"`
	Name       string      `json:"name,omitempty"`
	Value      string      `json:"value,omitempty"`
	Enabled    bool        `json:"enabled"`
	Focused    bool        `json:"focused,omitempty"`
	Bounds     Rect        `json:"bounds"`
	BoundsNorm Rect        `json:"bounds_norm"`
	Center     Point       `json:"center"`
	Children   []UIElement `json:"children,omitempty"`
}

func (a *Agent) clipboardGet() (map[string]any, error) {
	virtualClipboardMu.Lock()
	text := virtualClipboard
	virtualClipboardMu.Unlock()
	return map[string]any{"text": text, "virtual": true}, nil
}

func (a *Agent) clipboardSet(text string) error {
	if len(text) > maxClipboardBytes {
		return jobErr("bad_args", "clipboard text が長すぎます (最大 256KB)")
	}
	virtualClipboardMu.Lock()
	virtualClipboard = text
	virtualClipboardMu.Unlock()
	return nil
}

func (a *Agent) windowElements(_ string) ([]UIElement, error) {
	return []UIElement{}, nil
}

func setActorOverlay(_ map[string]any)    {}
func clearActorOverlay()                  {}
func hasBatchInput(_ map[string]any) bool { return false }

func (a *Agent) inputBatchOp(_ context.Context, _ map[string]any) error {
	return jobErr("unsupported", "この OS では v0.2.0 拡張入力は未対応です (現在は Windows のみ)")
}
