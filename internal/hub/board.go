// スレッド式の共有掲示板。更新時に notify_targets を指定すると呼び出しボードにも通知する。
package hub

import (
	"database/sql"
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"
)

func (h *Hub) listBoardThreads(r *http.Request, s *session) (int, any, *apiError) {
	p, e := h.parseListParams(r, "desc")
	if e != nil {
		return 0, nil, e
	}
	if !h.Active(s.Principal) {
		return 0, nil, errForbid
	}
	q := r.URL.Query()
	where := []string{"1=1"}
	args := []any{}
	p.applyCursorWhere("t.seq", "t.updated_at", &where, &args)
	if v, present, ok := parseOptionalBool(q.Get("pinned")); !ok {
		return 0, nil, errBad
	} else if present {
		if v {
			where = append(where, "t.pinned=1")
		} else {
			where = append(where, "t.pinned=0")
		}
	}
	if v := strings.TrimSpace(q.Get("author")); v != "" {
		where = append(where, "t.creator_id=?")
		args = append(args, v)
	}
	if p.Q != "" {
		like := likeContains(p.Q)
		where = append(where, `(t.title LIKE ? ESCAPE '\' OR EXISTS(SELECT 1 FROM board_posts bp WHERE bp.thread_id=t.id AND bp.body LIKE ? ESCAPE '\'))`)
		args = append(args, like, like)
	}
	args = append(args, p.Limit+1)
	orderClause := p.orderSQL("t.seq")
	rows, err := h.db.Query(`SELECT t.seq,t.id,t.title,t.creator_id,t.pinned,t.locked,t.created_at,t.updated_at,
		(SELECT count(*) FROM board_posts bp WHERE bp.thread_id=t.id)
		FROM board_threads t WHERE `+strings.Join(where, " AND ")+` ORDER BY `+orderClause+` LIMIT ?`, args...)
	if err != nil {
		return 0, nil, errInternal
	}
	defer rows.Close()
	items := []map[string]any{}
	for rows.Next() {
		var seq, createdAt, updatedAt, postCount int64
		var id, title, creator string
		var pinned, locked bool
		if rows.Scan(&seq, &id, &title, &creator, &pinned, &locked, &createdAt, &updatedAt, &postCount) != nil {
			return 0, nil, errInternal
		}
		items = append(items, map[string]any{
			"seq": seq, "cursor": encodeCursor(seq), "id": id, "title": title, "creator_id": creator,
			"pinned": pinned, "locked": locked, "post_count": postCount,
			"created_at": rfc(createdAt), "updated_at": rfc(updatedAt),
		})
	}
	if rows.Err() != nil {
		return 0, nil, errInternal
	}
	hasMore := len(items) > p.Limit
	if hasMore {
		items = items[:p.Limit]
	}
	var minSeq, maxSeq int64
	var creatorIDs []string
	for _, it := range items {
		sq := it["seq"].(int64)
		if minSeq == 0 || sq < minSeq {
			minSeq = sq
		}
		if sq > maxSeq {
			maxSeq = sq
		}
		if cid, _ := it["creator_id"].(string); cid != "" {
			creatorIDs = append(creatorIDs, cid)
		}
	}
	names := batchPrincipalNames(h, creatorIDs)
	for _, it := range items {
		if cid, _ := it["creator_id"].(string); cid != "" {
			if n := names[cid]; n != "" {
				it["creator_name"] = n
			}
		}
	}
	return 200, listEnvelope(items, p, hasMore, minSeq, maxSeq), nil
}

func (h *Hub) getBoardThread(r *http.Request, s *session) (int, any, *apiError) {
	from, e := after(r)
	if e != nil {
		return 0, nil, e
	}
	if !h.Active(s.Principal) {
		return 0, nil, errForbid
	}
	threadID := r.PathValue("id")
	out, e := h.boardThreadDetail(threadID, from)
	if e != nil {
		return 0, nil, e
	}
	// 開いた時点で、今回は実際に返した投稿の最大 seq までを既読にする (#42)
	if lastSeq, _ := out["next_after"].(int64); lastSeq > 0 {
		_, _, _ = h.markBoardThreadRead(s.ID, threadID, lastSeq)
		h.publishBadges()
	}
	return 200, out, nil
}

// adminGetBoardThread は単体取得 GET /api/admin/board/threads/{id} (H5)。
func (h *Hub) adminGetBoardThread(r *http.Request, s *session) (int, any, *apiError) {
	id := r.PathValue("id")
	out, e := h.boardThreadDetail(id, 0)
	if e == errNotFound {
		h.audit(s.ID, "admin.board.read", id, false, "not_found")
		return 0, nil, e
	}
	if e != nil {
		return 0, nil, e
	}
	h.audit(s.ID, "admin.board.read", id, true, "")
	// 管理画面で開いた時点で、実際に返した投稿の最大 seq までを既読にする (#42)
	if lastSeq, _ := out["next_after"].(int64); lastSeq > 0 {
		_, _, _ = h.markBoardThreadRead(s.ID, id, lastSeq)
		h.publishBadges()
	}
	return 200, out, nil
}

// boardThreadDetail はスレッド詳細と投稿を、作成者・投稿者の名前付きで返す (H4)。
func (h *Hub) boardThreadDetail(id string, from int64) (map[string]any, *apiError) {
	var seq, createdAt, updatedAt int64
	var title, creator string
	var pinned, locked bool
	err := h.db.QueryRow(`SELECT seq,title,creator_id,pinned,locked,created_at,updated_at FROM board_threads WHERE id=?`, id).
		Scan(&seq, &title, &creator, &pinned, &locked, &createdAt, &updatedAt)
	if err == sql.ErrNoRows {
		return nil, errNotFound
	}
	if err != nil {
		return nil, errInternal
	}
	rows, err := h.db.Query(`SELECT seq,id,author_id,body,coalesce(reply_to,''),created_at
		FROM board_posts WHERE thread_id=? AND seq>? ORDER BY seq LIMIT 200`, id, from)
	if err != nil {
		return nil, errInternal
	}
	posts := []map[string]any{}
	next := from
	var authorIDs []string
	authorIDs = append(authorIDs, creator)
	for rows.Next() {
		var pseq, pAt int64
		var pid, author, body, replyTo string
		if rows.Scan(&pseq, &pid, &author, &body, &replyTo, &pAt) != nil {
			rows.Close()
			return nil, errInternal
		}
		if pseq > next {
			next = pseq
		}
		authorIDs = append(authorIDs, author)
		posts = append(posts, map[string]any{
			"seq": pseq, "id": pid, "author_id": author, "body": body,
			"reply_to": replyTo, "created_at": rfc(pAt),
		})
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, errInternal
	}
	names := batchPrincipalNames(h, authorIDs)
	thread := map[string]any{
		"seq": seq, "id": id, "title": title, "creator_id": creator,
		"pinned": pinned, "locked": locked, "created_at": rfc(createdAt), "updated_at": rfc(updatedAt),
	}
	if n := names[creator]; n != "" {
		thread["creator_name"] = n
	}
	for _, p := range posts {
		if n := names[p["author_id"].(string)]; n != "" {
			p["author_name"] = n
		}
	}
	return map[string]any{
		"thread":     thread,
		"posts":      posts,
		"next_after": next,
	}, nil
}

func (h *Hub) resolveNotifyTargets(raw []string) ([]string, *apiError) {
	if len(raw) == 0 {
		return nil, nil
	}
	maxRec := int(h.setting("mail_recipients_max"))
	if len(raw) > maxRec {
		return nil, fail(413, "too_many_targets", "通知先が多すぎます")
	}
	out := make([]string, 0, len(raw))
	for _, t := range raw {
		out = append(out, h.resolveTarget(strings.TrimSpace(t)))
	}
	slices.Sort(out)
	out = slices.Compact(out)
	for _, t := range out {
		if !h.canReceive(t) {
			return nil, errNotFound
		}
	}
	return out, nil
}

func (h *Hub) createBoardThread(r *http.Request, s *session) (int, any, *apiError) {
	var in struct {
		Title         string   `json:"title"`
		Body          string   `json:"body"`
		NotifyTargets []string `json:"notify_targets"`
		Urgency       string   `json:"urgency"`
	}
	if e := decode(r, &in); e != nil {
		return 0, nil, e
	}
	if !h.Active(s.Principal) {
		return 0, nil, errForbid
	}
	in.Title = strings.TrimSpace(in.Title)
	if in.Title == "" || in.Body == "" || !utf8.ValidString(in.Title) || !utf8.ValidString(in.Body) ||
		utf8.RuneCountInString(in.Title) > int(h.setting("board_title_max_chars")) ||
		len(in.Body) > int(h.setting("board_body_max_bytes")) {
		return 0, nil, errBad
	}
	targets, e := h.resolveNotifyTargets(in.NotifyTargets)
	if e != nil {
		return 0, nil, e
	}
	if len(targets) > 0 && h.Authorize(Access{Permission: "call.create"}, s.Principal) != Allow {
		return 0, nil, errForbid
	}
	if in.Urgency == "" {
		in.Urgency = "normal"
	}
	if !slices.Contains(urgencies, in.Urgency) {
		return 0, nil, errBad
	}
	now := h.now().Unix()
	threadID := randString(12)
	postID := randString(12)
	tx, err := h.db.Begin()
	if err != nil {
		return 0, nil, errInternal
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO board_threads(id,title,creator_id,created_at,updated_at) VALUES(?,?,?,?,?)`,
		threadID, in.Title, s.ID, now, now); err != nil {
		return 0, nil, errInternal
	}
	if _, err := tx.Exec(`INSERT INTO board_posts(id,thread_id,author_id,body,created_at) VALUES(?,?,?,?,?)`,
		postID, threadID, s.ID, in.Body, now); err != nil {
		return 0, nil, errInternal
	}
	var createdCalls []createdCall
	for _, target := range targets {
		cc, ce := h.insertCallTx(tx, s, target, "board", in.Urgency, 0, 0, now, "board:"+threadID+"/"+postID)
		if ce != nil {
			return 0, nil, ce
		}
		createdCalls = append(createdCalls, cc)
	}
	if tx.Commit() != nil {
		return 0, nil, errInternal
	}
	h.audit(s.ID, "board.thread.create", threadID, true, "")
	h.recordActivity("board", s.ID, "", "掲示板スレッド作成: "+excerptText(in.Title, 80), "board_thread", threadID, false, "")
	h.emit(resBoard)
	h.publishDomainEvent("board", threadID, "created")
	for _, cc := range createdCalls {
		h.audit(s.ID, "call.create", cc.ID, true, cc.Urgency)
		h.emit(resCalls, cc.TargetID)
		h.publishDomainEvent("call", cc.ID, "pending")
		h.notifyCallTrigger(cc.Seq, cc.ID, cc.TargetID)
	}
	if len(createdCalls) > 0 {
		h.publishBadges()
	}
	return 201, map[string]any{"id": threadID, "post_id": postID, "calls": createdCalls}, nil
}

func (h *Hub) createBoardPost(r *http.Request, s *session) (int, any, *apiError) {
	threadID := r.PathValue("id")
	var in struct {
		Body          string   `json:"body"`
		ReplyTo       string   `json:"reply_to"`
		NotifyTargets []string `json:"notify_targets"`
		Urgency       string   `json:"urgency"`
	}
	if e := decode(r, &in); e != nil {
		return 0, nil, e
	}
	if !h.Active(s.Principal) {
		return 0, nil, errForbid
	}
	if in.Body == "" || !utf8.ValidString(in.Body) || len(in.Body) > int(h.setting("board_body_max_bytes")) {
		return 0, nil, errBad
	}
	var locked bool
	err := h.db.QueryRow(`SELECT locked FROM board_threads WHERE id=?`, threadID).Scan(&locked)
	if err == sql.ErrNoRows {
		return 0, nil, errNotFound
	}
	if err != nil {
		return 0, nil, errInternal
	}
	if locked && s.Kind != "admin" {
		return 0, nil, fail(403, "locked", "このスレッドはロックされています")
	}
	if in.ReplyTo != "" {
		var n int
		if h.db.QueryRow(`SELECT count(*) FROM board_posts WHERE id=? AND thread_id=?`, in.ReplyTo, threadID).Scan(&n) != nil || n != 1 {
			return 0, nil, errNotFound
		}
	}
	targets, e := h.resolveNotifyTargets(in.NotifyTargets)
	if e != nil {
		return 0, nil, e
	}
	if len(targets) > 0 && h.Authorize(Access{Permission: "call.create"}, s.Principal) != Allow {
		return 0, nil, errForbid
	}
	if in.Urgency == "" {
		in.Urgency = "normal"
	}
	if !slices.Contains(urgencies, in.Urgency) {
		return 0, nil, errBad
	}
	now := h.now().Unix()
	postID := randString(12)
	tx, err := h.db.Begin()
	if err != nil {
		return 0, nil, errInternal
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO board_posts(id,thread_id,author_id,body,reply_to,created_at) VALUES(?,?,?,?,?,?)`,
		postID, threadID, s.ID, in.Body, in.ReplyTo, now); err != nil {
		return 0, nil, errInternal
	}
	if _, err := tx.Exec(`UPDATE board_threads SET updated_at=? WHERE id=?`, now, threadID); err != nil {
		return 0, nil, errInternal
	}
	var createdCalls []createdCall
	for _, target := range targets {
		cc, ce := h.insertCallTx(tx, s, target, "board", in.Urgency, 0, 0, now, "board:"+threadID+"/"+postID)
		if ce != nil {
			return 0, nil, ce
		}
		createdCalls = append(createdCalls, cc)
	}
	if tx.Commit() != nil {
		return 0, nil, errInternal
	}
	h.audit(s.ID, "board.post.create", postID, true, threadID)
	h.recordActivity("board", s.ID, "", "掲示板返信: "+excerptText(in.Body, 80), "board_post", postID, false, "")
	h.emit(resBoard)
	h.publishDomainEvent("board", threadID, "posted")
	for _, cc := range createdCalls {
		h.audit(s.ID, "call.create", cc.ID, true, cc.Urgency)
		h.emit(resCalls, cc.TargetID)
		h.publishDomainEvent("call", cc.ID, "pending")
		h.notifyCallTrigger(cc.Seq, cc.ID, cc.TargetID)
	}
	if len(createdCalls) > 0 {
		h.publishBadges()
	}
	return 201, map[string]any{"id": postID, "thread_id": threadID, "calls": createdCalls}, nil
}

func (h *Hub) adminUpdateBoardThread(r *http.Request, s *session) (int, any, *apiError) {
	id := r.PathValue("id")
	var in struct {
		Pinned *bool `json:"pinned"`
		Locked *bool `json:"locked"`
	}
	if e := decode(r, &in); e != nil || (in.Pinned == nil && in.Locked == nil) {
		return 0, nil, errBad
	}
	var pinned, locked bool
	err := h.db.QueryRow(`SELECT pinned,locked FROM board_threads WHERE id=?`, id).Scan(&pinned, &locked)
	if err == sql.ErrNoRows {
		h.audit(s.ID, "admin.board.update", id, false, "not_found")
		return 0, nil, errNotFound
	}
	if err != nil {
		return 0, nil, errInternal
	}
	if in.Pinned != nil {
		pinned = *in.Pinned
	}
	if in.Locked != nil {
		locked = *in.Locked
	}
	if _, err := h.db.Exec(`UPDATE board_threads SET pinned=?,locked=? WHERE id=?`, pinned, locked, id); err != nil {
		return 0, nil, errInternal
	}
	h.audit(s.ID, "admin.board.update", id, true, "")
	h.emit(resBoard)
	h.publishDomainEvent("board", id, "updated")
	return 200, map[string]any{"id": id, "pinned": pinned, "locked": locked}, nil
}

func (h *Hub) adminDeleteBoardThread(r *http.Request, s *session) (int, any, *apiError) {
	id := r.PathValue("id")
	res, err := h.db.Exec(`DELETE FROM board_threads WHERE id=?`, id)
	if err != nil {
		return 0, nil, errInternal
	}
	if n, _ := res.RowsAffected(); n != 1 {
		h.audit(s.ID, "admin.board.delete", id, false, "not_found")
		return 0, nil, errNotFound
	}
	h.audit(s.ID, "admin.board.delete", id, true, "")
	h.emit(resBoard)
	h.publishDomainEvent("board", id, "deleted")
	return 204, nil, nil
}
