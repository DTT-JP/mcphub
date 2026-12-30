package hub

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"mcphub/internal/snp"
)

// Suzume.4 #1/#2: standard std.* operations are auto-approved on owner-approved
// (active) nodes during PUT /node/v0/manifest; non-std (dev.*) stay pending;
// os/display/capabilities are synthesized for SNP nodes in briefing + devices.
func TestSNPAutoApproveStdManifestOpsAndProfile(t *testing.T) {
	e := newEnv(t)
	ops := append(append([]string{}, snpTestOps...), "dev.acme.hello")
	d := e.newPCWithOps("fresh-win", ops, false)

	// Manifest: all 19 std.* auto-approved, dev.acme.hello still pending.
	e.reauth()
	man := e.want(200, "GET", "/api/admin/snp/nodes/"+d.id+"/manifest", e.admin, "")
	items := man["operations"].([]any)
	if len(items) != len(ops) {
		t.Fatalf("operations = %d, want %d", len(items), len(ops))
	}
	for _, it := range items {
		op := it.(map[string]any)
		name, _ := op["name"].(string)
		status, _ := op["status"].(string)
		if strings.HasPrefix(name, "std.") && status != "approved" {
			t.Errorf("std op %s status = %q, want approved (auto-approved)", name, status)
		}
		if name == "dev.acme.hello" && status != "pending" {
			t.Errorf("non-std op %s status = %q, want pending", name, status)
		}
	}

	// principals columns were synced too.
	var pOS, pDisplay, pCaps string
	if err := e.h.db.QueryRow(`SELECT coalesce(os,''),coalesce(display,''),coalesce(capabilities,'[]') FROM principals WHERE id=?`, d.id).Scan(&pOS, &pDisplay, &pCaps); err != nil {
		t.Fatal(err)
	}
	if pOS != "windows" || pDisplay != "desktop" {
		t.Errorf("principals sync = os %q display %q, want windows/desktop", pOS, pDisplay)
	}
	if !strings.Contains(pCaps, "std.desktop.windows") || strings.Contains(pCaps, "dev.acme.hello") {
		t.Errorf("principals capabilities = %s", pCaps)
	}

	// briefing and /api/v1/devices synthesize non-empty os/capabilities/display.
	ai := e.principal("profile-ai", "ai")
	aiTok := e.token(ai)
	e.grant(ai.ID, `[{"permission":"device.view","effect":"allow","device_id":"`+d.id+`"}]`)

	br := e.want(200, "GET", "/api/v1/briefing", aiTok, "")
	var brDev map[string]any
	for _, dv := range br["devices"].([]any) {
		m := dv.(map[string]any)
		if m["id"] == d.id {
			brDev = m
		}
	}
	if brDev == nil {
		t.Fatalf("briefing missing SNP device %s: %v", d.id, br["devices"])
	}
	if brDev["os"] != "windows" || brDev["display"] != "desktop" {
		t.Errorf("briefing os/display = %v/%v, want windows/desktop", brDev["os"], brDev["display"])
	}
	brCaps, _ := json.Marshal(brDev["capabilities"])
	if !strings.Contains(string(brCaps), "std.desktop.windows") || !strings.Contains(string(brCaps), "std.shell.exec") {
		t.Errorf("briefing capabilities = %s", brCaps)
	}

	devList := e.want(200, "GET", "/api/v1/devices", aiTok, "")
	var apiDev map[string]any
	for _, dv := range devList["items"].([]any) {
		m := dv.(map[string]any)
		if m["id"] == d.id {
			apiDev = m
		}
	}
	if apiDev == nil {
		t.Fatalf("/api/v1/devices missing SNP device %s", d.id)
	}
	if apiDev["os"] != "windows" || apiDev["display"] != "desktop" {
		t.Errorf("devices os/display = %v/%v, want windows/desktop", apiDev["os"], apiDev["display"])
	}
	apiCaps, _ := json.Marshal(apiDev["capabilities"])
	if !strings.Contains(string(apiCaps), "std.desktop.windows") {
		t.Errorf("devices capabilities = %s", apiCaps)
	}
}

// Suzume.4 #1: a fresh pair -> manifest PUT -> windows_list (GET
// /api/v1/devices/{id}/windows) executes straight to succeeded without any
// manual manifest approval.
func TestSNPFreshNodeWindowsListRunsWithoutManualApproval(t *testing.T) {
	e := newEnv(t)
	d := e.newPCWithOps("fresh-pc", snpTestOps, false)
	ai := e.principal("win-ai", "ai")
	aiTok := e.token(ai)
	e.grant(ai.ID, `[{"permission":"device.view","effect":"allow","device_id":"`+d.id+`"},
		{"permission":"screen.view","effect":"allow","device_id":"`+d.id+`"}]`)
	d.beat()

	type resp struct {
		code int
		body string
	}
	done := make(chan resp, 1)
	go func() {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("GET", "/api/v1/devices/"+d.id+"/windows", nil)
		r.Header.Set("Authorization", "Bearer "+aiTok)
		e.h.Handler().ServeHTTP(w, r)
		done <- resp{w.Code, w.Body.String()}
	}()

	// Wait for the legacy job row to be created.
	var jobID string
	for i := 0; i < 100; i++ {
		_ = e.h.db.QueryRow(`SELECT id FROM jobs WHERE device_id=? AND kind='windows' ORDER BY rowid DESC LIMIT 1`, d.id).Scan(&jobID)
		if jobID != "" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if jobID == "" {
		t.Fatal("windows job was not created")
	}

	// The job must be deliverable immediately (no admin manifest approval happened).
	var got []any
	for i := 0; i < 50; i++ {
		got = d.poll()
		if len(got) > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(got) != 1 || got[0].(map[string]any)["id"] != jobID {
		t.Fatalf("windows job not delivered without manual approval: %v", got)
	}
	w := d.finishSucceeded(jobID, map[string]any{
		"windows": []any{
			map[string]any{"id": "101", "title": "Notepad", "app": "notepad.exe"},
		},
	})
	if w.Code != 204 {
		t.Fatalf("result = %d %s", w.Code, w.Body.String())
	}

	select {
	case res := <-done:
		if res.code != 200 {
			t.Fatalf("GET windows = %d %s", res.code, res.body)
		}
		if !strings.Contains(res.body, "Notepad") || !strings.Contains(res.body, "101") {
			t.Errorf("windows response = %s", res.body)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("windows_list did not finish")
	}
}

// Suzume.4 #1/#2: explicit admin deny is preserved across manifest updates
// (same or changed op hash), startup backfill approves only pending std.* on
// active nodes, and queued jobs on an unapproved/denied op carry a hint.
func TestSNPDeniedPreservedBackfillAndQueuedHint(t *testing.T) {
	e := newEnv(t)
	ops := append(append([]string{}, snpTestOps...), "dev.acme.hello")
	d := e.newPCWithOps("deny-pc", ops, false)

	// Admin explicitly denies std.shell.exec ("denied").
	e.reauth()
	e.want(204, "PUT", "/api/admin/snp/nodes/"+d.id+"/manifest/operations/std.shell.exec", e.admin, `{"status":"denied"}`)
	// Non-std op is manually approved to verify stays approved.
	e.want(204, "PUT", "/api/admin/snp/nodes/"+d.id+"/manifest/operations/dev.acme.hello", e.admin, `{"status":"approved"}`)

	// Re-PUT the exact same manifest: hash unchanged -> statuses kept.
	pubManifest := func(extra bool) {
		var mops []any
		for _, op := range snpTestOps {
			mo, ok := snp.ManifestOperationFor(op)
			if !ok {
				t.Fatalf("missing std op %s", op)
			}
			if extra && (op == "std.node.ping" || op == "std.shell.exec") {
				mo["description"] = "changed definition"
			}
			mops = append(mops, mo)
		}
		mops = append(mops, map[string]any{
			"name": "dev.acme.hello", "input_schema": map[string]any{"type": "object"}, "output_schema": map[string]any{"type": "object"},
		})
		manifest := map[string]any{"operations": mops, "features": map[string]bool{"std.input.overlay": true}, "mounts": []any{}}
		mw := d.snpRequest("PUT", "/node/v0/manifest", mustMarshal(manifest), nil)
		if mw.Code != 200 {
			t.Fatalf("PUT manifest = %d %s", mw.Code, mw.Body.String())
		}
	}
	statusOfOp := func(name string) string {
		var st string
		_ = e.h.db.QueryRow(`SELECT status FROM snp_manifest_ops WHERE node_id=? AND name=?`, d.id, name).Scan(&st)
		return st
	}
	pubManifest(false)
	if st := statusOfOp("std.shell.exec"); st != "denied" {
		t.Errorf("deny not preserved on same manifest: %q", st)
	}
	// Changed definition hash: denied must still be preserved, other std.* re-auto-approved.
	pubManifest(true)
	if st := statusOfOp("std.shell.exec"); st != "denied" {
		t.Errorf("deny not preserved across hash change: %q", st)
	}
	if st := statusOfOp("std.node.ping"); st != "approved" {
		t.Errorf("std.node.ping after hash change = %q, want approved", st)
	}
	if st := statusOfOp("dev.acme.hello"); st != "approved" {
		t.Errorf("dev.acme.hello = %q, want preserved approved", st)
	}

	// Simulate a pre-.4 DB: std.* rows left pending + revoked node row that must
	// NOT be touched, then run snpInit() (startup backfill).
	_, _ = e.h.db.Exec(`UPDATE snp_manifest_ops SET status='pending' WHERE node_id=? AND name LIKE 'std.%' AND name NOT IN('std.shell.exec')`, d.id)
	_, _ = e.h.db.Exec(`UPDATE snp_manifest_ops SET status='denied' WHERE node_id=? AND name='std.shell.exec'`, d.id)
	// Create a revoked node's pending std op to ensure backfill ignores revoked nodes.
	_, _ = e.h.db.Exec(`INSERT INTO snp_nodes(node_id,name,platform,software,node_key,keyid,status,created_at) VALUES('n_revoked','rev','windows/amd64','sagent/0.3.0-Suzume.3','{}','k-rev','revoked',0)`)
	_, _ = e.h.db.Exec(`INSERT INTO snp_manifest_ops(node_id,name,hash,status,operation) VALUES('n_revoked','std.desktop.windows','h','pending','{}')`)
	// Non-std pending row must stay pending too.
	_, _ = e.h.db.Exec(`INSERT INTO snp_manifest_ops(node_id,name,hash,status,operation) VALUES(?,'dev.pending.op','h','pending','{}')`, d.id)
	if err := e.h.snpInit(); err != nil {
		t.Fatalf("snpInit: %v", err)
	}
	var approvedStd, pendingStd int
	_ = e.h.db.QueryRow(`SELECT count(*) FROM snp_manifest_ops WHERE node_id=? AND name LIKE 'std.%' AND status='approved'`, d.id).Scan(&approvedStd)
	_ = e.h.db.QueryRow(`SELECT count(*) FROM snp_manifest_ops WHERE node_id=? AND name LIKE 'std.%' AND status='pending'`, d.id).Scan(&pendingStd)
	if pendingStd != 0 || approvedStd != len(snpTestOps)-1 { // minus the denied std.shell.exec
		t.Errorf("backfill: approved=%d pending=%d, want approved=%d pending=0", approvedStd, pendingStd, len(snpTestOps)-1)
	}
	if st := statusOfOp("std.shell.exec"); st != "denied" {
		t.Errorf("backfill overrode denied: %q", st)
	}
	if st := statusOfOp("dev.pending.op"); st != "pending" {
		t.Errorf("backfill touched non-std: %q", st)
	}
	var revokedStatus string
	_ = e.h.db.QueryRow(`SELECT status FROM snp_manifest_ops WHERE node_id='n_revoked' AND name='std.desktop.windows'`).Scan(&revokedStatus)
	if revokedStatus != "pending" {
		t.Errorf("backfill touched revoked node op: %q", revokedStatus)
	}

	// Hint: command job on the denied std.shell.exec stays queued and reports a
	// clear reason via GET /api/v1/jobs/{id}.
	ai := e.principal("hint-ai", "ai")
	aiTok := e.token(ai)
	e.grant(ai.ID, `[{"permission":"device.view","effect":"allow","device_id":"`+d.id+`"},
		{"permission":"cmd.run","effect":"allow","device_id":"`+d.id+`"}]`)
	out := e.want(202, "POST", "/api/v1/devices/"+d.id+"/jobs", aiTok, `{"command":"echo hi"}`)
	jid, _ := out["job_id"].(string)
	if jid == "" {
		t.Fatalf("job submit = %v", out)
	}
	got := e.want(200, "GET", "/api/v1/jobs/"+jid, aiTok, "")
	hint, _ := got["hint"].(string)
	if got["state"] != "queued" || !strings.Contains(hint, "std.shell.exec") || !strings.Contains(hint, "shubctl snp approve-ops") {
		t.Errorf("queued job hint = state %v hint %q", got["state"], hint)
	}

	// When the admin re-approves std.shell.exec via the API, the queued job must
	// become deliverable (no manual raw API needed in normal flow, but this is
	// the same path `shubctl snp approve-ops` uses).
	e.reauth()
	e.want(204, "PUT", "/api/admin/snp/nodes/"+d.id+"/manifest/operations/std.shell.exec", e.admin, `{"status":"approved"}`)
	delivered := false
	for i := 0; i < 50; i++ {
		if jobs := d.poll(); len(jobs) > 0 {
			delivered = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !delivered {
		t.Fatal("queued job not delivered after re-approving std.shell.exec")
	}
}
