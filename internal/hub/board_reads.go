package hub

import (
	"database/sql"
	"net/http"
)

func (h *Hub) markBoardThreadRead(principalID, threadID string, seq int64) (int64, int64, error) {
	if principalID == "" || threadID == "" {
		return 0, 0, nil
	}
	if seq <= 0 {
		_ = h.db.QueryRow(`SELECT coalesce(max(seq),0) FROM board_posts WHERE thread_id=?`, threadID).Scan(&seq)
	}
	now := h.now().Unix()
	_, err := h.db.Exec(`INSERT INTO board_reads(principal_id,thread_id,last_read_seq,read_at) VALUES(?,?,?,?)
		ON CONFLICT(principal_id,thread_id) DO UPDATE SET
			last_read_seq=CASE WHEN excluded.last_read_seq>board_reads.last_read_seq THEN excluded.last_read_seq ELSE board_reads.last_read_seq END,
			read_at=excluded.read_at`, principalID, threadID, seq, now)
	return seq, now, err
}

func (h *Hub) countUnreadBoardThreads(principalID string) int64 {
	if principalID == "" {
		return 0
	}
	var n int64
	_ = h.db.QueryRow(`SELECT count(*) FROM board_threads t
		WHERE EXISTS(SELECT 1 FROM board_posts bp WHERE bp.thread_id=t.id
			AND bp.seq>coalesce((SELECT br.last_read_seq FROM board_reads br WHERE br.principal_id=? AND br.thread_id=t.id),0))`,
		principalID).Scan(&n)
	return n
}

func (h *Hub) markBoardThreadReadAPI(r *http.Request, s *session) (int, any, *apiError) {
	if !h.Active(s.Principal) {
		return 0, nil, errForbid
	}
	threadID := r.PathValue("id")
	var exists int
	if h.db.QueryRow(`SELECT count(*) FROM board_threads WHERE id=?`, threadID).Scan(&exists) != nil || exists != 1 {
		return 0, nil, errNotFound
	}
	var in struct {
		LastReadSeq int64 `json:"last_read_seq"`
	}
	if r.Body != nil && r.Body != http.NoBody {
		if e := decode(r, &in); e != nil {
			return 0, nil, e
		}
	}
	if in.LastReadSeq < 0 {
		return 0, nil, errBad
	}
	seq, now, err := h.markBoardThreadRead(s.ID, threadID, in.LastReadSeq)
	if err != nil {
		return 0, nil, errInternal
	}
	h.publishBadges()
	return 200, map[string]any{"thread_id": threadID, "last_read_seq": seq, "read_at": rfc(now)}, nil
}

func (h *Hub) adminDeleteBoardPost(r *http.Request, s *session) (int, any, *apiError) {
	id := r.PathValue("id")
	var threadID string
	err := h.db.QueryRow(`SELECT thread_id FROM board_posts WHERE id=?`, id).Scan(&threadID)
	if err == sql.ErrNoRows {
		h.audit(s.ID, "admin.board.post.delete", id, false, "not_found")
		return 0, nil, errNotFound
	}
	if err != nil {
		return 0, nil, errInternal
	}
	if _, err := h.db.Exec(`DELETE FROM board_posts WHERE id=?`, id); err != nil {
		return 0, nil, errInternal
	}
	h.audit(s.ID, "admin.board.post.delete", id, true, threadID)
	h.emit(resBoard)
	h.publishDomainEvent("board", threadID, "post_deleted")
	h.publishBadges()
	return 204, nil, nil
}
