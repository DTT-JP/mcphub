// 共有ファイル(仕様7)。実体は data/files/ にIDで保存し、利用者の指定名はパスに使わない。
// 閲覧は file.read、アップロードは file.write、削除は file.delete。PCやフォルダを指定した付与は対象外。
package hub

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"hash/fnv"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

const partPattern = "PUT /api/v1/uploads/{id}/parts/{n}"

// download は wrap がファイル本体として返す。
type download struct {
	path, name, sha string
	at              time.Time
}

type upload struct {
	ID, Owner, Name, SHA   string
	Size, PartSize, Create int64
	Complete               bool
}

func (u upload) parts() int64 {
	if u.PartSize <= 0 {
		return 0
	}
	return (u.Size + u.PartSize - 1) / u.PartSize
}

func (h *Hub) filePath(id string) string { return filepath.Join(h.filesDir, id) }

// lockFile は同じファイルへの書き込み、確定、削除を直列化する。
func (h *Hub) lockFile(id string) func() {
	f := fnv.New32a()
	f.Write([]byte(id))
	m := &h.fileLocks[f.Sum32()%uint32(len(h.fileLocks))]
	m.Lock()
	return m.Unlock
}

// lockFiles は複数キーのストライプロックを重複排除・バケット番号昇順で取得する（自己/AB-BAデッドロック防止）。
func (h *Hub) lockFiles(ids ...string) func() {
	idxs := make([]uint32, 0, len(ids))
	for _, id := range ids {
		f := fnv.New32a()
		f.Write([]byte(id))
		idx := f.Sum32() % uint32(len(h.fileLocks))
		dup := false
		for _, prev := range idxs {
			if prev == idx {
				dup = true
				break
			}
		}
		if !dup {
			idxs = append(idxs, idx)
		}
	}
	for i := 1; i < len(idxs); i++ {
		for j := i; j > 0 && idxs[j] < idxs[j-1]; j-- {
			idxs[j], idxs[j-1] = idxs[j-1], idxs[j]
		}
	}
	for _, idx := range idxs {
		h.fileLocks[idx].Lock()
	}
	return func() {
		for i := len(idxs) - 1; i >= 0; i-- {
			h.fileLocks[idxs[i]].Unlock()
		}
	}
}

func (h *Hub) may(s *session, permission string) bool {
	return h.Authorize(Access{Permission: permission}, s.Principal) == Allow
}

func (h *Hub) getUpload(id string) (u upload, err error) {
	err = h.db.QueryRow(`SELECT id,owner_id,name,sha256,size,part_size,created_at,complete FROM files WHERE id=?`, id).
		Scan(&u.ID, &u.Owner, &u.Name, &u.SHA, &u.Size, &u.PartSize, &u.Create, &u.Complete)
	return
}

// ownUpload は自分が始めたアップロードだけを返す。権限は毎回確認する(緊急停止を効かせる)。
func (h *Hub) ownUpload(id string, s *session) (upload, *apiError) {
	if !h.may(s, "file.write") {
		if h.isStopped(s.Principal, Access{Permission: "file.write"}) {
			return upload{}, permissionStoppedError("file.write")
		}
		return upload{}, errForbid
	}
	u, err := h.getUpload(id)
	switch {
	case errors.Is(err, sql.ErrNoRows) || (err == nil && u.Owner != s.ID):
		return u, errNotFound
	case err != nil:
		return u, errInternal
	}
	return u, nil
}

func validName(s string) bool {
	return s != "" && s != "." && s != ".." && len(s) <= 255 && utf8.ValidString(s) &&
		!strings.ContainsAny(s, `/\`) && strings.IndexFunc(s, unicode.IsControl) < 0
}

func validSHA(s string) bool {
	b, err := hex.DecodeString(s)
	return err == nil && len(b) == sha256.Size
}

func (h *Hub) startUpload(r *http.Request, s *session) (int, any, *apiError) {
	var in struct {
		Name   string
		Size   *int64
		SHA256 string
	}
	if e := decode(r, &in); e != nil {
		return 0, nil, e
	}
	if !h.may(s, "file.write") {
		if h.isStopped(s.Principal, Access{Permission: "file.write"}) {
			return 0, nil, permissionStoppedError("file.write")
		}
		return 0, nil, errForbid
	}
	in.SHA256 = strings.ToLower(in.SHA256)
	if !validName(in.Name) || in.Size == nil || *in.Size < 0 || !validSHA(in.SHA256) {
		return 0, nil, errBad
	}
	full := fail(413, "storage_full", "共有ファイルの容量上限を超えます")
	limit, part := h.setting("shared_storage_max_bytes"), h.setting("upload_part_bytes")
	if *in.Size > limit {
		return 0, nil, full
	}
	id := randString(16)
	// 容量の確認と予約を1文で行う(未完了分も数える)
	res, err := h.db.Exec(`INSERT INTO files(id,owner_id,name,size,sha256,part_size,created_at)
		SELECT ?,?,?,?,?,?,? WHERE (SELECT coalesce(sum(size),0) FROM files)<=?`,
		id, s.ID, in.Name, *in.Size, in.SHA256, part, h.now().Unix(), limit-*in.Size)
	if err != nil {
		return 0, nil, errInternal
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return 0, nil, full
	}
	h.audit(s.ID, "file.upload.start", id, true, "")
	return 201, map[string]any{"upload_id": id, "part_size": part}, nil
}

// getUploadStatus は再開のために、受け取り済みの番号を返す。
func (h *Hub) getUploadStatus(r *http.Request, s *session) (int, any, *apiError) {
	u, e := h.ownUpload(r.PathValue("id"), s)
	if e != nil {
		return 0, nil, e
	}
	rows, err := h.db.Query(`SELECT n FROM upload_parts WHERE file_id=? ORDER BY n`, u.ID)
	if err != nil {
		return 0, nil, errInternal
	}
	defer rows.Close()
	parts := []int64{}
	for rows.Next() {
		var n int64
		if rows.Scan(&n) != nil {
			return 0, nil, errInternal
		}
		parts = append(parts, n)
	}
	if rows.Err() != nil {
		return 0, nil, errInternal
	}
	return 200, map[string]any{"upload_id": u.ID, "name": u.Name, "size": u.Size, "sha256": u.SHA,
		"part_size": u.PartSize, "parts": parts, "complete": u.Complete}, nil
}

func (h *Hub) putPart(r *http.Request, s *session) (int, any, *apiError) {
	u, e := h.ownUpload(r.PathValue("id"), s)
	if e != nil {
		return 0, nil, e
	}
	if u.Complete {
		return 0, nil, fail(409, "conflict", "確定済みです")
	}
	if u.PartSize <= 0 {
		return 0, nil, errBad
	}
	n, err := strconv.ParseInt(r.PathValue("n"), 10, 64)
	if err != nil || n < 1 || n > u.parts() {
		return 0, nil, errBad
	}
	offset := (n - 1) * u.PartSize
	want := min(u.PartSize, u.Size-offset)
	// いったん別ファイルに受けて、長さを確かめてから書き込む
	tmp, err := os.CreateTemp(h.filesDir, "part-*")
	if err != nil {
		return 0, nil, errInternal
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	got, err := io.Copy(tmp, io.LimitReader(r.Body, want+1))
	if err != nil || got != want {
		return 0, nil, fail(400, "bad_part", "分割データの長さが違います")
	}
	defer h.lockFile(u.ID)()
	if now, err := h.getUpload(u.ID); err != nil {
		return 0, nil, errNotFound
	} else if now.Complete {
		return 0, nil, fail(409, "conflict", "確定済みです")
	}
	// 書き込みの途中で失敗しても受け取り済みにならないよう、先に印を消す
	if _, err := h.db.Exec(`DELETE FROM upload_parts WHERE file_id=? AND n=?`, u.ID, n); err != nil {
		return 0, nil, errInternal
	}
	dst, err := os.OpenFile(h.filePath(u.ID), os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return 0, nil, errInternal
	}
	defer dst.Close()
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return 0, nil, errInternal
	}
	if _, err := io.Copy(io.NewOffsetWriter(dst, offset), tmp); err != nil || dst.Sync() != nil {
		return 0, nil, errInternal
	}
	if _, err := h.db.Exec(`INSERT INTO upload_parts(file_id,n) VALUES(?,?)`, u.ID, n); err != nil {
		return 0, nil, errInternal
	}
	return 204, nil, nil
}

func (h *Hub) completeUpload(r *http.Request, s *session) (int, any, *apiError) {
	var in struct{ SHA256 string }
	if e := decode(r, &in); e != nil {
		return 0, nil, e
	}
	id := r.PathValue("id")
	u0, e := h.ownUpload(id, s)
	if e != nil {
		return 0, nil, e
	}
	defer h.lockFiles(id, "name:"+u0.Name)()
	u, err := h.getUpload(id)
	if err != nil {
		return 0, nil, errNotFound
	}
	mismatch := fail(422, "hash_mismatch", "SHA-256が一致しません")
	if strings.ToLower(in.SHA256) != u.SHA {
		return 0, nil, mismatch
	}
	out := map[string]any{"id": u.ID, "name": u.Name, "size": u.Size, "sha256": u.SHA}
	if u.Complete { // 応答を受け取れなかった場合の再送
		return 201, out, nil
	}
	var n int64
	if h.db.QueryRow(`SELECT count(*) FROM upload_parts WHERE file_id=?`, id).Scan(&n) != nil {
		return 0, nil, errInternal
	}
	if n != u.parts() {
		return 0, nil, fail(409, "incomplete", "足りない分割があります")
	}
	f, err := os.OpenFile(h.filePath(id), os.O_CREATE|os.O_RDONLY, 0o600) // 0バイトはここで作る
	if err != nil {
		return 0, nil, errInternal
	}
	defer f.Close()
	sum := sha256.New()
	size, err := io.Copy(sum, f)
	if err != nil {
		return 0, nil, errInternal
	}
	if size != u.Size || hex.EncodeToString(sum.Sum(nil)) != u.SHA {
		return 0, nil, mismatch
	}
	tx, err := h.db.Begin()
	if err != nil {
		return 0, nil, errInternal
	}
	defer tx.Rollback()
	logicalID, version := id, int64(1)
	var prevID, prevLogical string
	var prevVer int64
	if err := tx.QueryRow(`SELECT id,coalesce(logical_id,id),coalesce(version,1) FROM files
		WHERE name=? AND complete=1 AND is_latest=1 AND id<>? ORDER BY version DESC LIMIT 1`, u.Name, id).
		Scan(&prevID, &prevLogical, &prevVer); err == nil {
		logicalID = prevLogical
		version = prevVer + 1
		if _, err := tx.Exec(`UPDATE files SET is_latest=0 WHERE id=?`, prevID); err != nil {
			return 0, nil, errInternal
		}
	}
	if _, err := tx.Exec(`UPDATE files SET complete=1,logical_id=?,version=?,is_latest=1 WHERE id=?`, logicalID, version, id); err != nil {
		return 0, nil, errInternal
	}
	for _, q := range []string{
		`INSERT INTO file_seq(file_id) VALUES(?)`, // 一覧の順は確定順
		`DELETE FROM upload_parts WHERE file_id=?`,
	} {
		if _, err := tx.Exec(q, id); err != nil {
			return 0, nil, errInternal
		}
	}
	if tx.Commit() != nil {
		return 0, nil, errInternal
	}
	h.audit(s.ID, "file.upload", id, true, "")
	h.recordActivity("file", s.ID, "", "共有ファイルアップロード: "+u.Name, "file", id, false, "")
	h.emit(resFiles)
	h.publishDomainEvent("file", id, "completed")
	return 201, out, nil
}

func (h *Hub) listFiles(r *http.Request, s *session) (int, any, *apiError) {
	p, e := h.parseListParams(r, "desc")
	if e != nil {
		return 0, nil, e
	}
	rq := r.URL.Query()
	includeHistory := rq.Get("include_history") == "1" || rq.Get("include_history") == "true"
	baseWhere := []string{"1=1"}
	baseArgs := []any{}
	p.applyCursorWhere("q.seq", "f.created_at", &baseWhere, &baseArgs)
	if v := strings.TrimSpace(rq.Get("owner")); v != "" {
		if !validateFilterText(v) {
			return 0, nil, errBad
		}
		baseWhere = append(baseWhere, "f.owner_id=?")
		baseArgs = append(baseArgs, v)
	}
	if v := strings.TrimSpace(rq.Get("tag")); v != "" {
		if !validateFilterText(v) {
			return 0, nil, errBad
		}
		like := likeContains(v)
		baseWhere = append(baseWhere, `f.name LIKE ? ESCAPE '\'`)
		baseArgs = append(baseArgs, like)
	}
	if p.Q != "" {
		like := likeContains(p.Q)
		baseWhere = append(baseWhere, `(f.name LIKE ? ESCAPE '\' OR f.owner_id LIKE ? ESCAPE '\')`)
		baseArgs = append(baseArgs, like, like)
	}
	if h.Authorize(Access{Permission: "file.read"}, s.Principal) == Allow {
		where := append([]string{}, baseWhere...)
		if !includeHistory {
			where = append(where, "f.is_latest=1")
		}
		args := append(append([]any{}, baseArgs...), p.Limit+1)
		rows, err := h.db.Query(`SELECT q.seq,f.id,f.owner_id,f.name,f.size,f.sha256,f.created_at,coalesce(f.logical_id,f.id),coalesce(f.version,1),coalesce(f.is_latest,1)
			FROM file_seq q JOIN files f ON f.id=q.file_id WHERE `+strings.Join(where, " AND ")+` ORDER BY `+p.orderSQL("q.seq")+` LIMIT ?`, args...)
		if err != nil {
			return 0, nil, errInternal
		}
		defer rows.Close()
		items := []map[string]any{}
		for rows.Next() {
			var seq, size, at, ver int64
			var id, owner, name, sha, logicalID string
			var isLatest bool
			if rows.Scan(&seq, &id, &owner, &name, &size, &sha, &at, &logicalID, &ver, &isLatest) != nil {
				return 0, nil, errInternal
			}
			items = append(items, map[string]any{
				"seq": seq, "cursor": encodeCursor(seq), "id": id, "owner_id": owner, "name": name,
				"size": size, "sha256": sha, "created_at": rfc(at),
				"logical_id": logicalID, "version": ver, "is_latest": isLatest,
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
		for _, it := range items {
			sq := it["seq"].(int64)
			if minSeq == 0 || sq < minSeq {
				minSeq = sq
			}
			if sq > maxSeq {
				maxSeq = sq
			}
		}
		return 200, listEnvelope(items, p, hasMore, minSeq, maxSeq), nil
	}
	// file.read がなくても、メールの添付として受け取ったファイルは一覧に出る。
	// 明示の拒否・緊急停止・無効化は received() が個別に効かせる。
	// まず全体として受け取った添付が存在するか(アクセス可否)を確認し、
	// フィルタ/カーソル結果が0件でも誤って403にしない。
	if !h.Active(s.Principal) {
		return 0, nil, errForbid
	}
	var stopN int
	if h.db.QueryRow(`SELECT count(*) FROM stops WHERE scope='permission' AND target='file.read'`).Scan(&stopN) != nil || stopN > 0 {
		return 0, nil, permissionStoppedError("file.read")
	}
	if eff := h.match(s.Principal, "file.read", Access{Permission: "file.read"}).effect; eff != "" && eff != "allow" {
		return 0, nil, errForbid
	}
	var totalAtt int64
	if err := h.db.QueryRow(`SELECT count(*) FROM file_seq q JOIN files f ON f.id=q.file_id
		JOIN mail_attachments a ON a.file_id=f.id
		JOIN mail_recipients mr ON mr.mail_id=a.mail_id
		WHERE f.complete=1 AND mr.principal_id=?`, s.ID).Scan(&totalAtt); err != nil {
		return 0, nil, errInternal
	}
	if totalAtt == 0 {
		return 0, nil, errForbid
	}
	// 添付フォールバックでは受け取った旧版も隠さないよう is_latest=1 を掛けない
	attWhere := append([]string{"f.complete=1", "mr.principal_id=?"}, baseWhere...)
	attArgs := append([]any{s.ID}, baseArgs...)
	attArgs = append(attArgs, p.Limit+1)
	rows, err := h.db.Query(`SELECT q.seq,f.id,f.owner_id,f.name,f.size,f.sha256,f.created_at,coalesce(f.logical_id,f.id),coalesce(f.version,1),coalesce(f.is_latest,1)
		FROM file_seq q JOIN files f ON f.id=q.file_id
		JOIN mail_attachments a ON a.file_id=f.id
		JOIN mail_recipients mr ON mr.mail_id=a.mail_id
		WHERE `+strings.Join(attWhere, " AND ")+` GROUP BY q.seq ORDER BY `+p.orderSQL("q.seq")+` LIMIT ?`, attArgs...)
	if err != nil {
		return 0, nil, errInternal
	}
	defer rows.Close()
	items := []map[string]any{}
	for rows.Next() {
		var seq, size, at, ver int64
		var id, owner, name, sha, logicalID string
		var isLatest bool
		if rows.Scan(&seq, &id, &owner, &name, &size, &sha, &at, &logicalID, &ver, &isLatest) != nil {
			return 0, nil, errInternal
		}
		items = append(items, map[string]any{
			"seq": seq, "cursor": encodeCursor(seq), "id": id, "owner_id": owner, "name": name,
			"size": size, "sha256": sha, "created_at": rfc(at),
			"logical_id": logicalID, "version": ver, "is_latest": isLatest,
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
	for _, it := range items {
		sq := it["seq"].(int64)
		if minSeq == 0 || sq < minSeq {
			minSeq = sq
		}
		if sq > maxSeq {
			maxSeq = sq
		}
	}
	return 200, listEnvelope(items, p, hasMore, minSeq, maxSeq), nil
}

// readable は確定済みで、読める権限があるファイルだけを返す。どちらでもなければ404。
func (h *Hub) readable(id string, s *session) (upload, *apiError) {
	u, err := h.getUpload(id)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return u, errInternal
	}
	if err != nil || !u.Complete || !(h.may(s, "file.read") || h.received(s.Principal, id)) {
		return u, errNotFound
	}
	return u, nil
}

// received は添付を受け取った相手か。明示の拒否、緊急停止、無効化は効かせる。
func (h *Hub) received(p Principal, file string) bool {
	var n int
	if h.db.QueryRow(`SELECT count(*) FROM mail_attachments a JOIN mail_recipients r ON r.mail_id=a.mail_id
		WHERE a.file_id=? AND r.principal_id=?`, file, p.ID).Scan(&n) != nil || n == 0 || !h.Active(p) {
		return false
	}
	if h.db.QueryRow(`SELECT count(*) FROM stops WHERE scope='permission' AND target='file.read'`).Scan(&n) != nil || n > 0 {
		return false
	}
	effect := h.match(p, "file.read", Access{Permission: "file.read"}).effect
	return effect == "" || effect == "allow"
}

func (h *Hub) getFile(r *http.Request, s *session) (int, any, *apiError) {
	u, e := h.readable(r.PathValue("id"), s)
	if e != nil {
		return 0, nil, e
	}
	h.audit(s.ID, "file.download", u.ID, true, "")
	return 200, download{h.filePath(u.ID), u.Name, u.SHA, time.Unix(u.Create, 0)}, nil
}

func (h *Hub) deleteFile(r *http.Request, s *session) (int, any, *apiError) {
	id := r.PathValue("id")
	d := h.Authorize(Access{Permission: "file.delete"}, s.Principal)
	u, err := h.getUpload(id)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, nil, errInternal
	}
	visible := err == nil && u.Complete && h.may(s, "file.read")
	switch {
	case d == Deny && visible:
		if h.isStopped(s.Principal, Access{Permission: "file.delete"}) {
			return 0, nil, permissionStoppedError("file.delete")
		}
		return 0, nil, errForbid
	case d == Deny || err != nil || !u.Complete:
		return 0, nil, errNotFound
	case d == NeedApproval && !h.approved(s.ID, "", Access{Permission: "file.delete"}):
		approval, err := h.requestApproval(s.ID, pending{Permission: "file.delete", File: id, Summary: "共有ファイルの削除: " + u.Name})
		if err != nil {
			return 0, nil, errInternal
		}
		return 202, map[string]any{"approval_id": approval}, nil
	}
	if h.removeFile(id) != nil {
		return 0, nil, errInternal
	}
	h.audit(s.ID, "file.delete", id, true, "")
	h.recordActivity("file", s.ID, "", "共有ファイル削除: "+u.Name, "file", id, true, "file_deleted")
	h.emit(resFiles)
	h.publishDomainEvent("file", id, "deleted")
	return 204, nil, nil
}

func (h *Hub) removeFile(id string) error {
	defer h.lockFile(id)()
	tx, err := h.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var logicalID string
	var wasLatest bool
	_ = tx.QueryRow(`SELECT coalesce(logical_id,id),coalesce(is_latest,1) FROM files WHERE id=?`, id).Scan(&logicalID, &wasLatest)
	for _, q := range []string{
		`DELETE FROM upload_parts WHERE file_id=?`,
		`DELETE FROM file_seq WHERE file_id=?`,
		`DELETE FROM mail_attachments WHERE file_id=?`,
		`DELETE FROM files WHERE id=?`,
	} {
		if _, err := tx.Exec(q, id); err != nil {
			return err
		}
	}
	if wasLatest && logicalID != "" {
		var nextID string
		if err := tx.QueryRow(`SELECT id FROM files WHERE logical_id=? AND complete=1 ORDER BY version DESC LIMIT 1`, logicalID).Scan(&nextID); err == nil {
			_, _ = tx.Exec(`UPDATE files SET is_latest=1 WHERE id=?`, nextID)
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if err := os.Remove(h.filePath(id)); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// cleanupUploads は放置された未完了のアップロードと、受信途中の一時ファイルを消す。
func (h *Hub) cleanupUploads() {
	old := h.now().Add(-time.Duration(h.setting("upload_expire_hours")) * time.Hour)
	rows, err := h.db.Query(`SELECT id FROM files WHERE complete=0 AND created_at<?`, old.Unix())
	if err != nil {
		return
	}
	var ids []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	rows.Close() // 接続は1本なので、閉じてから削除する
	for _, id := range ids {
		h.removeFile(id)
	}
	tmp, _ := filepath.Glob(filepath.Join(h.filesDir, "part-*"))
	for _, p := range tmp {
		if i, err := os.Stat(p); err == nil && i.ModTime().Before(old) {
			os.Remove(p)
		}
	}
}

type fileLocks = [32]sync.Mutex

// listFileVersions は同じ論理ファイルの版履歴を新しい順で返す。
func (h *Hub) listFileVersions(r *http.Request, s *session) (int, any, *apiError) {
	id := r.PathValue("id")
	if _, e := h.readable(id, s); e != nil {
		return 0, nil, e
	}
	var logicalID string
	if err := h.db.QueryRow(`SELECT coalesce(logical_id,id) FROM files WHERE id=?`, id).Scan(&logicalID); err != nil {
		return 0, nil, errNotFound
	}
	rows, err := h.db.Query(`SELECT id,owner_id,name,size,sha256,created_at,coalesce(logical_id,id),coalesce(version,1),coalesce(is_latest,1)
		FROM files WHERE logical_id=? AND complete=1 ORDER BY version DESC LIMIT 200`, logicalID)
	if err != nil {
		return 0, nil, errInternal
	}
	type verRow struct {
		fid, owner, name, sha, lid string
		size, at, ver              int64
		isLatest                   bool
	}
	var fetched []verRow
	for rows.Next() {
		var v verRow
		if rows.Scan(&v.fid, &v.owner, &v.name, &v.size, &v.sha, &v.at, &v.lid, &v.ver, &v.isLatest) != nil {
			rows.Close()
			return 0, nil, errInternal
		}
		fetched = append(fetched, v)
	}
	rowsErr := rows.Err()
	rows.Close() // 接続は1本なので、h.received を呼ぶ前に閉じる
	if rowsErr != nil {
		return 0, nil, errInternal
	}
	canReadAll := h.may(s, "file.read")
	items := []map[string]any{}
	for _, v := range fetched {
		if !canReadAll && !h.received(s.Principal, v.fid) {
			continue
		}
		items = append(items, map[string]any{
			"id": v.fid, "owner_id": v.owner, "name": v.name, "size": v.size, "sha256": v.sha,
			"created_at": rfc(v.at), "logical_id": v.lid, "version": v.ver, "is_latest": v.isLatest,
		})
	}
	return 200, map[string]any{"logical_id": logicalID, "items": items}, nil
}

// writeTextFile は共有テキストファイルを Hub 上で直接作成・上書き・追記する(版管理付き)。
func (h *Hub) writeTextFile(r *http.Request, s *session) (int, any, *apiError) {
	var in struct {
		Name    string `json:"name"`
		Content string `json:"content"`
		Mode    string `json:"mode"`
		IfMatch string `json:"if_match"`
	}
	if e := decode(r, &in); e != nil {
		return 0, nil, e
	}
	if !h.may(s, "file.write") {
		return 0, nil, errForbid
	}
	if !validName(in.Name) || !utf8.ValidString(in.Content) {
		return 0, nil, errBad
	}
	if in.Mode == "" {
		in.Mode = "overwrite"
	}
	if in.Mode != "create" && in.Mode != "overwrite" && in.Mode != "append" {
		return 0, nil, errBad
	}
	return h.saveTextVersion(s, in.Name, in.Content, in.Mode, in.IfMatch)
}

// updateTextFile は既存共有ファイルIDを指定して新版のテキストを書き込む(上書き/追記)。
func (h *Hub) updateTextFile(r *http.Request, s *session) (int, any, *apiError) {
	id := r.PathValue("id")
	var in struct {
		Content string `json:"content"`
		Mode    string `json:"mode"`
		IfMatch string `json:"if_match"`
	}
	if e := decode(r, &in); e != nil {
		return 0, nil, e
	}
	if !h.may(s, "file.write") {
		return 0, nil, errForbid
	}
	if !utf8.ValidString(in.Content) {
		return 0, nil, errBad
	}
	if in.Mode == "" {
		in.Mode = "overwrite"
	}
	if in.Mode != "overwrite" && in.Mode != "append" {
		return 0, nil, errBad
	}
	u, e := h.readable(id, s)
	if e != nil {
		return 0, nil, e
	}
	ifMatch := in.IfMatch
	if ifMatch == "" {
		ifMatch = r.Header.Get("If-Match")
	}
	return h.saveTextVersion(s, u.Name, in.Content, in.Mode, ifMatch)
}

func (h *Hub) saveTextVersion(s *session, name, content, mode, ifMatch string) (int, any, *apiError) {
	defer h.lockFile("name:" + name)()
	maxText := h.setting("shared_text_max_bytes")
	limit := h.setting("shared_storage_max_bytes")

	var prevID, prevLogical, prevSHA string
	var prevVer int64
	err := h.db.QueryRow(`SELECT id,coalesce(logical_id,id),coalesce(version,1),sha256 FROM files
		WHERE name=? AND complete=1 AND is_latest=1 ORDER BY version DESC LIMIT 1`, name).
		Scan(&prevID, &prevLogical, &prevVer, &prevSHA)
	exists := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, nil, errInternal
	}
	if mode == "create" && exists {
		return 0, nil, fail(409, "conflict", "同名のファイルが既に存在します")
	}
	if ifMatch != "" {
		want := strings.ToLower(strings.Trim(ifMatch, `"`))
		if !validSHA(want) {
			return 0, nil, errBad
		}
		if !exists || want != strings.ToLower(prevSHA) {
			return 0, nil, fail(412, "precondition_failed", "現在の版が一致しません")
		}
	}
	if (mode == "append" || mode == "overwrite") && exists {
		if !h.may(s, "file.read") {
			return 0, nil, errForbid
		}
	}
	data := []byte(content)
	if mode == "append" && exists {
		oldBytes, err := os.ReadFile(h.filePath(prevID))
		if err != nil {
			return 0, nil, errInternal
		}
		if int64(len(oldBytes))+int64(len(data)) > maxText {
			return 0, nil, fail(413, "too_large", "テキストファイルの上限を超えます")
		}
		data = append(oldBytes, data...)
	} else if int64(len(data)) > maxText {
		return 0, nil, fail(413, "too_large", "テキストファイルの上限を超えます")
	}
	sum := sha256.Sum256(data)
	shaHex := hex.EncodeToString(sum[:])
	newID := randString(16)
	newSize := int64(len(data))
	logicalID, version := newID, int64(1)
	if exists {
		logicalID = prevLogical
		version = prevVer + 1
	}

	tmp, err := os.CreateTemp(h.filesDir, "text-*")
	if err != nil {
		return 0, nil, errInternal
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmpPath)
		return 0, nil, errInternal
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		os.Remove(tmpPath)
		return 0, nil, errInternal
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpPath)
		return 0, nil, errInternal
	}
	finalPath := h.filePath(newID)
	if err := os.Rename(tmpPath, finalPath); err != nil {
		os.Remove(tmpPath)
		return 0, nil, errInternal
	}

	now := h.now().Unix()
	tx, err := h.db.Begin()
	if err != nil {
		os.Remove(finalPath)
		return 0, nil, errInternal
	}
	defer tx.Rollback()
	if exists {
		if _, err := tx.Exec(`UPDATE files SET is_latest=0 WHERE id=?`, prevID); err != nil {
			os.Remove(finalPath)
			return 0, nil, errInternal
		}
	}
	res, err := tx.Exec(`INSERT INTO files(id,owner_id,name,size,sha256,complete,created_at,part_size,logical_id,version,is_latest)
		SELECT ?,?,?,?,?,1,?,0,?,?,1 WHERE (SELECT coalesce(sum(size),0) FROM files)<=?`,
		newID, s.ID, name, newSize, shaHex, now, logicalID, version, limit-newSize)
	if err != nil {
		os.Remove(finalPath)
		return 0, nil, errInternal
	}
	if n, _ := res.RowsAffected(); n != 1 {
		os.Remove(finalPath)
		return 0, nil, fail(413, "storage_full", "共有ファイルの容量上限を超えます")
	}
	if _, err := tx.Exec(`INSERT INTO file_seq(file_id) VALUES(?)`, newID); err != nil {
		os.Remove(finalPath)
		return 0, nil, errInternal
	}
	if tx.Commit() != nil {
		os.Remove(finalPath)
		return 0, nil, errInternal
	}
	h.audit(s.ID, "file.text."+mode, newID, true, "")
	h.recordActivity("file", s.ID, "", "共有テキスト("+mode+"): "+name, "file", newID, false, "")
	h.emit(resFiles)
	h.publishDomainEvent("file", newID, "updated")
	return 201, map[string]any{
		"id": newID, "name": name, "size": newSize, "sha256": shaHex,
		"logical_id": logicalID, "version": version, "is_latest": true, "created_at": rfc(now),
	}, nil
}
