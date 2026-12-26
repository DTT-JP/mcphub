package hub

import (
	"net/http"
	"slices"
	"strings"
)

func (h *Hub) listMail(r *http.Request, s *session) (int, any, *apiError) {
	from, e := after(r)
	if e != nil {
		return 0, nil, e
	}
	if h.Authorize(Access{Permission: "mail.use"}, s.Principal) != Allow {
		return 0, nil, errForbid
	}
	rows, err := h.db.Query(`SELECT m.seq,m.id,m.sender_id,coalesce(m.subject,''),coalesce(m.body,''),
		coalesce(m.reply_to,''),coalesce(m.urgency,''),m.created_at,
		coalesce((SELECT group_concat(a.file_id) FROM mail_attachments a WHERE a.mail_id=m.id),'')
		FROM mail m JOIN mail_recipients r ON r.mail_id=m.id WHERE r.principal_id=? AND m.seq>? ORDER BY m.seq LIMIT 50`, s.ID, from)
	if err != nil {
		return 0, nil, errInternal
	}
	defer rows.Close()
	items := []map[string]any{}
	for rows.Next() {
		var seq, at int64
		var id, sender, subject, body, reply, urgency, files string
		if rows.Scan(&seq, &id, &sender, &subject, &body, &reply, &urgency, &at, &files) != nil {
			return 0, nil, errInternal
		}
		from = seq
		items = append(items, map[string]any{"seq": seq, "id": id, "sender_id": sender, "subject": subject,
			"body": body, "reply_to": reply, "urgency": urgency, "created_at": rfc(at),
			"attachment_ids": strings.FieldsFunc(files, func(c rune) bool { return c == ',' })})
	}
	if rows.Err() != nil {
		return 0, nil, errInternal
	}
	return 200, map[string]any{"items": items, "next_after": from}, nil
}

func (h *Hub) sendMail(r *http.Request, s *session) (int, any, *apiError) {
	var in struct {
		To            []string
		Subject, Body string
		Attachments   []string `json:"attachment_ids"`
		ReplyTo       string   `json:"reply_to"`
		Urgency       string
	}
	if e := decode(r, &in); e != nil {
		return 0, nil, e
	}
	if len(in.To) > int(h.setting("mail_recipients_max")) || len(in.Attachments) > int(h.setting("mail_attachments_max")) ||
		len(in.Subject) > int(h.setting("mail_subject_max_chars")) || len(in.Body) > int(h.setting("mail_body_max_bytes")) {
		return 0, nil, fail(413, "too_large", "メールの大きさが上限を超えています")
	}
	if h.Authorize(Access{Permission: "mail.use"}, s.Principal) != Allow {
		return 0, nil, errForbid
	}
	if in.Urgency == "" {
		in.Urgency = "normal"
	}
	for i, to := range in.To {
		in.To[i] = h.resolveTarget(to)
	}
	slices.Sort(in.To)
	in.To = slices.Compact(in.To)
	slices.Sort(in.Attachments)
	in.Attachments = slices.Compact(in.Attachments)
	if len(in.To) == 0 || !slices.Contains(urgencies, in.Urgency) {
		return 0, nil, errBad
	}
	for _, to := range in.To {
		if !h.canReceive(to) {
			return 0, nil, errNotFound
		}
	}
	// 自分が読めるファイルだけ添付できる。受信者のダウンロードには受信者の file.read が必要
	for _, id := range in.Attachments {
		if !h.may(s, "file.read") {
			return 0, nil, errNotFound
		}
		if _, e := h.readable(id, s); e != nil {
			return 0, nil, e
		}
	}
	if in.ReplyTo != "" { // 自分が送ったか受け取ったメールにだけ返信できる
		var n int
		if h.db.QueryRow(`SELECT count(*) FROM mail m WHERE m.id=? AND (m.sender_id=?
			OR EXISTS(SELECT 1 FROM mail_recipients r WHERE r.mail_id=m.id AND r.principal_id=?))`,
			in.ReplyTo, s.ID, s.ID).Scan(&n) != nil || n != 1 {
			return 0, nil, errNotFound
		}
	}
	tx, err := h.db.Begin()
	if err != nil {
		return 0, nil, errInternal
	}
	defer tx.Rollback()
	id := randString(12)
	if _, err := tx.Exec(`INSERT INTO mail(id,sender_id,subject,body,reply_to,urgency,created_at) VALUES(?,?,?,?,?,?,?)`,
		id, s.ID, in.Subject, in.Body, in.ReplyTo, in.Urgency, h.now().Unix()); err != nil {
		return 0, nil, errInternal
	}
	for _, to := range in.To {
		if _, err := tx.Exec(`INSERT INTO mail_recipients(mail_id,principal_id) VALUES(?,?)`, id, to); err != nil {
			return 0, nil, errInternal
		}
	}
	for _, f := range in.Attachments {
		// 確認の後に削除されたファイルは添付しない
		res, err := tx.Exec(`INSERT INTO mail_attachments(mail_id,file_id) SELECT ?,id FROM files WHERE id=?`, id, f)
		if err != nil {
			return 0, nil, errInternal
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return 0, nil, errNotFound
		}
	}
	if tx.Commit() != nil {
		return 0, nil, errInternal
	}
	h.audit(s.ID, "mail.send", id, true, "") // 件名と本文は残さない
	for _, to := range in.To {
		h.emit(resMail, to)
	}
	return 201, map[string]any{"id": id}, nil
}
