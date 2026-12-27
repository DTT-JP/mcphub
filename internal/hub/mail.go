package hub

import (
	"database/sql"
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

type mailInput struct {
	To            []string
	Subject, Body string
	Attachments   []string
	ReplyTo       string
	Urgency       string
}

func (h *Hub) validateMailInput(s *session, in *mailInput) *apiError {
	if len(in.To) > int(h.setting("mail_recipients_max")) || len(in.Attachments) > int(h.setting("mail_attachments_max")) ||
		len(in.Subject) > int(h.setting("mail_subject_max_chars")) || len(in.Body) > int(h.setting("mail_body_max_bytes")) {
		return fail(413, "too_large", "メールの大きさが上限を超えています")
	}
	if h.Authorize(Access{Permission: "mail.use"}, s.Principal) != Allow {
		return errForbid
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
		return errBad
	}
	for _, to := range in.To {
		if !h.canReceive(to) {
			return errNotFound
		}
	}
	// 自分が読めるファイルだけ添付できる。受信者のダウンロードには受信者の file.read が必要
	for _, id := range in.Attachments {
		if !h.may(s, "file.read") {
			return errNotFound
		}
		if _, e := h.readable(id, s); e != nil {
			return e
		}
	}
	if in.ReplyTo != "" { // 自分が送ったか受け取ったメールにだけ返信できる
		var n int
		if h.db.QueryRow(`SELECT count(*) FROM mail m WHERE m.id=? AND (m.sender_id=?
			OR EXISTS(SELECT 1 FROM mail_recipients r WHERE r.mail_id=m.id AND r.principal_id=?))`,
			in.ReplyTo, s.ID, s.ID).Scan(&n) != nil || n != 1 {
			return errNotFound
		}
	}
	return nil
}

func (h *Hub) insertMailTx(tx *sql.Tx, s *session, in mailInput, now int64) (string, *apiError) {
	id := randString(12)
	if _, err := tx.Exec(`INSERT INTO mail(id,sender_id,subject,body,reply_to,urgency,created_at) VALUES(?,?,?,?,?,?,?)`,
		id, s.ID, in.Subject, in.Body, in.ReplyTo, in.Urgency, now); err != nil {
		return "", errInternal
	}
	for _, to := range in.To {
		if _, err := tx.Exec(`INSERT INTO mail_recipients(mail_id,principal_id) VALUES(?,?)`, id, to); err != nil {
			return "", errInternal
		}
	}
	for _, f := range in.Attachments {
		// 確認の後に削除されたファイルは添付しない
		res, err := tx.Exec(`INSERT INTO mail_attachments(mail_id,file_id) SELECT ?,id FROM files WHERE id=?`, id, f)
		if err != nil {
			return "", errInternal
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return "", errNotFound
		}
	}
	return id, nil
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
	mi := mailInput{
		To: in.To, Subject: in.Subject, Body: in.Body,
		Attachments: in.Attachments, ReplyTo: in.ReplyTo, Urgency: in.Urgency,
	}
	if e := h.validateMailInput(s, &mi); e != nil {
		return 0, nil, e
	}
	tx, err := h.db.Begin()
	if err != nil {
		return 0, nil, errInternal
	}
	defer tx.Rollback()
	id, e := h.insertMailTx(tx, s, mi, h.now().Unix())
	if e != nil {
		return 0, nil, e
	}
	if tx.Commit() != nil {
		return 0, nil, errInternal
	}
	h.audit(s.ID, "mail.send", id, true, "") // 件名と本文は残さない
	for _, to := range mi.To {
		h.emit(resMail, to)
	}
	return 201, map[string]any{"id": id}, nil
}

// sendMailAndCall はメール送信と呼び出し作成を単一トランザクションで原子的に行う。
func (h *Hub) sendMailAndCall(r *http.Request, s *session) (int, any, *apiError) {
	var in struct {
		To            []string
		Subject, Body string
		Attachments   []string `json:"attachment_ids"`
		ReplyTo       string   `json:"reply_to"`
		Urgency       string
		NotBefore     string `json:"not_before"`
		ExpiresAt     string `json:"expires_at"`
		DetailRef     string `json:"detail_ref"`
	}
	if e := decode(r, &in); e != nil {
		return 0, nil, e
	}
	mi := mailInput{
		To: in.To, Subject: in.Subject, Body: in.Body,
		Attachments: in.Attachments, ReplyTo: in.ReplyTo, Urgency: in.Urgency,
	}
	if e := h.validateMailInput(s, &mi); e != nil {
		return 0, nil, e
	}
	if h.Authorize(Access{Permission: "call.create"}, s.Principal) != Allow {
		return 0, nil, errForbid
	}
	nb, ok1 := parseTime(in.NotBefore, 0)
	exp, ok2 := parseTime(in.ExpiresAt, 0)
	if !ok1 || !ok2 || len(in.DetailRef) > 1024 {
		return 0, nil, errBad
	}
	now := h.now().Unix()
	tx, err := h.db.Begin()
	if err != nil {
		return 0, nil, errInternal
	}
	defer tx.Rollback()
	mailID, e := h.insertMailTx(tx, s, mi, now)
	if e != nil {
		return 0, nil, e
	}
	ref := in.DetailRef
	if ref == "" {
		ref = "mail:" + mailID
	}
	calls := make([]createdCall, 0, len(mi.To))
	for _, to := range mi.To {
		cc, ce := h.insertCallTx(tx, s, to, "mail", mi.Urgency, nb, exp, now, ref)
		if ce != nil {
			return 0, nil, ce
		}
		calls = append(calls, cc)
	}
	if tx.Commit() != nil {
		return 0, nil, errInternal
	}
	h.audit(s.ID, "mail.send", mailID, true, "with_call")
	for _, to := range mi.To {
		h.emit(resMail, to)
	}
	for _, cc := range calls {
		h.audit(s.ID, "call.create", cc.ID, true, cc.Urgency)
		h.emit(resCalls, cc.TargetID)
		h.notifyCallTrigger(cc.Seq, cc.ID, cc.TargetID)
	}
	return 201, map[string]any{"mail_id": mailID, "calls": calls}, nil
}
