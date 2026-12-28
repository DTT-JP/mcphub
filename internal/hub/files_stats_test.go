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

	// 完了 1 件と未完了 1 件: used_bytes は完了分だけ、free_bytes は未完了分も予約として引く
	if _, err := e.h.db.Exec(`INSERT INTO files(id,owner_id,name,size,sha256,complete,created_at,part_size)
		VALUES('fs-done',?,'done.bin',100,'aa',1,0,10),('fs-pending',?,'pending.bin',40,'bb',0,0,10)`, ai.ID, ai.ID); err != nil {
		t.Fatal(err)
	}
	out := e.want(200, "GET", "/api/v1/files/stats", e.admin, "")
	limit := e.h.setting("shared_storage_max_bytes")
	if int64(out["used_bytes"].(float64)) != 100 {
		t.Errorf("used_bytes = %v, want 100", out["used_bytes"])
	}
	if int64(out["upload_pending_bytes"].(float64)) != 40 {
		t.Errorf("upload_pending_bytes = %v, want 40", out["upload_pending_bytes"])
	}
	if want := limit - 100 - 40; int64(out["free_bytes"].(float64)) != want {
		t.Errorf("free_bytes = %v, want %d", out["free_bytes"], want)
	}
}
