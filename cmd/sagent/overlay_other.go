//go:build !windows

package main

type noOverlay struct{}

func (noOverlay) supported() bool          { return false }
func (noOverlay) show(_ string, _ *ovRect) {}
func (noOverlay) hide()                    {}
func newOverlayImpl() overlayImpl          { return noOverlay{} }
