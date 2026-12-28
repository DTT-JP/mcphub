// 共有ファイルとPCの間の直接転送(ストリーム)。JSON/base64を経由させない。
//   - PC→Hub (file_push): ジョブを実行したエージェントが PUT /agent/v1/jobs/{id}/content で本文を流す
//   - Hub→PC (file_pull): エージェントが GET /agent/v1/jobs/{id}/content で本文を取る
//
// どちらも端末トークン + ジョブの紐付け + 権限の再確認 + サイズ上限 + SHA-256照合で守る。
package hub

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"database/sql"
)

const agentContentPattern = "/agent/v1/jobs/{id}/content"

type transfer struct {
	Job, Kind, Requester, Device, Path, Name, FileID, SHA string
	Size                                                  int64
	Received                                              int
}

func (h *Hub) getTransfer(job string) (transfer, error) {
	var t transfer
	var name, fileID, sha sql.NullString
	err := h.db.QueryRow(`SELECT job_id,kind,requester_id,device_id,path,coalesce(name,''),coalesce(file_id,''),
		coalesce(sha256,''),size,received FROM transfers WHERE job_id=?`, job).
		Scan(&t.Job, &t.Kind, &t.Requester, &t.Device, &t.Path, &name, &fileID, &sha, &t.Size, &t.Received)
	t.Name, t.FileID, t.SHA = name.String, fileID.String, sha.String
	return t, err
}

func (h *Hub) xferPath(job string) string { return filepath.Join(h.filesDir, "xfer-"+job) }

// dropTransferFile は転送途中の一時ファイルを消す。
func (h *Hub) dropTransferFile(job string) {
	if job == "" || strings.ContainsAny(job, "/\\.\x00") {
		return
	}
	os.Remove(h.xferPath(job))
}

// cleanTransferFiles は終わったジョブの一時ファイルと、古い孤立ファイルを片付ける。
func (h *Hub) cleanTransferFiles() {
	rows, err := h.db.Query(`SELECT t.job_id FROM transfers t LEFT JOIN jobs j ON j.id=t.job_id
		WHERE j.id IS NULL OR j.state NOT IN('queued','running','awaiting_approval')`)
	if err == nil {
		var jobs []string
		for rows.Next() {
			var id string
			if rows.Scan(&id) == nil {
				jobs = append(jobs, id)
			}
		}
		rows.Close()
		for _, id := range jobs {
			h.dropTransferFile(id)
		}
	}
	old := h.now().Add(-time.Duration(h.setting("upload_expire_hours")) * time.Hour)
	tmp, _ := filepath.Glob(filepath.Join(h.filesDir, "xfer-*"))
	for _, p := range tmp {
		if i, err := os.Stat(p); err == nil && i.ModTime().Before(old) {
			os.Remove(p)
		}
	}
}

// transferAllowed は実行中の転送ジョブについて、依頼者の権限と停止状態を確認し直す。
func (h *Hub) transferAllowed(job, device string) (requester string, ok bool) {
	var args string
	if h.db.QueryRow(`SELECT requester_id,args FROM jobs WHERE id=? AND device_id=?`, job, device).Scan(&requester, &args) != nil {
		return "", false
	}
	var a jobArgs
	if json.Unmarshal([]byte(args), &a) != nil {
		return requester, false
	}
	var p Principal
	if h.db.QueryRow(`SELECT id,name,kind,disabled FROM principals WHERE id=?`, requester).
		Scan(&p.ID, &p.Name, &p.Kind, &p.Disabled) != nil {
		return requester, false
	}
	ok, _ = h.evaluate(p, job, false, a.Access...)
	return requester, ok && !h.stopped(device)
}

func (h *Hub) filePush(r *http.Request, s *session) (int, any, *apiError) {
	dev, e := h.visibleDevice(r, s)
	if e != nil {
		return 0, nil, e
	}
	var in struct{ Path, Name string }
	if e := decode(r, &in); e != nil {
		return 0, nil, e
	}
	path, ok := devicePath(in.Path)
	if !ok {
		return 0, nil, errBad
	}
	name := in.Name
	if name == "" {
		name = path[strings.LastIndex(path, "/")+1:]
	}
	if !validName(name) {
		return 0, nil, errBad
	}
	access := []Access{{Permission: "file.write"}, {Permission: "file.read", DeviceID: dev, Path: path}}
	args := map[string]any{"path": path, "max_bytes": h.setting("transfer_max_bytes")}
	id, state, approval, e := h.submit(s, dev, "file_push", "PCから共有ファイルへ: "+path, args,
		h.setting("job_timeout_default_sec"), access...)
	if e != nil {
		return 0, nil, e
	}
	if _, err := h.db.Exec(`INSERT INTO transfers(job_id,kind,requester_id,device_id,path,name,created_at) VALUES(?,?,?,?,?,?,?)`,
		id, "push", s.ID, dev, path, name, h.now().Unix()); err != nil {
		h.db.Exec(`UPDATE jobs SET state='cancelled',updated_at=? WHERE id=?`, h.now().Unix(), id)
		return 0, nil, errInternal
	}
	h.publishDomainEvent("transfer", id, "created")
	return 202, map[string]any{"job_id": id, "state": state, "approval_id": approval}, nil
}

func (h *Hub) filePull(r *http.Request, s *session) (int, any, *apiError) {
	dev, e := h.visibleDevice(r, s)
	if e != nil {
		return 0, nil, e
	}
	var in struct {
		FileID  string `json:"file_id"`
		Path    string
		IfMatch string `json:"if_match"`
		WaitSec int64  `json:"wait_sec"`
	}
	if e := decode(r, &in); e != nil {
		return 0, nil, e
	}
	path, ok := devicePath(in.Path)
	if !ok {
		return 0, nil, errBad
	}
	in.IfMatch = strings.ToLower(strings.Trim(in.IfMatch, `"`))
	if in.IfMatch != "" && !validSHA(in.IfMatch) {
		return 0, nil, errBad
	}
	// 添付を受け取った相手は file.read がなくても読める(readable がその規則を持つ)
	u, e := h.readable(in.FileID, s)
	if e != nil {
		return 0, nil, e
	}
	if u.Size > h.setting("transfer_max_bytes") {
		return 0, nil, fail(413, "too_large", "転送の上限を超えます")
	}
	access := []Access{{Permission: "file.write", DeviceID: dev, Path: path}}
	args := map[string]any{"path": path, "if_match": in.IfMatch, "size": u.Size, "sha256": u.SHA,
		"max_bytes": h.setting("transfer_max_bytes")}
	id, state, approval, e := h.submit(s, dev, "file_pull", "共有ファイルをPCへ: "+u.Name, args,
		h.setting("job_timeout_default_sec"), access...)
	if e != nil {
		return 0, nil, e
	}
	if _, err := h.db.Exec(`INSERT INTO transfers(job_id,kind,requester_id,device_id,path,name,file_id,size,sha256,created_at) VALUES(?,?,?,?,?,?,?,?,?,?)`,
		id, "pull", s.ID, dev, path, u.Name, u.ID, u.Size, u.SHA, h.now().Unix()); err != nil {
		h.db.Exec(`UPDATE jobs SET state='cancelled',updated_at=? WHERE id=?`, h.now().Unix(), id)
		return 0, nil, errInternal
	}
	h.publishDomainEvent("transfer", id, "created")
	return 202, map[string]any{"job_id": id, "state": state, "approval_id": approval}, nil
}

// agentPushContent は file_push の本文(生のバイト列)を PC から受けて一時ファイルへ流す。
func (h *Hub) agentPushContent(r *http.Request, s *session) (int, any, *apiError) {
	id := r.PathValue("id")
	var kind, state string
	if h.db.QueryRow(`SELECT kind,state FROM jobs WHERE id=? AND device_id=?`, id, s.ID).Scan(&kind, &state) != nil {
		return 0, nil, errNotFound
	}
	if kind != "file_push" {
		return 0, nil, fail(409, "conflict", "このジョブは転送ではありません")
	}
	if state != "running" {
		return 0, nil, fail(409, "conflict", "実行中ではありません")
	}
	if _, ok := h.transferAllowed(id, s.ID); !ok {
		return 0, nil, errForbid
	}
	t, err := h.getTransfer(id)
	if err != nil {
		return 0, nil, errNotFound
	}
	if t.Received != 0 {
		return 0, nil, fail(409, "conflict", "受信済みです")
	}
	maxBytes := h.setting("transfer_max_bytes")
	if r.ContentLength > maxBytes {
		return 0, nil, fail(413, "too_large", "大きすぎます")
	}
	f, err := os.OpenFile(h.xferPath(id), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		if os.IsExist(err) {
			return 0, nil, fail(409, "conflict", "受信中です")
		}
		return 0, nil, errInternal
	}
	hsh := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(f, hsh), io.LimitReader(r.Body, maxBytes+1))
	if syncErr := f.Sync(); copyErr == nil {
		copyErr = syncErr
	}
	if closeErr := f.Close(); copyErr == nil {
		copyErr = closeErr
	}
	if copyErr != nil {
		os.Remove(h.xferPath(id))
		return 0, nil, fail(400, "bad_request", "本文を受信できません")
	}
	if n > maxBytes {
		os.Remove(h.xferPath(id))
		return 0, nil, fail(413, "too_large", "大きすぎます")
	}
	if r.ContentLength >= 0 && r.ContentLength != n {
		os.Remove(h.xferPath(id))
		return 0, nil, fail(400, "bad_request", "長さが一致しません")
	}
	sum := hex.EncodeToString(hsh.Sum(nil))
	res, err := h.db.Exec(`UPDATE transfers SET received=1,size=?,sha256=? WHERE job_id=? AND received=0`, n, sum, id)
	if err != nil {
		os.Remove(h.xferPath(id))
		return 0, nil, errInternal
	}
	if k, _ := res.RowsAffected(); k != 1 {
		os.Remove(h.xferPath(id))
		return 0, nil, fail(409, "conflict", "受信済みです")
	}
	h.publishDomainEvent("transfer", id, "received")
	return 204, nil, nil
}

// agentPullContent は file_pull の本文をエージェントへ流す。
func (h *Hub) agentPullContent(r *http.Request, s *session) (int, any, *apiError) {
	id := r.PathValue("id")
	var kind, state string
	if h.db.QueryRow(`SELECT kind,state FROM jobs WHERE id=? AND device_id=?`, id, s.ID).Scan(&kind, &state) != nil {
		return 0, nil, errNotFound
	}
	if kind != "file_pull" {
		return 0, nil, fail(409, "conflict", "このジョブは転送ではありません")
	}
	if state != "running" {
		return 0, nil, fail(409, "conflict", "実行中ではありません")
	}
	if _, ok := h.transferAllowed(id, s.ID); !ok {
		return 0, nil, errForbid
	}
	t, err := h.getTransfer(id)
	if err != nil || t.FileID == "" {
		return 0, nil, errNotFound
	}
	u, err := h.getUpload(t.FileID)
	if err != nil || !u.Complete {
		return 0, nil, errNotFound
	}
	return 200, download{h.filePath(u.ID), u.Name, u.SHA, time.Unix(u.Create, 0)}, nil
}

// finishTransfer は転送ジョブが succeeded を報告したときに、照合・確定を行う。
// 返り値の state が succeeded でなければ、jobEvent が失敗として記録する。
func (h *Hub) finishTransfer(job, kind, requester string, reported []byte) (string, string) {
	t, err := h.getTransfer(job)
	if err != nil {
		return "failed", "転送の記録がありません"
	}
	var rep struct {
		SHA256 string `json:"sha256"`
		Size   int64  `json:"size"`
	}
	if json.Unmarshal(reported, &rep) != nil {
		return "failed", "エージェントの報告が不正です"
	}
	rep.SHA256 = strings.ToLower(rep.SHA256)
	if kind == "file_push" {
		if t.Received != 1 {
			return "failed", "本文が届いていません"
		}
		if rep.Size != t.Size || rep.SHA256 != t.SHA {
			h.dropTransferFile(job)
			return "failed", "SHA-256かサイズが一致しません"
		}
		id := randString(16)
		defer h.lockFile("name:" + t.Name)()
		limit := h.setting("shared_storage_max_bytes")
		if err := os.Rename(h.xferPath(job), h.filePath(id)); err != nil {
			return "failed", "保存できません"
		}
		tx, err := h.db.Begin()
		if err != nil {
			os.Remove(h.filePath(id))
			return "failed", "保存できません"
		}
		defer tx.Rollback()
		var used int64
		if err := tx.QueryRow(`SELECT coalesce(sum(size),0) FROM files`).Scan(&used); err != nil {
			os.Remove(h.filePath(id))
			return "failed", "保存できません"
		}
		if limit > 0 && (t.Size > limit || used > limit-t.Size) {
			os.Remove(h.filePath(id))
			return "failed", "共有ストレージの容量を超えます"
		}
		logicalID, version := id, int64(1)
		var prevID, prevLogical string
		var prevVer int64
		if err := tx.QueryRow(`SELECT id,coalesce(logical_id,id),coalesce(version,1) FROM files
			WHERE name=? AND complete=1 AND is_latest=1 ORDER BY version DESC LIMIT 1`, t.Name).
			Scan(&prevID, &prevLogical, &prevVer); err == nil {
			logicalID = prevLogical
			version = prevVer + 1
			if _, err := tx.Exec(`UPDATE files SET is_latest=0 WHERE id=?`, prevID); err != nil {
				os.Remove(h.filePath(id))
				return "failed", "保存できません"
			}
		}
		now := h.now().Unix()
		for i, q := range []string{
			`INSERT INTO files(id,owner_id,name,size,sha256,part_size,complete,logical_id,version,is_latest,created_at) VALUES(?,?,?,?,?,0,1,?,?,1,?)`,
			`INSERT INTO file_seq(file_id) VALUES(?)`,
			`UPDATE transfers SET file_id=?,received=2 WHERE job_id=?`,
			`DELETE FROM job_output WHERE job_id=?`,
		} {
			var err error
			switch i {
			case 0:
				_, err = tx.Exec(q, id, requester, t.Name, t.Size, t.SHA, logicalID, version, now)
			case 1:
				_, err = tx.Exec(q, id)
			case 2:
				_, err = tx.Exec(q, id, job)
			default:
				_, err = tx.Exec(q, job)
			}
			if err != nil {
				os.Remove(h.filePath(id))
				return "failed", "保存できません"
			}
		}
		out, _ := json.Marshal(map[string]any{"file_id": id, "name": t.Name, "size": t.Size, "sha256": t.SHA})
		var maxSeq int64
		tx.QueryRow(`SELECT coalesce(max(seq),0) FROM job_output WHERE job_id=?`, job).Scan(&maxSeq)
		if _, err := tx.Exec(`INSERT OR IGNORE INTO job_output(job_id,seq,stream,data) VALUES(?,?,'stdout',?)`, job, maxSeq+1, out); err != nil {
			os.Remove(h.filePath(id))
			return "failed", "保存できません"
		}
		if tx.Commit() != nil {
			os.Remove(h.filePath(id))
			return "failed", "保存できません"
		}
		h.audit(requester, "file.upload", id, true, "file_push")
		h.emit(resFiles)
		h.publishDomainEvent("file", id, "completed")
		h.publishDomainEvent("transfer", job, "succeeded")
		return "succeeded", ""
	}
	// file_pull: エージェントが照合した SHA-256 とサイズを、Hubの記録と突き合わせる
	if rep.Size != t.Size || rep.SHA256 != t.SHA {
		return "failed", "SHA-256かサイズが一致しません"
	}
	h.db.Exec(`UPDATE transfers SET received=2 WHERE job_id=?`, job)
	h.audit(requester, "file.transfer.pull", job, true, t.FileID)
	h.publishDomainEvent("transfer", job, "succeeded")
	return "succeeded", ""
}

// onTerminalTransfer は失敗・取消・不明で終わった転送の一時ファイルを消す。
func (h *Hub) onTerminalTransfer(job string) {
	t, err := h.getTransfer(job)
	if err != nil {
		return
	}
	if t.Kind == "push" && t.Received != 2 {
		h.dropTransferFile(job)
	}
	var st string
	if h.db.QueryRow(`SELECT state FROM jobs WHERE id=?`, job).Scan(&st) == nil &&
		(st == "failed" || st == "cancelled" || st == "unknown") {
		h.publishDomainEvent("transfer", job, st)
	}
}
