package main

import "testing"

func TestSemverLessAndOutdated(t *testing.T) {
	if !semverLess("v0.2.0", "0.2.1") || semverLess("v0.2.1", "0.2.1") || semverLess("0.10.0", "0.2.0") {
		t.Fatal("semverLess")
	}
	a := newAgent(newClient("http://127.0.0.1:1", ""), nil, nil)
	if a.agentVersionOutdated() {
		t.Fatal("no min version -> not outdated")
	}
	a.setHubVersions("0.2.1", "0.2.0")
	if a.agentVersionOutdated() {
		t.Fatal("v0.2.1 >= 0.2.0")
	}
	a.setHubVersions("0.2.1", "0.3.0")
	if !a.agentVersionOutdated() {
		t.Fatal("v0.2.1 < 0.3.0 should be outdated")
	}
	hv, min := a.hubVersionInfo()
	if hv != "0.2.1" || min != "0.3.0" {
		t.Fatalf("%s %s", hv, min)
	}
}
