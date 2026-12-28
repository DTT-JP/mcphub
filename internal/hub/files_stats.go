package hub

import (
	"net/http"
)

type fileOwnerStats struct {
	OwnerID   string `json:"owner_id"`
	OwnerName string `json:"owner_name"`
	FileCount int64  `json:"file_count"`
	UsedBytes int64  `json:"used_bytes"`
}

func (h *Hub) buildFileStats() (map[string]any, *apiError) {
	limit := h.setting("shared_storage_max_bytes")
	var used, versionCount, fileCount, pendingCount, pendingBytes int64
	if err := h.db.QueryRow(`SELECT coalesce(sum(size),0), count(*) FROM files WHERE complete=1`).
		Scan(&used, &versionCount); err != nil {
		return nil, errInternal
	}
	if err := h.db.QueryRow(`SELECT count(*) FROM files WHERE complete=1 AND is_latest=1`).
		Scan(&fileCount); err != nil {
		return nil, errInternal
	}
	if err := h.db.QueryRow(`SELECT count(*), coalesce(sum(size),0) FROM files WHERE complete=0`).
		Scan(&pendingCount, &pendingBytes); err != nil {
		return nil, errInternal
	}

	// file_count は最新版だけを数え、used_bytes は完成した全版を合計する
	rows, err := h.db.Query(`SELECT owner_id, sum(CASE WHEN is_latest=1 THEN 1 ELSE 0 END), coalesce(sum(size),0)
		FROM files WHERE complete=1 GROUP BY owner_id ORDER BY sum(size) DESC, owner_id ASC`)
	if err != nil {
		return nil, errInternal
	}
	byOwner := []fileOwnerStats{}
	var ownerIDs []string
	for rows.Next() {
		var o fileOwnerStats
		if err := rows.Scan(&o.OwnerID, &o.FileCount, &o.UsedBytes); err != nil {
			rows.Close()
			return nil, errInternal
		}
		byOwner = append(byOwner, o)
		ownerIDs = append(ownerIDs, o.OwnerID)
	}
	rowsErr := rows.Err()
	rows.Close()
	if rowsErr != nil {
		return nil, errInternal
	}
	names := batchPrincipalNames(h, ownerIDs)
	for i := range byOwner {
		byOwner[i].OwnerName = names[byOwner[i].OwnerID]
	}

	// startUpload は未完了のアップロードも含めて容量を予約するため、空きは未完了分も引く
	free := limit - used - pendingBytes
	if free < 0 {
		free = 0
	}
	return map[string]any{
		"limit_bytes":          limit,
		"used_bytes":           used,
		"free_bytes":           free,
		"file_count":           fileCount,
		"version_count":        versionCount,
		"upload_pending_count": pendingCount,
		"upload_pending_bytes": pendingBytes,
		"by_owner":             byOwner,
		"updated_at":           rfc(h.now().Unix()),
	}, nil
}

// adminFileStats は GET /api/admin/files/stats（管理画面向け）。
// ルートが admin セッション限定なので、file.read の拒否や緊急停止では絞らない (Codex P2)。
func (h *Hub) adminFileStats(r *http.Request, s *session) (int, any, *apiError) {
	out, e := h.buildFileStats()
	if e != nil {
		return 0, nil, e
	}
	h.audit(s.ID, "admin.files.stats", "", true, "")
	return 200, out, nil
}

// fileStats は GET /api/v1/files/stats（AI・人間向け）。
func (h *Hub) fileStats(_ *http.Request, s *session) (int, any, *apiError) {
	if !h.may(s, "file.read") {
		if h.isStopped(s.Principal, Access{Permission: "file.read"}) {
			return 0, nil, permissionStoppedError("file.read")
		}
		return 0, nil, errForbid
	}
	out, e := h.buildFileStats()
	if e != nil {
		return 0, nil, e
	}
	return 200, out, nil
}
