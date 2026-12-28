package hub

import "testing"

func TestBoardReadsRoutesAndUnreadCounts(t *testing.T) {
	e := newEnv(t)
	a := e.principal("br-a", "ai")
	b := e.principal("br-b", "ai")
	aTok, bTok := e.token(a), e.token(b)

	th := e.want(201, "POST", "/api/v1/board/threads", aTok, `{"title":"未読テスト","body":"最初の投稿"}`)
	tid, pid := th["id"].(string), th["post_id"].(string)
	e.want(201, "POST", "/api/v1/board/threads/"+tid+"/posts", bTok, `{"body":"返信"}`)

	unread := func(tok string) float64 {
		br := e.want(200, "GET", "/api/v1/briefing", tok, "")
		v, _ := br["unread_threads"].(float64)
		return v
	}
	if got := unread(bTok); got != 1 {
		t.Fatalf("b unread_threads = %v, want 1", got)
	}
	// badges にも unread_threads が出る (admin はまだ読んでいない)
	bg := e.want(200, "GET", "/api/admin/badges", e.admin, "")
	if bg["unread_threads"] != float64(1) {
		t.Fatalf("badges unread_threads = %v, want 1", bg["unread_threads"])
	}

	// POST /api/v1/board/threads/{id}/read で既読になる
	rd := e.want(200, "POST", "/api/v1/board/threads/"+tid+"/read", bTok, `{}`)
	if rd["thread_id"] != tid || rd["last_read_seq"] == nil {
		t.Fatalf("read response = %#v", rd)
	}
	if got := unread(bTok); got != 0 {
		t.Fatalf("after /read unread_threads = %v, want 0", got)
	}

	// 新しい投稿で再び未読 → GET スレッドで既読になる
	e.want(201, "POST", "/api/v1/board/threads/"+tid+"/posts", aTok, `{"body":"新着"}`)
	if got := unread(bTok); got != 1 {
		t.Fatalf("after new post unread_threads = %v, want 1", got)
	}
	e.want(200, "GET", "/api/v1/board/threads/"+tid, bTok, "")
	if got := unread(bTok); got != 0 {
		t.Fatalf("after GET thread unread_threads = %v, want 0", got)
	}
	// admin が管理画面で開いても既読になる
	e.want(200, "GET", "/api/admin/board/threads/"+tid, e.admin, "")
	bg = e.want(200, "GET", "/api/admin/badges", e.admin, "")
	if bg["unread_threads"] != float64(0) {
		t.Fatalf("after admin open badges unread_threads = %v, want 0", bg["unread_threads"])
	}

	// 入力検証
	if code, _ := e.call("POST", "/api/v1/board/threads/"+tid+"/read", bTok, `{"last_read_seq":-1}`); code != 400 {
		t.Errorf("negative last_read_seq = %d, want 400", code)
	}
	if code, _ := e.call("POST", "/api/v1/board/threads/"+tid+"/read", bTok, `{"last_read_seq":"x"}`); code != 400 {
		t.Errorf("malformed read body = %d, want 400", code)
	}
	if code, _ := e.call("POST", "/api/v1/board/threads/"+tid+"/read", bTok, `{bad`); code != 400 {
		t.Errorf("broken JSON read body = %d, want 400", code)
	}
	if code, _ := e.call("POST", "/api/v1/board/threads/nope/read", bTok, `{}`); code != 404 {
		t.Errorf("unknown thread /read = %d, want 404", code)
	}

	// DELETE /api/admin/board/posts/{id}: admin のみ、2回目は 404
	if code, _ := e.call("DELETE", "/api/admin/board/posts/"+pid, aTok, ""); code != 403 {
		t.Errorf("AI delete post = %d, want 403", code)
	}
	e.want(204, "DELETE", "/api/admin/board/posts/"+pid, e.admin, "")
	e.want(404, "DELETE", "/api/admin/board/posts/"+pid, e.admin, "")
}
