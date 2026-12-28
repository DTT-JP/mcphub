package hub

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
)

func (h *Hub) listMail(r *http.Request, s *session) (int, any, *apiError) {
	p, e := h.parseListParams(r, "asc")
	if e != nil {
		return 0, nil, e
	}
	if h.Authorize(Access{Permission: "mail.use"}, s.Principal) != Allow {
		if h.isStopped(s.Principal, Access{Permission: "mail.use"}) {
			return 0, nil, permissionStoppedError("mail.use")
		}
		return 0, nil, errForbid
	}
	q := r.URL.Query()
	box := strings.ToLower(strings.TrimSpace(q.Get("box")))
	if box == "" {
		box = "inbox"
	}
	where := []string{}
	args := []any{}
	switch box {
	case "inbox":
		where = append(where, "EXISTS(SELECT 1 FROM mail_recipients r WHERE r.mail_id=m.id AND r.principal_id=?)")
		args = append(args, s.ID)
	case "sent":
		where = append(where, "m.sender_id=?")
		args = append(args, s.ID)
	case "all":
		where = append(where, "(m.sender_id=? OR EXISTS(SELECT 1 FROM mail_recipients r WHERE r.mail_id=m.id AND r.principal_id=?))")
		args = append(args, s.ID, s.ID)
	default:
		return 0, nil, failEx(400, "bad_request", "box は inbox, sent, all のいずれかを指定してください", false, false, "")
	}
	p.applyCursorWhere("m.seq", "m.created_at", &where, &args)
	if v := strings.TrimSpace(q.Get("thread_id")); v != "" {
		where = append(where, "coalesce(m.thread_id,m.id)=?")
		args = append(args, v)
	}
	if v, present, ok := parseOptionalBool(q.Get("unread_only")); !ok {
		return 0, nil, errBad
	} else if present && v {
		where = append(where, "EXISTS(SELECT 1 FROM mail_recipients r WHERE r.mail_id=m.id AND r.principal_id=? AND r.read_at IS NULL)")
		args = append(args, s.ID)
	}
	if p.Q != "" {
		like := likeContains(p.Q)
		where = append(where, `(coalesce(m.subject,'') LIKE ? ESCAPE '\' OR coalesce(m.body,'') LIKE ? ESCAPE '\')`)
		args = append(args, like, like)
	}
	args = append(args, p.Limit+1)
	rows, err := h.db.Query(`SELECT m.seq,m.id,m.sender_id,coalesce(m.subject,''),coalesce(m.body,''),
		coalesce(m.reply_to,''),coalesce(m.urgency,''),coalesce(m.thread_id,m.id),coalesce(m.priority,'normal'),coalesce(m.status_tag,''),coalesce(m.refs,'[]'),m.created_at
		FROM mail m WHERE `+strings.Join(where, " AND ")+` ORDER BY `+p.orderSQL("m.seq")+` LIMIT ?`, args...)
	if err != nil {
		return 0, nil, errInternal
	}
	defer rows.Close()
	items := []map[string]any{}
	for rows.Next() {
		var seq, at int64
		var id, sender, subject, body, reply, urgency, threadID, priority, statusTag, refsJSON string
		if rows.Scan(&seq, &id, &sender, &subject, &body, &reply, &urgency, &threadID, &priority, &statusTag, &refsJSON, &at) != nil {
			return 0, nil, errInternal
		}
		items = append(items, map[string]any{
			"seq": seq, "cursor": encodeCursor(seq), "id": id, "sender_id": sender, "subject": subject,
			"body": body, "reply_to": reply, "urgency": urgency,
			"from_id": sender, "thread_id": threadID, "priority": priority, "status_tag": statusTag,
			"refs": parseMailRefs(refsJSON), "sent_at": rfc(at), "created_at": rfc(at),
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
	rows.Close()
	h.enrichMailItems(items, s.ID, false)
	h.enrichMailSubjects(items)
	return 200, listEnvelope(items, p, hasMore, minSeq, maxSeq), nil
}

var (
	mailPriorities = []string{"info", "normal", "urgent"}
	mailStatusTags = []string{"", "started", "progress", "blocked", "done"}
)

var mailRefTypes = []string{"file", "device", "call", "mail", "board", "job", "approval", "principal", "other"}

type mailRef struct {
	Type  string `json:"type"`
	ID    string `json:"id"`
	Label string `json:"label,omitempty"`
	// v0.2.1: サーバー側で解決したラベルと補足 (送信時の label 指定はそのまま残す)
	ResolvedLabel string `json:"resolved_label,omitempty"`
	Sub           string `json:"sub,omitempty"`
}

func validateMailRefs(refs []mailRef) *apiError {
	if len(refs) > 20 {
		return fail(413, "too_large", "参照ID(refs)は20件までです")
	}
	for _, r := range refs {
		if !slices.Contains(mailRefTypes, r.Type) || strings.TrimSpace(r.ID) == "" || len(r.ID) > 128 || len(r.Label) > 100 {
			return errBad
		}
	}
	return nil
}

func parseMailRefs(raw string) []mailRef {
	out := []mailRef{}
	if raw == "" || raw == "[]" {
		return out
	}
	_ = json.Unmarshal([]byte(raw), &out)
	if out == nil {
		return []mailRef{}
	}
	return out
}

func marshalMailRefs(refs []mailRef) string {
	if len(refs) == 0 {
		return "[]"
	}
	b, err := json.Marshal(refs)
	if err != nil {
		return "[]"
	}
	return string(b)
}

type mailInput struct {
	To, CC, BCC   []string
	Subject, Body string
	Attachments   []string
	ReplyTo       string
	Urgency       string
	Priority      string
	ThreadID      string
	StatusTag     string
	Refs          []mailRef
}

func boolDefault(p *bool, def bool) bool {
	if p == nil {
		return def
	}
	return *p
}

func (m mailInput) allRecipients() []string {
	out := make([]string, 0, len(m.To)+len(m.CC)+len(m.BCC))
	out = append(out, m.To...)
	out = append(out, m.CC...)
	out = append(out, m.BCC...)
	return out
}

func (m mailInput) notifyTargets(notifyTo, notifyCC, notifyBCC bool) []string {
	out := make([]string, 0, len(m.To)+len(m.CC)+len(m.BCC))
	if notifyTo {
		out = append(out, m.To...)
	}
	if notifyCC {
		out = append(out, m.CC...)
	}
	if notifyBCC {
		out = append(out, m.BCC...)
	}
	return out
}

func (h *Hub) validateMailInput(s *session, in *mailInput) *apiError {
	if len(in.Attachments) > int(h.setting("mail_attachments_max")) ||
		len(in.Subject) > int(h.setting("mail_subject_max_chars")) || len(in.Body) > int(h.setting("mail_body_max_bytes")) {
		return fail(413, "too_large", "メールの大きさが上限を超えています")
	}
	if h.Authorize(Access{Permission: "mail.use"}, s.Principal) != Allow {
		if h.isStopped(s.Principal, Access{Permission: "mail.use"}) {
			return permissionStoppedError("mail.use")
		}
		return errForbid
	}
	if in.Priority == "" {
		in.Priority = "normal"
	}
	if !slices.Contains(mailPriorities, in.Priority) || !slices.Contains(mailStatusTags, in.StatusTag) || len(in.ThreadID) > 128 {
		return errBad
	}
	if e := validateMailRefs(in.Refs); e != nil {
		return e
	}
	if in.Urgency == "" {
		switch in.Priority {
		case "info":
			in.Urgency = "low"
		case "urgent":
			in.Urgency = "urgent"
		default:
			in.Urgency = "normal"
		}
	}
	// Resolve and deduplicate with precedence: to > cc > bcc
	seen := map[string]bool{}
	dedup := func(list []string) []string {
		out := make([]string, 0, len(list))
		for _, raw := range list {
			id := h.resolveTarget(raw)
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			out = append(out, id)
		}
		slices.Sort(out)
		return out
	}
	in.To = dedup(in.To)
	in.CC = dedup(in.CC)
	in.BCC = dedup(in.BCC)
	all := in.allRecipients()
	if len(all) > int(h.setting("mail_recipients_max")) {
		return fail(413, "too_large", "宛先の数が上限を超えています")
	}
	slices.Sort(in.Attachments)
	in.Attachments = slices.Compact(in.Attachments)
	if len(all) == 0 || !slices.Contains(urgencies, in.Urgency) {
		return errBad
	}
	for _, rcpt := range all {
		if !h.canReceive(rcpt) {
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
	if in.ThreadID != "" { // 既存スレッドに紐づける場合は自分が関与しているスレッドのみ許可
		var total, mine int
		if h.db.QueryRow(`SELECT count(*), coalesce(sum(CASE WHEN m.sender_id=? OR EXISTS(SELECT 1 FROM mail_recipients r WHERE r.mail_id=m.id AND r.principal_id=?) THEN 1 ELSE 0 END), 0)
			FROM mail m WHERE coalesce(m.thread_id,m.id)=?`, s.ID, s.ID, in.ThreadID).Scan(&total, &mine) != nil {
			return errInternal
		}
		if total > 0 && mine == 0 {
			return errNotFound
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

func (h *Hub) insertMailTx(tx *sql.Tx, s *session, in mailInput, now int64) (string, string, *apiError) {
	id := randString(12)
	threadID := in.ThreadID
	if threadID == "" && in.ReplyTo != "" {
		var parentThread string
		if tx.QueryRow(`SELECT coalesce(thread_id,id) FROM mail WHERE id=?`, in.ReplyTo).Scan(&parentThread) == nil && parentThread != "" {
			threadID = parentThread
		}
	}
	if threadID == "" {
		threadID = id
	}
	if _, err := tx.Exec(`INSERT INTO mail(id,sender_id,subject,body,reply_to,urgency,thread_id,priority,status_tag,refs,created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
		id, s.ID, in.Subject, in.Body, in.ReplyTo, in.Urgency, threadID, in.Priority, in.StatusTag, marshalMailRefs(in.Refs), now); err != nil {
		return "", "", errInternal
	}
	insRcpt := func(list []string, role string) error {
		for _, rcpt := range list {
			if _, err := tx.Exec(`INSERT INTO mail_recipients(mail_id,principal_id,role) VALUES(?,?,?)`, id, rcpt, role); err != nil {
				return err
			}
		}
		return nil
	}
	if insRcpt(in.To, "to") != nil || insRcpt(in.CC, "cc") != nil || insRcpt(in.BCC, "bcc") != nil {
		return "", "", errInternal
	}
	for _, f := range in.Attachments {
		// 確認の後に削除されたファイルは添付しない
		res, err := tx.Exec(`INSERT INTO mail_attachments(mail_id,file_id) SELECT ?,id FROM files WHERE id=?`, id, f)
		if err != nil {
			return "", "", errInternal
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return "", "", errNotFound
		}
	}
	return id, threadID, nil
}

func (h *Hub) sendMail(r *http.Request, s *session) (int, any, *apiError) {
	var in struct {
		To            []string
		CC            []string `json:"cc"`
		BCC           []string `json:"bcc"`
		Subject, Body string
		Attachments   []string `json:"attachment_ids"`
		ReplyTo       string   `json:"reply_to"`
		Urgency       string
		Priority      string    `json:"priority"`
		ThreadID      string    `json:"thread_id"`
		StatusTag     string    `json:"status_tag"`
		NotifyTo      *bool     `json:"notify_to"`
		NotifyCC      *bool     `json:"notify_cc"`
		NotifyBCC     *bool     `json:"notify_bcc"`
		Refs          []mailRef `json:"refs"`
		CreateCall    bool      `json:"create_call"`
		NotBefore     string    `json:"not_before"`
		ExpiresAt     string    `json:"expires_at"`
		DetailRef     string    `json:"detail_ref"`
	}
	if e := decode(r, &in); e != nil {
		return 0, nil, e
	}
	mi := mailInput{
		To: in.To, CC: in.CC, BCC: in.BCC, Subject: in.Subject, Body: in.Body,
		Attachments: in.Attachments, ReplyTo: in.ReplyTo, Urgency: in.Urgency,
		Priority: in.Priority, ThreadID: in.ThreadID, StatusTag: in.StatusTag, Refs: in.Refs,
	}
	if e := h.validateMailInput(s, &mi); e != nil {
		return 0, nil, e
	}
	nTo, nCC, nBCC := boolDefault(in.NotifyTo, true), boolDefault(in.NotifyCC, false), boolDefault(in.NotifyBCC, false)
	notifyTargets := mi.notifyTargets(nTo, nCC, nBCC)
	// Check call creation prerequisites BEFORE opening tx to avoid SQLite SetMaxOpenConns(1) deadlock.
	var nb, exp int64
	if in.CreateCall && len(notifyTargets) > 0 {
		for _, target := range notifyTargets {
			tk := h.principalKind(target)
			if isNonHumanKind(tk) && strings.TrimSpace(mi.Subject) == "" {
				return 0, nil, failEx(400, "bad_request", "AI等の人間以外への通知付きメールでは subject が必須です", false, false, "件名(subject)を指定してください")
			}
		}
		if h.Authorize(Access{Permission: "call.create"}, s.Principal) != Allow {
			if h.isStopped(s.Principal, Access{Permission: "call.create"}) {
				return 0, nil, permissionStoppedError("call.create")
			}
			return 0, nil, errForbid
		}
		var ok1, ok2 bool
		nb, ok1 = parseTime(in.NotBefore, 0)
		exp, ok2 = parseTime(in.ExpiresAt, 0)
		if !ok1 || !ok2 || len(in.DetailRef) > 1024 {
			return 0, nil, errBad
		}
	}
	now := h.now().Unix()
	tx, err := h.db.Begin()
	if err != nil {
		return 0, nil, errInternal
	}
	defer tx.Rollback()
	id, threadID, e := h.insertMailTx(tx, s, mi, now)
	if e != nil {
		return 0, nil, e
	}
	var actEvents []activityPendingEvent
	for _, rcpt := range mi.allRecipients() {
		ev, err := h.recordActivityTx(tx, "mail", s.ID, rcpt, excerptText(mi.Subject, 80), "mail", id, false, "")
		if err != nil {
			return 0, nil, errInternal
		}
		actEvents = append(actEvents, ev)
	}
	// create_call=true の場合は送信と同一Txで呼び出しも作成（旧 mail-and-call の統合）
	calls := []createdCall{}
	callIDs := []string{}
	if in.CreateCall && len(notifyTargets) > 0 {
		ref := in.DetailRef
		if ref == "" {
			ref = "mail:" + id
		}
		mailSummary := strings.TrimSpace(mi.Subject)
		if mailSummary == "" {
			mailSummary = "通知付きメール"
		}
		for _, target := range notifyTargets {
			cc, ce := h.insertCallTx(tx, s, target, "mail", mi.Urgency, nb, exp, now, ref)
			if ce != nil {
				return 0, nil, ce
			}
			calls = append(calls, cc)
			callIDs = append(callIDs, cc.ID)
			cEv, err := h.recordActivityTx(tx, "call", s.ID, target, "呼び出し(mail/"+cc.Urgency+"): "+excerptText(mailSummary, 80), "call", cc.ID, false, "")
			if err != nil {
				return 0, nil, errInternal
			}
			actEvents = append(actEvents, cEv)
		}
	}
	if tx.Commit() != nil {
		return 0, nil, errInternal
	}
	h.audit(s.ID, "mail.send", id, true, "") // 件名と本文は残さない
	h.emitActivityEvents(actEvents)
	h.publishDomainEvent("mail", id, "sent")
	for _, rcpt := range notifyTargets {
		h.emit(resMail, rcpt)
	}
	for _, cc := range calls {
		h.audit(s.ID, "call.create", cc.ID, true, cc.Urgency)
		h.emit(resCalls, cc.TargetID)
		h.publishDomainEvent("call", cc.ID, "pending")
		h.notifyCallTrigger(cc.Seq, cc.ID, cc.TargetID)
	}
	if len(calls) > 0 {
		h.publishBadges()
	}
	return 201, map[string]any{
		"id": id, "mail_id": id, "thread_id": threadID, "from_id": s.ID, "sent_at": rfc(now),
		"to": mi.To, "cc": mi.CC, "bcc": mi.BCC,
		"attachment_ids": mi.Attachments, "refs": parseMailRefs(marshalMailRefs(mi.Refs)),
		"calls": calls,
		"notification": map[string]any{
			"to": nTo, "cc": nCC, "bcc": nBCC,
			"notified_ids": notifyTargets, "call_ids": callIDs,
		},
	}, nil
}

// sendMailAndCall はメール送信と呼び出し作成を単一トランザクションで原子的に行う。
// cc / bcc への配信と、notify_to / notify_cc / notify_bcc による呼び出し通知の個別制御に対応。
func (h *Hub) sendMailAndCall(r *http.Request, s *session) (int, any, *apiError) {
	var in struct {
		To            []string
		CC            []string `json:"cc"`
		BCC           []string `json:"bcc"`
		Subject, Body string
		Attachments   []string `json:"attachment_ids"`
		ReplyTo       string   `json:"reply_to"`
		Urgency       string
		Priority      string    `json:"priority"`
		ThreadID      string    `json:"thread_id"`
		StatusTag     string    `json:"status_tag"`
		NotifyTo      *bool     `json:"notify_to"`
		NotifyCC      *bool     `json:"notify_cc"`
		NotifyBCC     *bool     `json:"notify_bcc"`
		NotBefore     string    `json:"not_before"`
		ExpiresAt     string    `json:"expires_at"`
		DetailRef     string    `json:"detail_ref"`
		Refs          []mailRef `json:"refs"`
	}
	if e := decode(r, &in); e != nil {
		return 0, nil, e
	}
	mi := mailInput{
		To: in.To, CC: in.CC, BCC: in.BCC, Subject: in.Subject, Body: in.Body,
		Attachments: in.Attachments, ReplyTo: in.ReplyTo, Urgency: in.Urgency,
		Priority: in.Priority, ThreadID: in.ThreadID, StatusTag: in.StatusTag, Refs: in.Refs,
	}
	if e := h.validateMailInput(s, &mi); e != nil {
		return 0, nil, e
	}
	nTo, nCC, nBCC := boolDefault(in.NotifyTo, true), boolDefault(in.NotifyCC, false), boolDefault(in.NotifyBCC, false)
	notifyTargets := mi.notifyTargets(nTo, nCC, nBCC)
	if len(notifyTargets) > 0 {
		if h.Authorize(Access{Permission: "call.create"}, s.Principal) != Allow {
			if h.isStopped(s.Principal, Access{Permission: "call.create"}) {
				return 0, nil, permissionStoppedError("call.create")
			}
			return 0, nil, errForbid
		}
		for _, target := range notifyTargets {
			tk := h.principalKind(target)
			if isNonHumanKind(tk) && strings.TrimSpace(mi.Subject) == "" {
				return 0, nil, failEx(400, "bad_request", "AI等の人間以外への通知付きメールでは subject が必須です", false, false, "件名(subject)を指定してください")
			}
		}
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
	mailID, threadID, e := h.insertMailTx(tx, s, mi, now)
	if e != nil {
		return 0, nil, e
	}
	ref := in.DetailRef
	if ref == "" {
		ref = "mail:" + mailID
	}
	var actEvents []activityPendingEvent
	calls := make([]createdCall, 0, len(notifyTargets))
	mailSummary := strings.TrimSpace(mi.Subject)
	if mailSummary == "" {
		mailSummary = "通知付きメール"
	}
	for _, rcpt := range mi.allRecipients() {
		mEv, err := h.recordActivityTx(tx, "mail", s.ID, rcpt, excerptText(mailSummary, 100), "mail", mailID, false, "")
		if err != nil {
			return 0, nil, errInternal
		}
		actEvents = append(actEvents, mEv)
	}
	for _, target := range notifyTargets {
		cc, ce := h.insertCallTx(tx, s, target, "mail", mi.Urgency, nb, exp, now, ref)
		if ce != nil {
			return 0, nil, ce
		}
		calls = append(calls, cc)
		cEv, err := h.recordActivityTx(tx, "call", s.ID, target, "呼び出し(mail/"+cc.Urgency+"): "+excerptText(mailSummary, 80), "call", cc.ID, false, "")
		if err != nil {
			return 0, nil, errInternal
		}
		actEvents = append(actEvents, cEv)
	}
	if tx.Commit() != nil {
		return 0, nil, errInternal
	}
	h.audit(s.ID, "mail.send", mailID, true, "with_call")
	h.emitActivityEvents(actEvents)
	h.publishDomainEvent("mail", mailID, "sent")
	for _, target := range notifyTargets {
		h.emit(resMail, target)
	}
	for _, cc := range calls {
		h.audit(s.ID, "call.create", cc.ID, true, cc.Urgency)
		h.emit(resCalls, cc.TargetID)
		h.publishDomainEvent("call", cc.ID, "pending")
		h.notifyCallTrigger(cc.Seq, cc.ID, cc.TargetID)
	}
	callIDs := make([]string, 0, len(calls))
	for _, cc := range calls {
		callIDs = append(callIDs, cc.ID)
	}
	if len(calls) > 0 {
		h.publishBadges()
	}
	return 201, map[string]any{
		"id": mailID, "mail_id": mailID, "thread_id": threadID, "from_id": s.ID, "sent_at": rfc(now),
		"to": mi.To, "cc": mi.CC, "bcc": mi.BCC,
		"attachment_ids": mi.Attachments, "refs": parseMailRefs(marshalMailRefs(mi.Refs)),
		"calls": calls,
		"notification": map[string]any{
			"to": nTo, "cc": nCC, "bcc": nBCC,
			"notified_ids": notifyTargets, "call_ids": callIDs,
		},
	}, nil
}

type mailRecipientRow struct{ pid, role string }

// enrichMailItems は一覧返却後に sender_name / to / cc / (bcc) / attachments / refs[].resolved_label を付与する。
// BCC は送信者本人と管理者のみ全件を返し、一般受信者には他のBCC宛先を漏らさない。
// v0.2.1 (H7): mail_recipients / principals / files を IN (...) のバッチクエリで引く (N+1 解消)。
// SQLite 単一接続でのデッドロックを避けるため、必ず rows.Close() の後に呼ぶこと。
func (h *Hub) enrichMailItems(items []map[string]any, viewerID string, isAdmin bool) {
	if len(items) == 0 {
		return
	}
	var mailIDs, senderIDs, allFileIDs []string
	attIDsFromItem := map[string][]string{}
	for _, it := range items {
		id, _ := it["id"].(string)
		if id != "" {
			mailIDs = append(mailIDs, id)
		}
		if sid, _ := it["sender_id"].(string); sid != "" {
			senderIDs = append(senderIDs, sid)
		}
		if arr, ok := it["attachment_ids"].([]string); ok {
			attIDsFromItem[id] = arr
			allFileIDs = append(allFileIDs, arr...)
		}
	}
	mailIDs = uniqueNonEmpty(mailIDs)
	byMail := map[string][]mailRecipientRow{}
	attByMail := map[string][]string{}
	if len(mailIDs) > 0 {
		ph := placeholders(len(mailIDs))
		if rows, err := h.db.Query(`SELECT mail_id,principal_id,coalesce(role,'to') FROM mail_recipients WHERE mail_id IN(`+ph+`) ORDER BY role,principal_id`, stringArgs(mailIDs)...); err == nil {
			for rows.Next() {
				var mid, pid, role string
				if rows.Scan(&mid, &pid, &role) == nil {
					byMail[mid] = append(byMail[mid], mailRecipientRow{pid, role})
				}
			}
			rows.Close()
		}
		if rows, err := h.db.Query(`SELECT mail_id,file_id FROM mail_attachments WHERE mail_id IN(`+ph+`) ORDER BY file_id`, stringArgs(mailIDs)...); err == nil {
			for rows.Next() {
				var mid, fid string
				if rows.Scan(&mid, &fid) == nil {
					attByMail[mid] = append(attByMail[mid], fid)
					allFileIDs = append(allFileIDs, fid)
				}
			}
			rows.Close()
		}
	}
	var allPIDs []string
	allPIDs = append(allPIDs, senderIDs...)
	for _, rs := range byMail {
		for _, r := range rs {
			allPIDs = append(allPIDs, r.pid)
		}
	}
	names := batchPrincipalNames(h, allPIDs)
	fileCache := map[string]map[string]any{}
	if ids := uniqueNonEmpty(allFileIDs); len(ids) > 0 {
		if rows, err := h.db.Query(`SELECT id,name,size,coalesce(version,1) FROM files WHERE id IN(`+placeholders(len(ids))+`)`, stringArgs(ids)...); err == nil {
			for rows.Next() {
				var id, name string
				var size int64
				var ver int
				if rows.Scan(&id, &name, &size, &ver) == nil {
					fileCache[id] = map[string]any{"id": id, "name": name, "size": size, "version": ver}
				}
			}
			rows.Close()
		}
	}
	var refKeys []refKey
	for _, it := range items {
		if refs, ok := it["refs"].([]mailRef); ok {
			for _, r := range refs {
				if r.ID != "" && r.Type != "" {
					refKeys = append(refKeys, refKey{r.Type, r.ID})
				}
			}
		}
	}
	resolved := h.resolveRefKeys(refKeys)
	for _, it := range items {
		mailID, _ := it["id"].(string)
		senderID, _ := it["sender_id"].(string)
		if senderID != "" {
			it["sender_name"] = names[senderID]
		}
		canSeeBCC := isAdmin || (viewerID != "" && viewerID == senderID)
		toIDs, ccIDs, bccIDs := []string{}, []string{}, []string{}
		isBCC := false
		for _, r := range byMail[mailID] {
			switch r.role {
			case "cc":
				ccIDs = append(ccIDs, r.pid)
			case "bcc":
				if r.pid == viewerID {
					isBCC = true
				}
				if canSeeBCC {
					bccIDs = append(bccIDs, r.pid)
				}
			default:
				toIDs = append(toIDs, r.pid)
			}
		}
		nameMap := func(ids []string) map[string]string {
			m := make(map[string]string, len(ids))
			for _, id := range ids {
				m[id] = names[id]
			}
			return m
		}
		it["to"] = toIDs
		it["cc"] = ccIDs
		it["to_names"] = nameMap(toIDs)
		it["cc_names"] = nameMap(ccIDs)
		if canSeeBCC {
			it["bcc"] = bccIDs
			it["bcc_names"] = nameMap(bccIDs)
		} else if isBCC {
			it["is_bcc"] = true
		}
		attIDs := attByMail[mailID]
		if attIDs == nil {
			attIDs = attIDsFromItem[mailID]
		}
		if attIDs == nil {
			attIDs = []string{}
		}
		it["attachment_ids"] = attIDs
		if len(attIDs) > 0 {
			atts := make([]map[string]any, 0, len(attIDs))
			for _, fid := range attIDs {
				if m, ok := fileCache[fid]; ok {
					atts = append(atts, m)
				} else {
					atts = append(atts, map[string]any{"id": fid, "name": "", "size": int64(0), "version": 0})
				}
			}
			it["attachments"] = atts
		}
		if refs, ok := it["refs"].([]mailRef); ok && len(refs) > 0 {
			out := make([]mailRef, len(refs))
			copy(out, refs)
			for i := range out {
				if r, ok := resolved.lookup(out[i].Type, out[i].ID); ok {
					out[i].ResolvedLabel = r.Label
					out[i].Sub = r.Sub
				}
			}
			it["refs"] = out
		}
	}
}

// enrichMailSubjects は返信先とスレッドの件名 (reply_to_subject / thread_subject) を IN で一括取得して付ける (H4)。
func (h *Hub) enrichMailSubjects(items []map[string]any) {
	if len(items) == 0 {
		return
	}
	var ids []string
	for _, it := range items {
		if v, _ := it["reply_to"].(string); v != "" {
			ids = append(ids, v)
		}
		if v, _ := it["thread_id"].(string); v != "" {
			ids = append(ids, v)
		}
	}
	subj := map[string]string{}
	if ids = uniqueNonEmpty(ids); len(ids) > 0 {
		if rows, err := h.db.Query(`SELECT id,coalesce(subject,'') FROM mail WHERE id IN(`+placeholders(len(ids))+`)`, stringArgs(ids)...); err == nil {
			for rows.Next() {
				var id, s string
				if rows.Scan(&id, &s) == nil {
					subj[id] = s
				}
			}
			rows.Close()
		}
		// スレッドIDが先頭メールのIDでない場合 (thread_id を明示指定した場合) は、
		// そのスレッドの最初のメールの件名を使う
		var missing []string
		for _, it := range items {
			if v, _ := it["thread_id"].(string); v != "" {
				if s, ok := subj[v]; !ok || s == "" {
					missing = append(missing, v)
				}
			}
		}
		if missing = uniqueNonEmpty(missing); len(missing) > 0 {
			if rows, err := h.db.Query(`SELECT coalesce(thread_id,id),coalesce(subject,'') FROM mail
				WHERE coalesce(thread_id,id) IN(`+placeholders(len(missing))+`) ORDER BY seq ASC`, stringArgs(missing)...); err == nil {
				for rows.Next() {
					var tid, s string
					if rows.Scan(&tid, &s) == nil {
						if prev, ok := subj[tid]; !ok || prev == "" {
							subj[tid] = s
						}
					}
				}
				rows.Close()
			}
		}
	}
	for _, it := range items {
		if v, _ := it["reply_to"].(string); v != "" {
			it["reply_to_subject"] = subj[v]
		}
		if v, _ := it["thread_id"].(string); v != "" {
			if s, ok := subj[v]; ok {
				it["thread_subject"] = s
			}
		}
	}
}

// getMailDetail は1件のメール詳細を返す共通ヘルパ。
// markRead=true かつ閲覧者が受信者の場合、未読なら自動で read_at を記録する。
// BCC 宛先と BCC の既読状況は送信者本人および管理者のみ返す。
func (h *Hub) getMailDetail(id, viewerID string, isAdmin, markRead bool) (map[string]any, *apiError) {
	var seq, at int64
	var sender, subject, body, reply, urgency, threadID, priority, statusTag, refsJSON string
	err := h.db.QueryRow(`SELECT seq,sender_id,coalesce(subject,''),coalesce(body,''),coalesce(reply_to,''),
		coalesce(urgency,''),coalesce(thread_id,id),coalesce(priority,'normal'),coalesce(status_tag,''),
		coalesce(refs,'[]'),created_at FROM mail WHERE id=?`, id).
		Scan(&seq, &sender, &subject, &body, &reply, &urgency, &threadID, &priority, &statusTag, &refsJSON, &at)
	if err == sql.ErrNoRows {
		return nil, errNotFound
	}
	if err != nil {
		return nil, errInternal
	}
	var isRecipient int
	var myReadAt int64
	if !isAdmin {
		if h.db.QueryRow(`SELECT count(*), coalesce(max(read_at),0) FROM mail_recipients WHERE mail_id=? AND principal_id=?`, id, viewerID).
			Scan(&isRecipient, &myReadAt) != nil {
			return nil, errInternal
		}
		if viewerID != sender && isRecipient == 0 {
			return nil, errNotFound
		}
		if markRead && isRecipient > 0 && myReadAt == 0 {
			now := h.now().Unix()
			if res, err := h.db.Exec(`UPDATE mail_recipients SET read_at=? WHERE mail_id=? AND principal_id=? AND read_at IS NULL`, now, id, viewerID); err == nil {
				if n, _ := res.RowsAffected(); n > 0 {
					myReadAt = now
					h.publishDomainEvent("mail", id, "read")
				}
			}
		}
	}
	attIDs := []string{}
	if aRows, err := h.db.Query(`SELECT file_id FROM mail_attachments WHERE mail_id=? ORDER BY file_id`, id); err == nil {
		for aRows.Next() {
			var fid string
			if aRows.Scan(&fid) == nil {
				attIDs = append(attIDs, fid)
			}
		}
		aRows.Close()
	}
	canSeeBCC := isAdmin || (viewerID != "" && viewerID == sender)
	readStatus := []map[string]any{}
	if rRows, err := h.db.Query(`SELECT principal_id,coalesce(role,'to'),coalesce(read_at,0) FROM mail_recipients WHERE mail_id=? ORDER BY role,principal_id`, id); err == nil {
		for rRows.Next() {
			var pid, role string
			var ra int64
			if rRows.Scan(&pid, &role, &ra) != nil {
				continue
			}
			if role == "bcc" && !canSeeBCC && pid != viewerID {
				continue
			}
			entry := map[string]any{
				"principal_id": pid,
				"role":         role,
				"read":         ra > 0,
			}
			if ra > 0 {
				entry["read_at"] = rfc(ra)
			}
			readStatus = append(readStatus, entry)
		}
		rRows.Close()
	}
	item := map[string]any{
		"seq": seq, "cursor": encodeCursor(seq), "id": id,
		"from_id": sender, "sender_id": sender,
		"subject": subject, "body": body, "reply_to": reply, "urgency": urgency,
		"thread_id": threadID, "priority": priority, "status_tag": statusTag,
		"refs":           parseMailRefs(refsJSON),
		"attachment_ids": attIDs,
		"sent_at":        rfc(at),
		"created_at":     rfc(at),
		"read_status":    readStatus,
	}
	if myReadAt > 0 {
		item["my_read_at"] = rfc(myReadAt)
	}
	items := []map[string]any{item}
	h.enrichMailItems(items, viewerID, isAdmin)
	h.enrichMailSubjects(items)
	// read_status にも表示名を付与（enrichMailItems のキャッシュは小さいため都度解決）
	for _, entry := range readStatus {
		pid, _ := entry["principal_id"].(string)
		var pname string
		if pid != "" && h.db.QueryRow(`SELECT coalesce(name,'') FROM principals WHERE id=?`, pid).Scan(&pname) == nil {
			entry["name"] = pname
		}
	}
	return items[0], nil
}

func (h *Hub) getMail(r *http.Request, s *session) (int, any, *apiError) {
	if h.Authorize(Access{Permission: "mail.use"}, s.Principal) != Allow {
		if h.isStopped(s.Principal, Access{Permission: "mail.use"}) {
			return 0, nil, permissionStoppedError("mail.use")
		}
		return 0, nil, errForbid
	}
	item, e := h.getMailDetail(r.PathValue("id"), s.ID, false, true)
	if e != nil {
		return 0, nil, e
	}
	return 200, item, nil
}
