package hub

import "testing"

func TestFileStatsRoutes(t *testing.T) {
	e := newEnv(t)

	if code, _ := e.call("GET", "/api/v1/files/stats", "", ""); code != 401 {
		t.Fatalf("GET /api/v1/files/stats (no auth) = %d, want 401", code)
	}

	ai := e.principal("fs-ai", "ai")
	aiTok := e.token(ai)
	if code, _ := e.call("GET", "/api/v1/files/stats", aiTok, ""); code != 403 {
		t.Fatalf("GET /api/v1/files/stats (ai, no grant) = %d, want 403", code)
	}

	for _, path := range []string{"/api/v1/files/stats", "/api/admin/files/stats"} {
		out := e.want(200, "GET", path, e.admin, "")
		for _, k := range []string{
			"limit_bytes", "used_bytes", "free_bytes", "file_count", "version_count",
			"upload_pending_count", "upload_pending_bytes", "by_owner", "updated_at",
		} {
			if _, ok := out[k]; !ok {
				t.Errorf("%s: %s が無い", path, k)
			}
		}
	}

	// 完了(最新+旧版)と未完了 1 件: used_bytes は完成した全版、file_count は最新版だけ、free_bytes は未完了分も引く
	if _, err := e.h.db.Exec(`INSERT INTO files(id,owner_id,name,size,sha256,complete,created_at,part_size,logical_id,version,is_latest)
		VALUES('fs-done',?,'done.bin',100,'aa',1,0,10,'fs-done',2,1),
		('fs-done-old',?,'done.bin',60,'cc',1,0,10,'fs-done',1,0),
		('fs-pending',?,'pending.bin',40,'bb',0,0,10,'fs-pending',1,1)`, ai.ID, ai.ID, ai.ID); err != nil {
		t.Fatal(err)
	}
	out := e.want(200, "GET", "/api/v1/files/stats", e.admin, "")
	limit := e.h.setting("shared_storage_max_bytes")
	if int64(out["used_bytes"].(float64)) != 160 {
		t.Errorf("used_bytes = %v, want 160", out["used_bytes"])
	}
	if int64(out["file_count"].(float64)) != 1 || int64(out["version_count"].(float64)) != 2 {
		t.Errorf("file_count/version_count = %v/%v, want 1/2", out["file_count"], out["version_count"])
	}
	if int64(out["upload_pending_bytes"].(float64)) != 40 {
		t.Errorf("upload_pending_bytes = %v, want 40", out["upload_pending_bytes"])
	}
	if want := limit - 160 - 40; int64(out["free_bytes"].(float64)) != want {
		t.Errorf("free_bytes = %v, want %d", out["free_bytes"], want)
	}
	owners, _ := out["by_owner"].([]any)
	if len(owners) != 1 {
		t.Fatalf("by_owner = %#v", out["by_owner"])
	}
	owner := owners[0].(map[string]any)
	if owner["owner_id"] != ai.ID || int64(owner["file_count"].(float64)) != 1 || int64(owner["used_bytes"].(float64)) != 160 {
		t.Errorf("by_owner[0] = %#v, want file_count=1 used_bytes=160", owner)
	}
}

func TestAdminFileStatsRouteIgnoresFileReadStop(t *testing.T) {
	e := newEnv(t)
	stopOut := e.want(201, "POST", "/api/admin/stops", e.admin, `{"scope":"permission","target":"file.read","reason":"stats-test"}`)
	if code, _ := e.call("GET", "/api/v1/files/stats", e.admin, ""); code != 403 {
		t.Errorf("GET /api/v1/files/stats while file.read stopped = %d, want 403", code)
	}
	e.want(200, "GET", "/api/admin/files/stats", e.admin, "")
	e.want(204, "DELETE", "/api/admin/stops/"+stopOut["id"].(string), e.admin, "")
}
