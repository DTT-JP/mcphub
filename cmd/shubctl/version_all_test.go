package main

import "testing"

func TestVersionAllHelpers(t *testing.T) {
	if !shubctlSemverLess("0.2.0", "0.2.1") || shubctlSemverLess("v0.2.1", "0.2.1") || shubctlSemverLess("0.10.0", "0.2.1") {
		t.Fatal("semver compare")
	}
	meta := &HubMeta{MinAgentVersion: "0.2.1"}
	if got := agentVersionLabel(Principal{AgentVersion: "v0.2.0"}, meta); got != "v0.2.0 ⚠要更新" {
		t.Fatalf("outdated label = %q", got)
	}
	if got := agentVersionLabel(Principal{AgentVersion: "v0.2.1"}, meta); got != "v0.2.1" {
		t.Fatalf("fresh label = %q", got)
	}
	if got := agentVersionLabel(Principal{}, meta); got != "-" {
		t.Fatalf("empty label = %q", got)
	}
	r, err := parseRoute([]string{"version", "--all"})
	if err != nil || r.cmd != "version" || len(r.args) != 1 || r.args[0] != "--all" {
		t.Fatalf("parseRoute = %+v %v", r, err)
	}
}
