package hub

import "testing"

// P1-1: the SNP heartbeat response carries hub_stopped (Hub-side stop decision
// only). The stopped echo includes the node's own reported flag, so the agent
// can tell them apart and a local pause does not latch forever.
func TestSNPHeartbeatHubStoppedDoesNotLatchLocalPause(t *testing.T) {
	e := newEnv(t)
	d := e.newPC()

	// Node locally paused (stopped=true), no Hub-side stop.
	out := d.mustSNP(t, 200, "POST", "/node/v0/heartbeat", map[string]any{"stopped": true}, nil)
	if out["stopped"] != true {
		t.Fatalf("echo stopped = %v, want true", out["stopped"])
	}
	hs, ok := out["hub_stopped"].(bool)
	if !ok || hs {
		t.Fatalf("hub_stopped = %v (present=%v), want false", out["hub_stopped"], ok)
	}

	// Node resumed (stopped=false): both flags false.
	out = d.mustSNP(t, 200, "POST", "/node/v0/heartbeat", map[string]any{"stopped": false}, nil)
	if out["stopped"] != false || out["hub_stopped"] != false {
		t.Fatalf("after resume: stopped=%v hub_stopped=%v", out["stopped"], out["hub_stopped"])
	}

	// Hub-side stop: hub_stopped becomes true (the echo also true).
	stopID := e.want(201, "POST", "/api/admin/stops", e.admin, `{"scope":"device","target":"`+d.id+`"}`)["id"].(string)
	out = d.mustSNP(t, 200, "POST", "/node/v0/heartbeat", map[string]any{"stopped": false}, nil)
	if out["stopped"] != true || out["hub_stopped"] != true {
		t.Fatalf("hub stop: stopped=%v hub_stopped=%v", out["stopped"], out["hub_stopped"])
	}
	e.reauth()
	e.want(204, "DELETE", "/api/admin/stops/"+stopID, e.admin, "")
	out = d.mustSNP(t, 200, "POST", "/node/v0/heartbeat", map[string]any{"stopped": false}, nil)
	if out["stopped"] != false || out["hub_stopped"] != false {
		t.Fatalf("hub stop released: stopped=%v hub_stopped=%v", out["stopped"], out["hub_stopped"])
	}
}

// P1-2: POST /api/admin/snp/nodes/{id}/revoke is an alias of
// DELETE /api/admin/snp/nodes/{id} (both admin routes kept).
func TestSNPRevokeAliasRoute(t *testing.T) {
	e := newEnv(t)
	d := e.newPC()
	e.want(204, "POST", "/api/admin/snp/nodes/"+d.id+"/revoke", e.admin, "")
	var status string
	if err := e.h.db.QueryRow(`SELECT status FROM snp_nodes WHERE node_id=?`, d.id).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "revoked" {
		t.Fatalf("node status = %q, want revoked", status)
	}
}
