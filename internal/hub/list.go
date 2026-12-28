// v0.1.8 共通の一覧クエリ(order, limit, before, after, q, since, until)とカーソル処理。
package hub

import (
	"encoding/base64"
	"encoding/binary"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	cursorPrefix = "cur_"
	maxQueryRune = 200
)

type listParams struct {
	Order     string
	Limit     int
	HasBefore bool
	Before    int64
	HasAfter  bool
	After     int64
	Q         string
	HasSince  bool
	Since     int64
	HasUntil  bool
	Until     int64
}

func encodeCursor(seq int64) string {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], uint64(seq))
	return cursorPrefix + base64.RawURLEncoding.EncodeToString(b[:])
}

// decodeCursor は "cur_<base64url(8bytes)>" または互換用の非負整数文字列を受け付ける。
func decodeCursor(raw string) (int64, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, false
	}
	if enc, ok := strings.CutPrefix(raw, cursorPrefix); ok {
		b, err := base64.RawURLEncoding.DecodeString(enc)
		if err != nil || len(b) != 8 {
			return 0, false
		}
		v := binary.BigEndian.Uint64(b)
		if v > (1<<63 - 1) {
			return 0, false
		}
		return int64(v), true
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

func likeContains(s string) string {
	esc := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
	return "%" + esc + "%"
}

func parseRFC3339Param(v string) (int64, bool) {
	t, err := time.Parse(time.RFC3339, strings.TrimSpace(v))
	if err != nil {
		return 0, false
	}
	return t.Unix(), true
}

func (h *Hub) parseListParams(r *http.Request, defaultOrder string) (listParams, *apiError) {
	q := r.URL.Query()
	order := strings.ToLower(strings.TrimSpace(q.Get("order")))
	if order == "" {
		order = defaultOrder
	}
	if order != "asc" && order != "desc" {
		return listParams{}, failEx(400, "bad_request", "order は asc または desc を指定してください", false, false, "")
	}
	defLimit := int(h.setting("list_limit_default"))
	maxLimit := int(h.setting("list_limit_max"))
	if defLimit <= 0 {
		defLimit = 50
	}
	if maxLimit <= 0 {
		maxLimit = 200
	}
	limit := defLimit
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > maxLimit {
			return listParams{}, failEx(400, "bad_request", "limit は 1 以上 "+strconv.Itoa(maxLimit)+" 以下で指定してください", false, false, "")
		}
		limit = n
	}
	p := listParams{Order: order, Limit: limit}
	if raw := strings.TrimSpace(q.Get("before")); raw != "" {
		n, ok := decodeCursor(raw)
		if !ok {
			return listParams{}, failEx(400, "bad_request", "before カーソルが不正です", false, false, "")
		}
		p.HasBefore, p.Before = true, n
	}
	if raw := strings.TrimSpace(q.Get("after")); raw != "" {
		n, ok := decodeCursor(raw)
		if !ok {
			return listParams{}, failEx(400, "bad_request", "after カーソルが不正です", false, false, "")
		}
		p.HasAfter, p.After = true, n
	}
	if raw := strings.TrimSpace(q.Get("q")); raw != "" {
		if !utf8.ValidString(raw) || utf8.RuneCountInString(raw) > maxQueryRune {
			return listParams{}, failEx(400, "bad_request", "検索文字列 q が長すぎるか不正です", false, false, "")
		}
		p.Q = raw
	}
	if raw := strings.TrimSpace(q.Get("since")); raw != "" {
		ts, ok := parseRFC3339Param(raw)
		if !ok {
			return listParams{}, failEx(400, "bad_request", "since は RFC3339 形式で指定してください", false, false, "")
		}
		p.HasSince, p.Since = true, ts
	}
	if raw := strings.TrimSpace(q.Get("until")); raw != "" {
		ts, ok := parseRFC3339Param(raw)
		if !ok {
			return listParams{}, failEx(400, "bad_request", "until は RFC3339 形式で指定してください", false, false, "")
		}
		p.HasUntil, p.Until = true, ts
	}
	if p.HasSince && p.HasUntil && p.Since > p.Until {
		return listParams{}, failEx(400, "bad_request", "since は until 以前である必要があります", false, false, "")
	}
	return p, nil
}

// applyCursorWhere は seq/rowid 列に対する before/after と time 列に対する since/until を追加する。
func (p listParams) applyCursorWhere(seqCol, timeCol string, where *[]string, args *[]any) {
	if p.HasBefore {
		*where = append(*where, seqCol+"<?")
		*args = append(*args, p.Before)
	}
	if p.HasAfter {
		*where = append(*where, seqCol+">?")
		*args = append(*args, p.After)
	}
	if p.HasSince && timeCol != "" {
		*where = append(*where, timeCol+">=?")
		*args = append(*args, p.Since)
	}
	if p.HasUntil && timeCol != "" {
		*where = append(*where, timeCol+"<=?")
		*args = append(*args, p.Until)
	}
}

func (p listParams) orderSQL(seqCol string) string {
	if p.Order == "asc" {
		return seqCol + " ASC"
	}
	return seqCol + " DESC"
}

// listEnvelope は共通レスポンス形式(items, order, has_more, next_before, next_after)を返す。
func listEnvelope[T any](items []T, p listParams, hasMore bool, minSeq, maxSeq int64) map[string]any {
	res := map[string]any{
		"items":    items,
		"order":    p.Order,
		"has_more": hasMore,
	}
	if len(items) > 0 {
		if minSeq > 0 {
			res["next_before"] = encodeCursor(minSeq)
		}
		if maxSeq > 0 {
			res["next_after"] = encodeCursor(maxSeq)
		}
	}
	return res
}

func parseOptionalBool(v string) (val bool, present bool, ok bool) {
	s := strings.ToLower(strings.TrimSpace(v))
	if s == "" {
		return false, false, true
	}
	switch s {
	case "true", "1":
		return true, true, true
	case "false", "0":
		return false, true, true
	default:
		return false, true, false
	}
}

func validateFilterText(v string) bool {
	return v == "" || (utf8.ValidString(v) && utf8.RuneCountInString(v) <= maxQueryRune)
}
