package main

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/mattn/go-runewidth"

	"mcphub/internal/hub"
)

// ---- Hub の応答の形 ----

type Principal struct {
	ID           string  `json:"id"`
	Name         string  `json:"name"`
	Kind         string  `json:"kind"`
	Disabled     bool    `json:"disabled"`
	AgentVersion string  `json:"agent_version,omitempty"`
	CPU          float64 `json:"cpu,omitempty"`
	MemUsed      int64   `json:"mem_used,omitempty"`
	MemTotal     int64   `json:"mem_total,omitempty"`
}

// HubMeta は公開の GET /api/v1/meta の応答 (#31)。
type HubMeta struct {
	Name             string `json:"name"`
	Version          string `json:"version"`
	APIVersion       string `json:"api_version"`
	MinHubctlVersion string `json:"min_shubctl_version"`
	MinWebUIVersion  string `json:"min_webui_version"`
	MinAgentVersion  string `json:"min_agent_version"`
	Time             string `json:"time"`
}

func (s *state) getMeta() (*HubMeta, error) {
	b, _, err := s.api("GET", "/api/v1/meta", nil)
	if err != nil {
		return nil, err
	}
	var m HubMeta
	if json.Unmarshal(b, &m) != nil || m.Version == "" {
		return nil, fmt.Errorf("meta の応答を読めません")
	}
	return &m, nil
}

// shubctlSemverLess は v 付き/なしの x.y.z を比べ、a < b なら true。
func shubctlSemverLess(a, b string) bool {
	parse := func(s string) [3]int {
		s = strings.TrimPrefix(strings.TrimSpace(s), "v")
		if i := strings.IndexAny(s, "-+"); i >= 0 {
			s = s[:i]
		}
		var out [3]int
		for i, p := range strings.SplitN(s, ".", 3) {
			n, _ := strconv.Atoi(p)
			if i < 3 {
				out[i] = n
			}
		}
		return out
	}
	va, vb := parse(a), parse(b)
	for i := 0; i < 3; i++ {
		if va[i] != vb[i] {
			return va[i] < vb[i]
		}
	}
	return false
}

// agentVersionLabel は端末の Agent 版を表示用に整形し、互換下限より古ければ強調する。
func agentVersionLabel(p Principal, meta *HubMeta) string {
	if p.AgentVersion == "" {
		return "-"
	}
	v := "v" + strings.TrimPrefix(p.AgentVersion, "v")
	if meta != nil && meta.MinAgentVersion != "" && shubctlSemverLess(p.AgentVersion, meta.MinAgentVersion) {
		v += " ⚠要更新"
	}
	return v
}

type ClientInfo struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	CreatedAt string `json:"created_at"`
}

type Grant struct {
	Permission string `json:"permission"`
	Effect     string `json:"effect"`
	DeviceID   string `json:"device_id,omitempty"`
	PathPrefix string `json:"path_prefix,omitempty"`
	ExpiresAt  string `json:"expires_at,omitempty"`
}

type Approval struct {
	ID          string   `json:"id"`
	RequesterID string   `json:"requester_id"`
	Permissions []string `json:"permissions"`
	Summary     string   `json:"summary"`
	DeviceID    string   `json:"device_id"`
	Path        string   `json:"path"`
	ExpiresAt   string   `json:"expires_at"`
}

type Stop struct {
	ID     string `json:"id"`
	Scope  string `json:"scope"`
	Target string `json:"target,omitempty"`
	Reason string `json:"reason,omitempty"`
}

type AuditEntry struct {
	Seq     int64  `json:"seq"`
	At      string `json:"at"`
	ActorID string `json:"actor_id"`
	Action  string `json:"action"`
	Target  string `json:"target"`
	Allowed bool   `json:"allowed"`
	Detail  string `json:"detail"`
}

// ---- エラー ----

// apiError は Hub が返したエラー ( {"code","message"} ) を表す。
type apiError struct {
	Status  int
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *apiError) Error() string {
	if e.Status == 401 {
		switch e.Code {
		case "signature_required":
			return fmt.Sprintf("Hub側の署名拒否: %s (401 %s - チャレンジ期限切れ・鍵不一致・端末失効を確認)", e.Message, e.Code)
		case "unauthorized":
			return fmt.Sprintf("Hub側のトークン拒否: %s (401 %s - セッション期限切れ・失効を確認)", e.Message, e.Code)
		}
	}
	if e.Code != "" {
		return fmt.Sprintf("%s (%d %s)", e.Message, e.Status, e.Code)
	}
	return fmt.Sprintf("%s (%d)", e.Message, e.Status)
}

func newAPIError(status int, body []byte) error {
	e := &apiError{Status: status}
	if json.Unmarshal(body, e) != nil || e.Message == "" {
		e.Message = strings.TrimSpace(string(body))
		if e.Message == "" {
			e.Message = fmt.Sprintf("HTTP %d", status)
		}
	}
	return e
}

// apiErrSummary は応答本文から読みやすいエラー1行を作る。
func apiErrSummary(status int, body []byte) string {
	e := &apiError{Status: status}
	if json.Unmarshal(body, e) == nil && e.Message != "" {
		return e.Error()
	}
	s := strings.TrimSpace(string(body))
	if s == "" {
		return fmt.Sprintf("HTTP %d", status)
	}
	if r := []rune(s); len(r) > 160 {
		s = string(r[:160]) + "…"
	}
	return fmt.Sprintf("HTTP %d: %s", status, s)
}

func statusOf(err error) int {
	if e, ok := err.(*apiError); ok {
		return e.Status
	}
	return 0
}

// ---- API 呼び出し ----

// api は JSON を送受信する。2xx 以外は apiError を返す。
func (s *state) api(method, uri string, body any, headers ...string) ([]byte, string, error) {
	var raw []byte
	if body != nil {
		raw = must(json.Marshal(body))
	}
	code, b, etag, err := s.callFull(method, uri, raw, headers)
	if err != nil {
		return nil, "", err
	}
	if code >= 400 {
		return nil, etag, newAPIError(code, b)
	}
	return b, etag, nil
}

func (s *state) listPrincipals() ([]Principal, error) {
	b, _, err := s.api("GET", "/api/admin/principals", nil)
	if err != nil {
		return nil, err
	}
	var out struct {
		Items []Principal `json:"items"`
	}
	if json.Unmarshal(b, &out) != nil {
		return nil, fmt.Errorf("主体一覧の応答を読めません")
	}
	if out.Items == nil {
		out.Items = []Principal{}
	}
	return out.Items, nil
}

func (s *state) addPrincipal(name, kind string) (Principal, error) {
	var p Principal
	b, _, err := s.api("POST", "/api/admin/principals", map[string]string{"name": name, "kind": kind})
	if err != nil {
		return p, err
	}
	if json.Unmarshal(b, &p) != nil {
		return p, fmt.Errorf("応答を読めません")
	}
	return p, nil
}

func (s *state) setDisabled(id string, disabled bool) error {
	_, _, err := s.api("PUT", "/api/admin/principals/"+id, map[string]bool{"disabled": disabled})
	return err
}

// deletePrincipal は主体を完全に削除する (端末の抹消)。
func (s *state) deletePrincipal(id string) error {
	_, _, err := s.api("DELETE", "/api/admin/principals/"+id, nil)
	return err
}

func (s *state) issueToken(id, label string) (string, string, error) {
	body := map[string]string{}
	if label != "" {
		body["label"] = label
	}
	b, _, err := s.api("POST", "/api/admin/principals/"+id+"/tokens", body)
	if err != nil {
		return "", "", err
	}
	var out struct{ ID, Token string }
	if json.Unmarshal(b, &out) != nil || out.Token == "" {
		return "", "", fmt.Errorf("トークンの応答を読めません")
	}
	return out.ID, out.Token, nil
}

func (s *state) listClients() ([]ClientInfo, error) {
	b, _, err := s.api("GET", "/api/admin/clients", nil)
	if err != nil {
		return nil, err
	}
	var out struct {
		Items []ClientInfo `json:"items"`
	}
	if json.Unmarshal(b, &out) != nil {
		return nil, fmt.Errorf("クライアント一覧の応答を読めません")
	}
	if out.Items == nil {
		out.Items = []ClientInfo{}
	}
	return out.Items, nil
}

func (s *state) revokeClient(id string) error {
	_, _, err := s.api("DELETE", "/api/admin/clients/"+id, nil)
	return err
}

func (s *state) listGrants(id string) ([]Grant, string, error) {
	b, etag, err := s.api("GET", "/api/admin/principals/"+id+"/grants", nil)
	if err != nil {
		return nil, "", err
	}
	var out []Grant
	if json.Unmarshal(b, &out) != nil {
		return nil, "", fmt.Errorf("権限の応答を読めません")
	}
	if out == nil {
		out = []Grant{}
	}
	return out, etag, nil
}

// putGrants は権限を丸ごと置き換える。etag は GET で返った If-Match の値。
func (s *state) putGrants(id, etag string, grants []Grant) ([]Grant, string, error) {
	b, newTag, err := s.api("PUT", "/api/admin/principals/"+id+"/grants", grants, "If-Match", etag)
	if err != nil {
		return nil, "", err
	}
	var out []Grant
	if json.Unmarshal(b, &out) != nil {
		out = grants
	}
	return out, newTag, nil
}

func (s *state) listApprovals() ([]Approval, error) {
	b, _, err := s.api("GET", "/api/admin/approvals", nil)
	if err != nil {
		return nil, err
	}
	var out struct {
		Items []Approval `json:"items"`
	}
	if json.Unmarshal(b, &out) != nil {
		return nil, fmt.Errorf("承認待ち一覧の応答を読めません")
	}
	if out.Items == nil {
		out.Items = []Approval{}
	}
	return out.Items, nil
}

func (s *state) decideApproval(id, decision string) error {
	_, _, err := s.api("POST", "/api/admin/approvals/"+id, map[string]string{"decision": decision})
	return err
}

func (s *state) listStops() ([]Stop, error) {
	b, _, err := s.api("GET", "/api/admin/stops", nil)
	if err != nil {
		return nil, err
	}
	var out struct {
		Items []Stop `json:"items"`
	}
	if json.Unmarshal(b, &out) != nil {
		return nil, fmt.Errorf("緊急停止の応答を読めません")
	}
	if out.Items == nil {
		out.Items = []Stop{}
	}
	return out.Items, nil
}

func (s *state) addStop(scope, target, reason string) (Stop, error) {
	var st Stop
	b, _, err := s.api("POST", "/api/admin/stops", Stop{Scope: scope, Target: target, Reason: reason})
	if err != nil {
		return st, err
	}
	if json.Unmarshal(b, &st) != nil {
		return st, fmt.Errorf("応答を読めません")
	}
	return st, nil
}

func (s *state) deleteStop(id string) error {
	_, _, err := s.api("DELETE", "/api/admin/stops/"+url.PathEscape(id), nil)
	return err
}

// listAudit は監査ログを新しい順に全部取る (サーバーは1ページ200件まで)。
func (s *state) listAudit() ([]AuditEntry, error) {
	all := []AuditEntry{}
	after := ""
	for page := 0; page < 25; page++ {
		uri := "/api/admin/audit?order=desc"
		if after != "" {
			uri += "&after=" + url.QueryEscape(after)
		}
		b, _, err := s.api("GET", uri, nil)
		if err != nil {
			return nil, err
		}
		var out struct {
			Items []AuditEntry `json:"items"`
			Next  string       `json:"next_after"`
		}
		if json.Unmarshal(b, &out) != nil {
			return nil, fmt.Errorf("監査ログの応答を読めません")
		}
		if len(out.Items) == 0 {
			break
		}
		all = append(all, out.Items...)
		if out.Next == "" || out.Next == after {
			break
		}
		after = out.Next
	}
	return all, nil
}

// approvePairing はペアリングコードを承認する。
// 小文字・ハイフン・空白・全角英数字を正規化してから送る。
func (s *state) approvePairing(code string) error {
	normalized, ok := hub.NormalizePairingCode(code)
	if !ok {
		return fmt.Errorf("ペアリングコードは英数字8文字で入力してください（例: ABCD-2345）")
	}
	_, _, err := s.api("POST", "/api/admin/pairing/approve", map[string]string{"code": normalized})
	return err
}

// ---- 表示のための小さな道具 ----

var kindJP = map[string]string{"admin": "管理者", "human": "人間", "ai": "AI", "device": "PC"}

func kindLabel(k string) string {
	if j, ok := kindJP[k]; ok {
		return j
	}
	return k
}

var effectJP = map[string]string{"allow": "許可", "deny": "拒否", "approve": "承認必須"}

func effectLabel(e string) string {
	if j, ok := effectJP[e]; ok {
		return j
	}
	return e
}

var scopeJP = map[string]string{"all": "全体", "principal": "主体", "device": "PC", "permission": "権限"}

func scopeLabel(s string) string {
	if j, ok := scopeJP[s]; ok {
		return j
	}
	return s
}

var actionJP = map[string]string{
	"auth.login": "ログイン", "auth.reauth": "本人確認", "auth.signature": "署名NG",
	"auth.bootstrap": "初期登録", "auth.recover": "復旧",
	"principal.create": "主体作成", "principal.delete": "主体抹消", "principal.disable": "有効/無効切替",
	"token.create": "トークン発行", "token.revoke": "トークン失効",
	"grants.replace": "権限更新", "stop.create": "緊急停止", "stop.delete": "停止解除",
	"approval.request": "承認依頼", "approval.allow": "承認許可", "approval.deny": "承認拒否",
	"pairing.approve": "端末承認", "client.revoke": "クライアント削除",
	"settings.update": "設定変更", "admin.access": "管理API拒否", "ai.invoke": "AI呼び出し",
	"idempotency.save": "冪等記録",
}

func actionLabel(a string) string {
	if j, ok := actionJP[a]; ok {
		return j
	}
	return a
}

// fmtTime は RFC3339 の時刻を分かりやすい現地時刻にする。
func fmtTime(rfc string) string {
	if rfc == "" {
		return "-"
	}
	t, err := time.Parse(time.RFC3339, rfc)
	if err != nil {
		return rfc
	}
	return t.Local().Format("2006-01-02 15:04")
}

func principalLabel(p Principal) string {
	return fmt.Sprintf("%s (%s)", p.Name, p.ID)
}

// actorLabel は監査ログの実行者IDを名前にする。空なら "-"。
func actorLabel(principals []Principal, id string) string {
	if id == "" {
		return "-"
	}
	for _, p := range principals {
		if p.ID == id {
			return p.Name
		}
	}
	return id + " (削除済み)"
}

func stopTargetLabel(principals []Principal, st Stop) string {
	if st.Scope == "all" {
		return "すべて"
	}
	if st.Scope == "permission" {
		return st.Target
	}
	for _, p := range principals {
		if p.ID == st.Target {
			return principalLabel(p)
		}
	}
	return st.Target
}

// ---- 表の整形 (日本語の全角幅を考慮して桁をそろえる) ----

func padCell(s string, w int) string {
	if n := w - runewidth.StringWidth(s); n > 0 {
		return s + strings.Repeat(" ", n)
	}
	return s
}

func formatRows(headers []string, rows [][]string) []string {
	w := make([]int, len(headers))
	for i, h := range headers {
		w[i] = runewidth.StringWidth(h)
	}
	for _, r := range rows {
		for i, c := range r {
			if i < len(w) && runewidth.StringWidth(c) > w[i] {
				w[i] = runewidth.StringWidth(c)
			}
		}
	}
	join := func(cells []string) string {
		out := make([]string, len(headers))
		for i := range headers {
			c := ""
			if i < len(cells) {
				c = cells[i]
			}
			out[i] = padCell(c, w[i])
		}
		return strings.TrimRight(strings.Join(out, "  "), " ")
	}
	lines := []string{join(headers)}
	sep := make([]string, len(headers))
	for i := range headers {
		sep[i] = strings.Repeat("-", w[i])
	}
	lines = append(lines, strings.TrimRight(strings.Join(sep, "  "), " "))
	for _, r := range rows {
		lines = append(lines, join(r))
	}
	return lines
}

func printTable(headers []string, rows [][]string) {
	for _, l := range formatRows(headers, rows) {
		fmt.Println(l)
	}
}

// truncateWidth は表示幅 w を超える文字列を「…」付きで切る。
func truncateWidth(s string, w int) string {
	if w <= 0 || runewidth.StringWidth(s) <= w {
		return s
	}
	r := []rune(s)
	for len(r) > 0 && runewidth.StringWidth(string(r)) > w-1 {
		r = r[:len(r)-1]
	}
	return string(r) + "…"
}
