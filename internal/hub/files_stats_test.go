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
}
