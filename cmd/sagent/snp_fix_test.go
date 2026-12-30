package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"mcphub/internal/snp"
)

// P1-1: pause → heartbeat → resume → heartbeat must end with stopped=false.
// The Hub's hub_stopped field tells a real Hub stop apart from the echo of the
// node's own stopped flag.
func TestSNPPauseResumeHeartbeat(t *testing.T) {
	a := newAgent(nil, &fakeBackend{}, nil)
	off := false
	on := true

	// Local pause: heartbeat sends stopped=true; Hub echoes stopped=true but
	// hub_stopped=false. The pause must stay local (not latched into hubStop).
	a.SetLocalStop(true)
	a.applyHeartbeatStopAndVersions(&snpHeartbeatResponse{
		Stopped: true, HubStopped: &off,
		HubVersion: "0.3.0-Suzume.3", MinAgentVersion: "0.3.0-Suzume.0",
	})
	if !a.isStopped() || !a.localStopActive() {
		t.Fatal("locally paused agent must report stopped")
	}
	if a.hubStop {
		t.Fatal("hubStop latched from the stopped echo while locally paused")
	}
	if hubVer, minVer := a.hubVersionInfo(); hubVer != "0.3.0-Suzume.3" || minVer != "0.3.0-Suzume.0" {
		t.Fatalf("hub versions = %q / %q", hubVer, minVer)
	}

	// Resume: localStop=false, heartbeat returns hub_stopped=false → stopped=false.
	a.SetLocalStop(false)
	a.applyHeartbeatStopAndVersions(&snpHeartbeatResponse{Stopped: false, HubStopped: &off})
	if a.isStopped() {
		t.Fatal("agent still stopped after resume + heartbeat")
	}

	// Legacy Hub (no hub_stopped field): echo must not latch a local pause either.
	a.SetLocalStop(true)
	a.applyHeartbeatStopAndVersions(&snpHeartbeatResponse{Stopped: true})
	if a.hubStop {
		t.Fatal("legacy stopped echo latched hubStop")
	}
	a.SetLocalStop(false)
	a.applyHeartbeatStopAndVersions(&snpHeartbeatResponse{Stopped: false})
	if a.isStopped() {
		t.Fatal("legacy hub: agent still stopped after resume")
	}

	// A real Hub-side stop (hub_stopped=true) still applies and can be released.
	a.applyHeartbeatStopAndVersions(&snpHeartbeatResponse{Stopped: true, HubStopped: &on})
	if !a.isStopped() || !a.hubStop {
		t.Fatal("hub_stopped=true was not applied")
	}
	a.applyHeartbeatStopAndVersions(&snpHeartbeatResponse{Stopped: false, HubStopped: &off})
	if a.isStopped() || a.hubStop {
		t.Fatal("hub stop release was not applied")
	}
}

// P2-9: before the server key is pinned, an unsigned POST /pair failure must
// keep the Hub's real error envelope instead of failing with "unpinned keyid".
func TestSNPPairErrorEnvelopePreservedBeforePinning(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/node/v0/pair" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"code":"SYS801","name":"RATE_LIMITED","retryable":true,"detail":"slow down"}}`))
	}))
	defer srv.Close()

	key, err := snp.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	c := newSNPClient(srv.URL, key)
	res, err := c.do(context.Background(), "POST", "/node/v0/pair", []byte(`{}`), nil, snpDoOpts{unsigned: true, setup: true})
	if err != nil {
		t.Fatalf("do returned transport error instead of the error envelope: %v", err)
	}
	if res.Status != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", res.Status)
	}
	if e := snpErrOf(res); e.Obj.Code != "SYS801" {
		t.Fatalf("error code = %q, want SYS801 (%v)", e.Obj.Code, e)
	}
}
