package main

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/mattn/go-runewidth"
	"golang.org/x/term"

	"mcphub/internal/hub"
)

// ---- 画面の種類 ----

type screenID int

// v0.2.2 #40: 14 タブ。
const (
	scrStatus screenID = iota
	scrDevices
	scrOps
	scrAI
	scrMail
	scrCalls
	scrBoard
	scrFiles
	scrGrants
	scrApprovals
	scrStops
	scrAudit
	scrGuides
	scrSettings
	numScreens
)

var screenNames = [numScreens]string{
	"概要", "PC", "操作", "AI", "メール", "呼び出し", "掲示板", "共有ファイル",
	"権限", "承認待ち", "緊急停止", "監査ログ", "ブリーフィング・ガイド", "設定・端末・セッション",
}

// screenShortNames はタブ行に並べる短い名前 (幅に収めるため)。
var screenShortNames = [numScreens]string{
	"概要", "PC", "操作", "AI", "メール", "呼出", "掲示板", "ファイル",
	"権限", "承認", "停止", "監査", "ガイド", "設定",
}

func isTTY() bool {
	return term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stdout.Fd()))
}

var (
	styleTitle    = lipgloss.NewStyle().Bold(true)
	styleTabOn    = lipgloss.NewStyle().Bold(true).Reverse(true)
	styleTabOff   = lipgloss.NewStyle().Faint(true)
	styleSelected = lipgloss.NewStyle().Bold(true).Reverse(true)
	styleDim      = lipgloss.NewStyle().Faint(true)
	styleErr      = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("9"))
	styleBox      = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).Padding(0, 1)
)

// ---- メッセージ ----

type pinAnswer struct {
	value string
	err   error
}

type pinRequestMsg struct{ reply chan pinAnswer }

type loadedMsg struct {
	err        error
	note       string      // err が nil のときの状態メッセージ (空なら「更新 HH:MM:SS」)
	meta       *HubMeta    // Hub の版情報 (取れなければ nil)
	principals []Principal // nil なら変更なし
	clients    []ClientInfo
	approvals  []Approval
	stops      []Stop
	audit      []AuditEntry
	grants     []Grant
	etag       string
	targetID   string
	data       any // 追加タブ (操作/メール/呼び出し/掲示板/ファイル/ガイド/設定) のデータ
}

type actionDoneMsg struct {
	err    error
	msg    string
	reload bool
}

type tokenIssuedMsg struct {
	err   error
	owner string
	tokID string
	token string
	label string
}

type stopAddedMsg struct {
	err  error
	stop Stop
}

// ---- オーバーレイの状態 ----

type confirmState struct {
	title   string
	message string
	action  string
	id      string
	name    string
	done    string
	stop    *Stop // stop.create のときの対象
}

type promptState struct {
	title  string
	hint   string
	action string
	id     string
	name   string
	value  string
}

type pinState struct {
	reply chan pinAnswer
	value string
}

type tokenState struct {
	owner string
	id    string
	token string
	label string
}

type stopCandidate struct {
	label  string
	scope  string
	target string
}

// ---- モデル ----

type tuiModel struct {
	st      *state
	program *tea.Program

	scr    screenID
	width  int
	height int

	loading   bool
	status    string
	statusErr bool

	meta       *HubMeta
	principals []Principal
	clients    []ClientInfo
	approvals  []Approval
	stops      []Stop
	audit      []AuditEntry

	cursor [numScreens]int

	// 権限タブ
	grantTargetID string
	grantGrants   []Grant
	grantETag     string
	grantChecked  map[string]bool
	grantDirty    bool

	// 追加タブ (v0.2.2 #40)
	ops              []logRow
	mails            []mailRow
	mailBox          string
	calls            []map[string]any
	threads          []map[string]any
	files            []map[string]any
	fileStats        map[string]any
	briefing         map[string]any
	guides           []map[string]any
	pendingProposals int
	settings         map[string]settingMeta
	settingKeys      []string
	sessions         []map[string]any
	settingsView     int // 0: 設定, 1: 端末, 2: セッション

	// オーバーレイ
	helpOpen     bool
	helpScroll   int
	confirm      *confirmState
	prompt       *promptState
	pin          *pinState
	token        *tokenState
	presetOpen   bool
	presetCursor int
	stopAdd      bool
	stopCursor   int
	detail       *detailState
}

func newTUIModel(st *state) *tuiModel {
	return &tuiModel{
		st:           st,
		width:        100,
		height:       30,
		grantChecked: map[string]bool{},
		mailBox:      "inbox",
		status:       "読み込み中...",
	}
}

// runTUI は対話画面を開く。PIN は画面内の入力欄で聞く。
func runTUI() error {
	st := load()
	st.quiet = true
	m := newTUIModel(st)
	st.pinFunc = m.askPIN
	p := tea.NewProgram(m, tea.WithAltScreen())
	m.program = p
	_, err := p.Run()
	return err
}

// askPIN は tea.Cmd の中から画面内の PIN 入力欄を呼び出す。
func (m *tuiModel) askPIN() (string, error) {
	if m.program == nil {
		return "", errors.New("PIN を聞けません")
	}
	reply := make(chan pinAnswer, 1)
	m.program.Send(pinRequestMsg{reply: reply})
	a := <-reply
	return a.value, a.err
}

func (m *tuiModel) Init() tea.Cmd {
	m.status = "読み込み中..."
	return tea.Batch(m.reload(), tickCmd())
}

func (m *tuiModel) reload() tea.Cmd {
	if m.loading {
		return nil
	}
	m.loading = true
	return loadCmd(m.st, m.scr, m.grantTargetID, m.mailBox, m.settingsView)
}

func (m *tuiModel) goScreen(s screenID) tea.Cmd {
	if m.loading {
		return nil
	}
	m.scr = s
	m.status = "読み込み中..."
	m.statusErr = false
	return m.reload()
}

// loadCmd は画面に必要なデータをまとめて取る。
func loadCmd(st *state, scr screenID, grantTargetID, mailBox string, settingsView int) tea.Cmd {
	return func() tea.Msg {
		msg := loadedMsg{}
		if meta, err := st.getMeta(); err == nil {
			msg.meta = meta
		}
		switch scr {
		case scrStatus:
			p, err := st.listPrincipals()
			if err != nil {
				msg.err = err
				return msg
			}
			c, err := st.listClients()
			if err != nil {
				msg.err = err
				return msg
			}
			a, err := st.listApprovals()
			if err != nil {
				msg.err = err
				return msg
			}
			s, err := st.listStops()
			if err != nil {
				msg.err = err
				return msg
			}
			msg.principals, msg.clients, msg.approvals, msg.stops = p, c, a, s
		case scrDevices, scrAI:
			p, err := st.listPrincipals()
			if err != nil {
				msg.err = err
				return msg
			}
			msg.principals = p
		case scrGrants:
			p, err := st.listPrincipals()
			if err != nil {
				msg.err = err
				return msg
			}
			msg.principals = p
			ts := grantTargetsOf(p)
			t := pickGrantTarget(ts, grantTargetID)
			msg.targetID = t.ID
			if t.ID == "" {
				msg.grants = []Grant{}
				return msg
			}
			g, etag, err := st.listGrants(t.ID)
			if err != nil {
				msg.err = err
				return msg
			}
			msg.grants, msg.etag = g, etag
		case scrApprovals:
			a, err := st.listApprovals()
			if err != nil {
				msg.err = err
				return msg
			}
			msg.approvals = a
			if p, err := st.listPrincipals(); err == nil {
				msg.principals = p
			}
		case scrStops:
			s, err := st.listStops()
			if err != nil {
				msg.err = err
				return msg
			}
			msg.stops = s
			if p, err := st.listPrincipals(); err == nil {
				msg.principals = p
			}
		case scrAudit:
			a, err := st.listAudit()
			if err != nil {
				msg.err = err
				return msg
			}
			for i, j := 0, len(a)-1; i < j; i, j = i+1, j-1 { // 新しい順に
				a[i], a[j] = a[j], a[i]
			}
			msg.audit = a
			if p, err := st.listPrincipals(); err == nil {
				msg.principals = p
			}
		default:
			data, err := loadTabData(st, scr, mailBox, settingsView)
			if err != nil {
				msg.err = err
				return msg
			}
			msg.data = data
		}
		return msg
	}
}

func (m *tuiModel) setErr(err error) {
	m.status = strings.ReplaceAll(err.Error(), "\n", " / ")
	m.statusErr = true
}

func (m *tuiModel) handleLoaded(msg loadedMsg) (tea.Model, tea.Cmd) {
	m.loading = false
	if msg.meta != nil {
		m.meta = msg.meta
	}
	if msg.principals != nil {
		m.principals = msg.principals
	}
	if msg.clients != nil {
		m.clients = msg.clients
	}
	if msg.approvals != nil {
		m.approvals = msg.approvals
	}
	if msg.stops != nil {
		m.stops = msg.stops
	}
	if msg.audit != nil {
		m.audit = msg.audit
	}
	if msg.grants != nil {
		m.grantGrants = msg.grants
		m.grantETag = msg.etag
		m.grantChecked = checkboxState(msg.grants)
		m.grantDirty = false
		m.grantTargetID = msg.targetID
	}
	if msg.data != nil {
		m.applyTabData(msg.data)
	}
	m.clampCursors()
	if msg.err != nil {
		m.setErr(msg.err)
		return m, nil
	}
	if msg.note != "" {
		m.status = msg.note
	} else {
		m.status = "更新 " + time.Now().Format("15:04:05")
	}
	m.statusErr = false
	return m, nil
}

func (m *tuiModel) handleActionDone(msg actionDoneMsg) (tea.Model, tea.Cmd) {
	m.loading = false
	if msg.err != nil {
		m.setErr(msg.err)
		return m, nil
	}
	if msg.msg != "" {
		m.status = msg.msg
		m.statusErr = false
	}
	if msg.reload {
		return m, m.reload()
	}
	return m, nil
}

func (m *tuiModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		return m, nil
	case pinRequestMsg:
		m.pin = &pinState{reply: msg.reply}
		return m, nil
	case loadedMsg:
		return m.handleLoaded(msg)
	case actionDoneMsg:
		return m.handleActionDone(msg)
	case tokenIssuedMsg:
		m.loading = false
		if msg.err != nil {
			m.setErr(msg.err)
			return m, nil
		}
		m.token = &tokenState{owner: msg.owner, id: msg.tokID, token: msg.token, label: msg.label}
		m.status = "トークンを発行しました（表示は一度だけ）"
		m.statusErr = false
		return m, nil
	case stopAddedMsg:
		m.loading = false
		if msg.err != nil {
			m.setErr(msg.err)
			return m, nil
		}
		m.status = "緊急停止を追加しました: " + scopeLabel(msg.stop.Scope)
		m.statusErr = false
		return m, m.reload()
	case detailMsg:
		m.loading = false
		if msg.err != nil {
			m.setErr(msg.err)
			return m, nil
		}
		m.detail = &detailState{title: msg.title, lines: msg.lines}
		return m, nil
	case tickMsg:
		// 自動更新 (短周期)。オーバーレイ中や読み込み中は次回に回す
		if m.detail == nil && !m.helpOpen && m.confirm == nil && m.prompt == nil && m.pin == nil && m.token == nil && !m.presetOpen && !m.stopAdd && !m.loading {
			return m, tea.Batch(m.reload(), tickCmd())
		}
		return m, tickCmd()
	case tea.KeyMsg:
		return m.handleKey(msg)
	}
	return m, nil
}

// editField はテキスト入力欄の1キーを反映する。
func editField(msg tea.KeyMsg, value string) string {
	switch msg.Type {
	case tea.KeyRunes:
		if !msg.Alt {
			value += string(msg.Runes)
		}
	case tea.KeySpace:
		value += " "
	case tea.KeyBackspace:
		if r := []rune(value); len(r) > 0 {
			value = string(r[:len(r)-1])
		}
	}
	return value
}

func (m *tuiModel) handleKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	k := msg.String()
	if k == "ctrl+c" {
		if m.pin != nil {
			p := m.pin
			m.pin = nil
			select {
			case p.reply <- pinAnswer{err: errors.New("PIN の入力がキャンセルされました")}:
			default:
			}
		}
		return m, tea.Quit
	}
	switch {
	case m.helpOpen:
		return m.keyHelp(msg, k)
	case m.pin != nil:
		return m.keyPIN(msg, k)
	case m.token != nil:
		m.token = nil // 画面から閉じたら token は手元からも消す
		return m, nil
	case m.confirm != nil:
		return m.keyConfirm(msg, k)
	case m.prompt != nil:
		return m.keyPrompt(msg, k)
	case m.presetOpen:
		return m.keyPreset(msg, k)
	case m.stopAdd:
		return m.keyStopAdd(msg, k)
	case m.detail != nil:
		return m.keyDetail(msg, k)
	}
	return m.keyNormal(msg, k)
}

// ---- ヘルプ ----

func (m *tuiModel) keyHelp(msg tea.KeyMsg, k string) (tea.Model, tea.Cmd) {
	switch k {
	case "?", "esc", "q":
		m.helpOpen = false
	case "up", "k":
		if m.helpScroll > 0 {
			m.helpScroll--
		}
	case "down", "j":
		m.helpScroll++
	case "pgdown", " ":
		m.helpScroll += pageLen(m.height)
	case "pgup":
		m.helpScroll -= pageLen(m.height)
	}
	if max := m.helpMaxScroll(); m.helpScroll > max {
		m.helpScroll = max
	}
	if m.helpScroll < 0 {
		m.helpScroll = 0
	}
	return m, nil
}

func pageLen(h int) int {
	if h < 14 {
		return 4
	}
	return h - 8
}

func (m *tuiModel) helpMaxScroll() int {
	lines := m.helpLines(m.width - 2)
	max := len(lines) - (m.height - 4)
	if max < 0 {
		max = 0
	}
	return max
}

// ---- PIN 入力 ----

func (m *tuiModel) keyPIN(msg tea.KeyMsg, k string) (tea.Model, tea.Cmd) {
	p := m.pin
	switch k {
	case "enter":
		m.pin = nil
		p.reply <- pinAnswer{value: p.value}
		m.status = "本人確認中..."
		m.statusErr = false
	case "esc":
		m.pin = nil
		p.reply <- pinAnswer{err: errors.New("PIN の入力がキャンセルされました")}
	default:
		p.value = editField(msg, p.value)
	}
	return m, nil
}

// ---- 確認ダイアログ (y/n) ----

func (m *tuiModel) keyConfirm(msg tea.KeyMsg, k string) (tea.Model, tea.Cmd) {
	c := m.confirm
	switch k {
	case "y", "Y":
		m.confirm = nil
		return m, m.runConfirm(c)
	case "n", "N", "esc", "q":
		m.confirm = nil
		m.status = "キャンセルしました"
		m.statusErr = false
	}
	return m, nil
}

func (m *tuiModel) runConfirm(c *confirmState) tea.Cmd {
	st := m.st
	m.loading = true
	m.status = "実行中..."
	m.statusErr = false
	if c.action == "stop.create" && c.stop != nil {
		s := *c.stop
		return func() tea.Msg {
			stp, err := st.addStop(s.Scope, s.Target, s.Reason)
			return stopAddedMsg{err: err, stop: stp}
		}
	}
	return func() tea.Msg {
		var err error
		switch c.action {
		case "device.disable", "ai.disable":
			err = st.setDisabled(c.id, true)
		case "device.enable", "ai.enable":
			err = st.setDisabled(c.id, false)
		case "device.delete", "ai.delete":
			err = st.deletePrincipal(c.id)
		case "client.delete":
			err = st.revokeClient(c.id)
			if statusOf(err) == 409 {
				err = errors.New("最後の1台のクライアントは削除できません（サーバー上で `mcphub recover` を使ってください）")
			}
		case "approval.allow":
			err = st.decideApproval(c.id, "allow")
		case "approval.deny":
			err = st.decideApproval(c.id, "deny")
		case "stop.delete":
			err = st.deleteStop(c.id)
		case "call.cancel":
			_, _, err = st.api("POST", "/api/admin/calls/"+url.PathEscape(c.id)+"/cancel", map[string]any{})
		case "session.delete":
			_, _, err = st.api("DELETE", "/api/admin/sessions/"+url.PathEscape(c.id), nil)
		}
		if err != nil {
			return actionDoneMsg{err: err}
		}
		return actionDoneMsg{msg: c.done, reload: true}
	}
}

// ---- 文字入力ダイアログ ----

func (m *tuiModel) keyPrompt(msg tea.KeyMsg, k string) (tea.Model, tea.Cmd) {
	p := m.prompt
	switch k {
	case "enter":
		m.prompt = nil
		return m, m.runPrompt(p, strings.TrimSpace(p.value))
	case "esc":
		m.prompt = nil
		m.status = "キャンセルしました"
		m.statusErr = false
	default:
		p.value = editField(msg, p.value)
	}
	return m, nil
}

func (m *tuiModel) runPrompt(p *promptState, value string) tea.Cmd {
	st := m.st
	switch p.action {
	case "pairing.approve":
		if value == "" {
			m.setErr(errors.New("コードを入力してください"))
			return nil
		}
		normalized, ok := hub.NormalizePairingCode(value)
		if !ok {
			m.setErr(errors.New("ペアリングコードは英数字8文字で入力してください（例: ABCD-2345）"))
			return nil
		}
		code := hub.FormatPairingCode(normalized)
		m.loading = true
		return func() tea.Msg {
			err := st.approvePairing(normalized)
			if statusOf(err) == 404 {
				err = fmt.Errorf("コード %s は見つかりません（期限切れか入力ミスの可能性があります）", code)
			}
			if err != nil {
				return actionDoneMsg{err: err}
			}
			return actionDoneMsg{msg: "コード " + code + " を承認しました", reload: true}
		}
	case "ai.add":
		if value == "" {
			m.setErr(errors.New("名前を入力してください"))
			return nil
		}
		m.loading = true
		return func() tea.Msg {
			pr, err := st.addPrincipal(value, "ai")
			if statusOf(err) == 409 {
				err = fmt.Errorf("同じ名前の主体がすでにあります: %s", value)
			}
			if err != nil {
				return actionDoneMsg{err: err}
			}
			return actionDoneMsg{msg: "AI を追加しました: " + principalLabel(pr), reload: true}
		}
	case "ai.token":
		m.loading = true
		id, name := p.id, p.name
		return func() tea.Msg {
			tokID, tok, err := st.issueToken(id, value)
			return tokenIssuedMsg{err: err, owner: name + " (" + id + ")", tokID: tokID, token: tok, label: value}
		}
	}
	return nil
}

// ---- プリセット選択 ----

func (m *tuiModel) keyPreset(msg tea.KeyMsg, k string) (tea.Model, tea.Cmd) {
	switch k {
	case "up", "k":
		if m.presetCursor > 0 {
			m.presetCursor--
		}
	case "down", "j":
		if m.presetCursor < len(presets)-1 {
			m.presetCursor++
		}
	case "enter":
		m.applyPreset(presets[m.presetCursor])
		m.presetOpen = false
	case "esc", "q":
		m.presetOpen = false
	default:
		if r := []rune(k); len(r) == 1 && r[0] >= '1' && int(r[0]-'1') < len(presets) {
			m.applyPreset(presets[int(r[0]-'1')])
			m.presetOpen = false
		}
	}
	return m, nil
}

func (m *tuiModel) applyPreset(pr preset) {
	m.grantChecked = map[string]bool{}
	for _, p := range pr.Perms {
		m.grantChecked[p] = true
	}
	m.grantDirty = true
	m.status = "プリセット " + pr.Name + " を当てました（s で保存）"
	m.statusErr = false
}

// ---- 緊急停止の追加候補 ----

func (m *tuiModel) stopCandidates() []stopCandidate {
	out := []stopCandidate{{label: "すべての操作を止める (all)", scope: "all"}}
	for _, p := range m.principals {
		if p.ID == "" || p.Kind == "admin" {
			continue
		}
		scope := "principal"
		if p.Kind == "device" {
			scope = "device"
		}
		out = append(out, stopCandidate{label: kindLabel(p.Kind) + ": " + principalLabel(p), scope: scope, target: p.ID})
	}
	for _, perm := range allPermissions {
		out = append(out, stopCandidate{label: "権限: " + perm, scope: "permission", target: perm})
	}
	return out
}

func (m *tuiModel) keyStopAdd(msg tea.KeyMsg, k string) (tea.Model, tea.Cmd) {
	cands := m.stopCandidates()
	switch k {
	case "up", "k":
		if m.stopCursor > 0 {
			m.stopCursor--
		}
	case "down", "j":
		if m.stopCursor < len(cands)-1 {
			m.stopCursor++
		}
	case "enter":
		if m.stopCursor >= 0 && m.stopCursor < len(cands) {
			c := cands[m.stopCursor]
			m.stopAdd = false
			m.confirm = &confirmState{
				title:   "緊急停止を追加",
				message: c.label + "\nを緊急停止しますか？\n（解除するまで、該当する操作はすべて拒否されます）",
				action:  "stop.create",
				id:      c.target,
				name:    c.label,
				done:    "緊急停止を追加しました: " + c.label,
				stop:    &Stop{Scope: c.scope, Target: c.target},
			}
		}
	case "esc", "q":
		m.stopAdd = false
	}
	return m, nil
}

// ---- 通常のキー ----

func (m *tuiModel) keyNormal(msg tea.KeyMsg, k string) (tea.Model, tea.Cmd) {
	switch k {
	case "?":
		m.helpOpen = true
		m.helpScroll = 0
		return m, nil
	case "q":
		return m, tea.Quit
	}
	if m.loading {
		return m, nil
	}
	switch k {
	case "tab":
		return m, m.goScreen((m.scr + 1) % numScreens)
	case "shift+tab":
		return m, m.goScreen((m.scr + numScreens - 1) % numScreens)
	case "left":
		return m, m.goScreen((m.scr + numScreens - 1) % numScreens)
	case "right":
		return m, m.goScreen((m.scr + 1) % numScreens)
	case "r":
		return m, m.reload()
	case "up", "k":
		m.moveCursor(-1)
		return m, nil
	case "down", "j":
		m.moveCursor(1)
		return m, nil
	}
	if r := []rune(k); len(r) == 1 && r[0] >= '1' && r[0] <= '9' {
		s := screenID(r[0] - '1')
		if s < numScreens {
			return m, m.goScreen(s)
		}
	}
	switch m.scr {
	case scrDevices:
		return m.keyDevices(k)
	case scrAI:
		return m.keyAI(k)
	case scrOps:
		return m.keyOps(k)
	case scrMail:
		return m.keyMail(k)
	case scrCalls:
		return m.keyCalls(k)
	case scrBoard:
		return m.keyBoard(k)
	case scrFiles:
		return m.keyFiles(k)
	case scrGrants:
		return m.keyGrants(k)
	case scrApprovals:
		return m.keyApprovals(k)
	case scrStops:
		return m.keyStops(k)
	case scrAudit:
		return m.keyAudit(k)
	case scrGuides:
		return m.keyGuides(k)
	case scrSettings:
		return m.keySettings(k)
	}
	return m, nil
}

func (m *tuiModel) itemCount(s screenID) int {
	switch s {
	case scrDevices:
		return len(filterKind(m.principals, "device"))
	case scrAI:
		return len(filterKind(m.principals, "ai"))
	case scrOps:
		return len(m.ops)
	case scrMail:
		return len(m.mails)
	case scrCalls:
		return len(m.calls)
	case scrBoard:
		return len(m.threads)
	case scrFiles:
		return len(m.files)
	case scrGrants:
		return len(allPermissions)
	case scrApprovals:
		return len(m.approvals)
	case scrStops:
		return len(m.stops)
	case scrAudit:
		return len(m.audit)
	case scrGuides:
		return len(m.guides)
	case scrSettings:
		switch m.settingsView {
		case 1:
			return len(m.clients)
		case 2:
			return len(m.sessions)
		default:
			return len(m.settingKeys)
		}
	}
	return 0
}

func (m *tuiModel) clampCursors() {
	for s := screenID(0); s < numScreens; s++ {
		n := m.itemCount(s)
		if n <= 0 {
			m.cursor[s] = 0
		} else {
			if m.cursor[s] < 0 {
				m.cursor[s] = 0
			}
			if m.cursor[s] >= n {
				m.cursor[s] = n - 1
			}
		}
	}
}

func (m *tuiModel) moveCursor(delta int) {
	n := m.itemCount(m.scr)
	if n <= 0 {
		m.cursor[m.scr] = 0
		return
	}
	c := m.cursor[m.scr] + delta
	if c < 0 {
		c = 0
	}
	if c >= n {
		c = n - 1
	}
	m.cursor[m.scr] = c
}

func (m *tuiModel) keyDevices(k string) (tea.Model, tea.Cmd) {
	devs := filterKind(m.principals, "device")
	switch k {
	case "a":
		m.prompt = &promptState{title: "ペアリングコードを承認", hint: "端末に表示された英数字 8 文字のコード (XXXX-XXXX でも可):", action: "pairing.approve"}
		return m, nil
	}
	if len(devs) == 0 {
		return m, nil
	}
	p := devs[m.cursor[scrDevices]]
	switch k {
	case "e", "enter":
		if p.Disabled {
			m.loading = true
			return m, m.toggleCmd(p, false)
		}
		m.confirm = &confirmState{
			title:   "PC を無効にする",
			message: principalLabel(p) + " を無効にしますか？\n一時停止です。あとで e（または hubctl device enable）で戻せます。",
			action:  "device.disable", id: p.ID, name: p.Name, done: p.Name + " を無効にしました",
		}
	case "x", "delete":
		m.confirm = &confirmState{
			title:   "PC を抹消（完全に削除）",
			message: "「" + p.Name + "」(" + p.ID + ") を完全に抹消しますか？\nトークン・権限・登録情報もすべて削除され、元に戻せません。",
			action:  "device.delete", id: p.ID, name: p.Name, done: p.Name + " を抹消しました",
		}
	}
	return m, nil
}

func (m *tuiModel) toggleCmd(p Principal, disabled bool) tea.Cmd {
	st := m.st
	name := p.Name
	id := p.ID
	verb := "有効にしました"
	if disabled {
		verb = "無効にしました"
	}
	return func() tea.Msg {
		err := st.setDisabled(id, disabled)
		if err != nil {
			return actionDoneMsg{err: err}
		}
		return actionDoneMsg{msg: name + " を" + verb, reload: true}
	}
}

func (m *tuiModel) keyAI(k string) (tea.Model, tea.Cmd) {
	ais := filterKind(m.principals, "ai")
	switch k {
	case "n":
		m.prompt = &promptState{title: "AI を追加", hint: "AI の名前（例: claude）:", action: "ai.add"}
		return m, nil
	}
	if len(ais) == 0 {
		return m, nil
	}
	p := ais[m.cursor[scrAI]]
	switch k {
	case "t":
		m.prompt = &promptState{title: "トークンを発行", hint: "「" + p.Name + "」のトークンのラベル（空欄可）:", action: "ai.token", id: p.ID, name: p.Name}
	case "e", "enter":
		if p.Disabled {
			m.loading = true
			return m, m.toggleCmd(p, false)
		}
		m.confirm = &confirmState{
			title:   "AI を無効にする",
			message: principalLabel(p) + " を無効にしますか？\n一時停止です。あとで e（または hubctl ai enable）で戻せます。",
			action:  "ai.disable", id: p.ID, name: p.Name, done: p.Name + " を無効にしました",
		}
	case "x", "delete":
		m.confirm = &confirmState{
			title:   "AI を抹消（完全に削除）",
			message: "「" + p.Name + "」(" + p.ID + ") を完全に抹消しますか？\nトークン・権限もすべて削除され、この AI は使えなくなります。",
			action:  "ai.delete", id: p.ID, name: p.Name, done: p.Name + " を抹消しました",
		}
	}
	return m, nil
}

func (m *tuiModel) grantTargets() []Principal {
	return grantTargetsOf(m.principals)
}

func grantTargetsOf(p []Principal) []Principal {
	return filterKind(p, "ai", "admin", "human")
}

func pickGrantTarget(ts []Principal, id string) Principal {
	for _, t := range ts {
		if t.ID == id {
			return t
		}
	}
	if len(ts) > 0 {
		return ts[0]
	}
	return Principal{}
}

func (m *tuiModel) grantTargetIdx() int {
	ts := m.grantTargets()
	for i, p := range ts {
		if p.ID == m.grantTargetID {
			return i
		}
	}
	return 0
}

func (m *tuiModel) keyGrants(k string) (tea.Model, tea.Cmd) {
	ts := m.grantTargets()
	switch k {
	case "[", "h", "]", "l":
		if len(ts) == 0 {
			return m, nil
		}
		if m.grantDirty {
			m.status = "未保存の変更があります（s で保存、または r で破棄して再読込）"
			m.statusErr = true
			return m, nil
		}
		idx := m.grantTargetIdx()
		delta := 1
		if k == "[" || k == "h" {
			delta = -1
		}
		ni := (idx + delta + len(ts)) % len(ts)
		m.grantTargetID = ts[ni].ID
		m.loading = true
		m.status = "読み込み中..."
		m.statusErr = false
		return m, loadCmd(m.st, scrGrants, m.grantTargetID, m.mailBox, m.settingsView)
	case " ", "space":
		i := m.cursor[scrGrants]
		if i >= 0 && i < len(allPermissions) {
			perm := allPermissions[i]
			m.grantChecked[perm] = !m.grantChecked[perm]
			m.grantDirty = true
		}
	case "p":
		m.presetOpen = true
		m.presetCursor = 0
	case "s":
		return m, m.saveGrants()
	}
	return m, nil
}

func (m *tuiModel) saveGrants() tea.Cmd {
	ts := m.grantTargets()
	if len(ts) == 0 {
		m.setErr(errors.New("保存する対象がありません"))
		return nil
	}
	if !m.grantDirty {
		m.status = "変更はありません（Space で印を付けてから s で保存）"
		m.statusErr = false
		return nil
	}
	st := m.st
	id := m.grantTargetID
	etag := m.grantETag
	next := syncCheckboxGrants(m.grantGrants, m.grantChecked)
	m.loading = true
	m.status = "保存中..."
	m.statusErr = false
	return func() tea.Msg {
		saved, newTag, err := st.putGrants(id, etag, next)
		if statusOf(err) == 412 {
			g, et2, e2 := st.listGrants(id)
			if e2 == nil {
				return loadedMsg{grants: g, etag: et2, targetID: id, err: errors.New("他の場所で更新されていました。最新の権限を読み直しました")}
			}
			return actionDoneMsg{err: err}
		}
		if err != nil {
			return actionDoneMsg{err: err}
		}
		return loadedMsg{grants: saved, etag: newTag, targetID: id, note: "権限を保存しました " + time.Now().Format("15:04:05")}
	}
}

func (m *tuiModel) keyApprovals(k string) (tea.Model, tea.Cmd) {
	if len(m.approvals) == 0 {
		return m, nil
	}
	a := m.approvals[m.cursor[scrApprovals]]
	who := actorLabel(m.principals, a.RequesterID)
	switch k {
	case "a":
		m.confirm = &confirmState{
			title:   "承認を許可",
			message: "依頼を許可しますか？（今回だけ）\n依頼元: " + who + "\n権限: " + joinOr(a.Permissions) + "\n内容: " + orDash(a.Summary),
			action:  "approval.allow", id: a.ID, name: a.ID, done: "許可しました: " + a.ID,
		}
	case "d":
		m.confirm = &confirmState{
			title:   "承認を拒否",
			message: "依頼を拒否しますか？\n依頼元: " + who + "\n権限: " + joinOr(a.Permissions) + "\n内容: " + orDash(a.Summary),
			action:  "approval.deny", id: a.ID, name: a.ID, done: "拒否しました: " + a.ID,
		}
	}
	return m, nil
}

func (m *tuiModel) keyClients(k string) (tea.Model, tea.Cmd) {
	if len(m.clients) == 0 {
		return m, nil
	}
	c := m.clients[m.cursor[scrSettings]]
	switch k {
	case "x", "delete":
		m.confirm = &confirmState{
			title:   "クライアントを削除",
			message: "クライアント「" + c.Name + "」(" + c.ID + ") を削除しますか？\nこのクライアントからは Hub にログインできなくなります。",
			action:  "client.delete", id: c.ID, name: c.Name, done: c.Name + " を削除しました",
		}
	}
	return m, nil
}

func (m *tuiModel) keyStops(k string) (tea.Model, tea.Cmd) {
	switch k {
	case "n":
		m.stopAdd = true
		m.stopCursor = 0
		return m, nil
	}
	if len(m.stops) == 0 {
		return m, nil
	}
	st := m.stops[m.cursor[scrStops]]
	switch k {
	case "d", "x", "enter", "delete":
		m.confirm = &confirmState{
			title:   "緊急停止を解除",
			message: scopeLabel(st.Scope) + ": " + stopTargetLabel(m.principals, st) + " の緊急停止を解除しますか？",
			action:  "stop.delete", id: st.ID, name: st.ID, done: "緊急停止を解除しました",
		}
	}
	return m, nil
}

// ---- 表示 (View) ----

func (m *tuiModel) View() string {
	w, h := m.width, m.height
	if w < 40 {
		w = 40
	}
	if h < 12 {
		h = 12
	}
	if m.helpOpen {
		return m.viewHelp(w, h)
	}
	bodyH := h - 4 // ヘッダ1 + タブ1 + 状態1 + ガイド1
	if bodyH < 4 {
		bodyH = 4
	}
	body := m.bodyLines(w, bodyH)
	if len(body) > bodyH {
		body = body[:bodyH]
	}
	for len(body) < bodyH {
		body = append(body, "")
	}
	lines := []string{m.headerLine(w), m.tabLine(w)}
	lines = append(lines, body...)
	lines = append(lines, m.statusLine(w), m.guideLine(w))
	return strings.Join(lines, "\n")
}

func (m *tuiModel) clientName() string {
	for _, c := range m.clients {
		if c.ID == m.st.ClientID {
			return c.Name
		}
	}
	id := m.st.ClientID
	if len(id) > 8 {
		return id[:8] + "…"
	}
	return id
}

func (m *tuiModel) headerLine(w int) string {
	ver := "hubctl v" + Version
	if m.meta != nil && m.meta.Version != "" {
		ver = "Hub v" + strings.TrimPrefix(m.meta.Version, "v") + " / " + ver
	}
	s := fmt.Sprintf(" MCP Hub 管理  %s   %s   ログイン中: %s   画面: %s", m.st.URL, ver, m.clientName(), screenNames[m.scr])
	return styleTitle.Render(truncateWidth(s, w))
}

func (m *tuiModel) tabLine(w int) string {
	parts := make([]string, numScreens)
	for i, n := range screenShortNames {
		label := fmt.Sprintf("%d:%s", i+1, n)
		if screenID(i) == m.scr {
			parts[i] = styleTabOn.Render(" " + label + " ")
		} else {
			parts[i] = styleTabOff.Render(" " + label + " ")
		}
	}
	return truncateWidth(" "+strings.Join(parts, ""), w)
}

func (m *tuiModel) statusLine(w int) string {
	msg := truncateWidth(strings.ReplaceAll(m.status, "\n", " / "), w-2)
	if m.statusErr {
		return styleErr.Render(" " + msg)
	}
	return " " + msg
}

func (m *tuiModel) guideText() string {
	switch {
	case m.pin != nil:
		return "文字入力  Enter 決定  Esc キャンセル（PIN は * で隠れます）"
	case m.token != nil:
		return "任意のキーで閉じる"
	case m.confirm != nil:
		return "y 実行  n / Esc やめる"
	case m.prompt != nil:
		return "文字入力  Enter 決定  Esc キャンセル  Backspace 消す"
	case m.presetOpen:
		return "↑↓/jk 選ぶ  1-6 直接選択  Enter 当てる  Esc やめる"
	case m.stopAdd:
		return "↑↓/jk 選ぶ  Enter 決定  Esc やめる"
	}
	switch m.scr {
	case scrDevices:
		return "↑↓/jk 移動  e/Enter 有効⇔無効  a 承認  x/Delete 抹消  r 更新  Tab 切替  ? ヘルプ  q 終了"
	case scrAI:
		return "↑↓/jk 移動  n 追加  t トークン  e/Enter 有効⇔無効  x/Delete 抹消  r 更新  Tab 切替  ? ヘルプ  q 終了"
	case scrGrants:
		return "↑↓/jk 移動  Space 切替  p プリセット  s 保存  [ ] 対象  r 更新  Tab 切替  ? ヘルプ  q 終了"
	case scrApprovals:
		return "↑↓/jk 移動  a 許可  d 拒否  r 更新  Tab 切替  ? ヘルプ  q 終了"
	case scrStops:
		return "↑↓/jk 移動  n 停止追加  d/Enter 解除  r 更新  Tab 切替  ? ヘルプ  q 終了"
	case scrAudit:
		return "↑↓/jk 移動  Enter 詳細  r 更新  Tab 切替  ? ヘルプ  q 終了"
	}
	if g := screenGuideText(m.scr); g != "" {
		return g
	}
	return "↑↓/jk 移動  Enter/Space 操作  Tab 切替  r 更新  ? ヘルプ  q 戻る/終了"
}

func (m *tuiModel) guideLine(w int) string {
	return styleDim.Render(truncateWidth(" "+m.guideText(), w))
}

func (m *tuiModel) bodyLines(w, avail int) []string {
	switch {
	case m.pin != nil:
		return boxText(w, "PIN を入力してください（本人確認）", "", "  "+strings.Repeat("*", len([]rune(m.pin.value)))+"_", "", "Enter = 決定    Esc = キャンセル")
	case m.token != nil:
		t := m.token
		label := t.label
		if label == "" {
			label = "（なし）"
		}
		return boxText(w, "トークンを発行しました — この表示は一度だけです", "",
			"主体: "+t.owner, "ラベル: "+label, "トークンID: "+t.id, "", t.token, "",
			"※ このトークンはディスクに保存していません。安全な場所に控えてください。",
			"※ 任意のキーで閉じます。")
	case m.confirm != nil:
		c := m.confirm
		return boxText(w, c.title, "", c.message, "", "y = 実行する    n / Esc = やめる")
	case m.prompt != nil:
		p := m.prompt
		return boxText(w, p.title, "", p.hint, "", "  "+p.value+"_", "", "Enter = 決定    Esc = キャンセル")
	case m.presetOpen:
		lines := []string{styleTitle.Render(" プリセットを当てる（その権限だけにチェックを付けます）"), ""}
		for i, pr := range presets {
			line := fmt.Sprintf("%d. %-8s %s — %s", i+1, pr.Name, pr.Desc, joinOr(pr.Perms))
			line = truncateWidth(line, w-4)
			if i == m.presetCursor {
				lines = append(lines, styleSelected.Render("> "+line))
			} else {
				lines = append(lines, "  "+line)
			}
		}
		lines = append(lines, "", styleDim.Render(" Enter = 当てる   Esc = やめる（当てたあと s で保存）"))
		return lines
	case m.stopAdd:
		return m.stopAddLines(w, avail)
	case m.detail != nil:
		return m.detailLines(w, avail)
	}
	switch m.scr {
	case scrDevices:
		return m.devicesLines(w, avail)
	case scrAI:
		return m.aiLines(w, avail)
	case scrGrants:
		return m.grantsLines(w, avail)
	case scrApprovals:
		return m.approvalsLines(w, avail)
	case scrStops:
		return m.stopsLines(w, avail)
	case scrAudit:
		return m.auditLines(w, avail)
	case scrOps:
		return m.opsLines(w, avail)
	case scrMail:
		return m.mailLines(w, avail)
	case scrCalls:
		return m.callsLines(w, avail)
	case scrBoard:
		return m.boardLines(w, avail)
	case scrFiles:
		return m.filesLines(w, avail)
	case scrGuides:
		return m.guidesLines(w, avail)
	case scrSettings:
		return m.settingsLines(w, avail)
	}
	return m.statusLines(w, avail)
}

func boxText(w int, lines ...string) []string {
	inner := w - 6
	if inner < 10 {
		inner = 10
	}
	var wrapped []string
	for _, l := range lines {
		for _, part := range strings.Split(l, "\n") {
			wrapped = append(wrapped, wrapWidth(part, inner)...)
		}
	}
	block := styleBox.Render(strings.Join(wrapped, "\n"))
	return strings.Split(block, "\n")
}

func windowList(total, cursor, maxRows int) (start, end int) {
	if maxRows < 1 {
		maxRows = 1
	}
	if total <= maxRows {
		return 0, total
	}
	start = cursor - maxRows/2
	if start < 0 {
		start = 0
	}
	if start+maxRows > total {
		start = total - maxRows
	}
	return start, start + maxRows
}

func renderList(w int, title string, headers []string, rows [][]string, cursor, avail int, empty string) []string {
	lines := []string{styleTitle.Render(truncateWidth(" "+title, w)), ""}
	if len(rows) == 0 {
		return append(lines, "  "+empty)
	}
	formatted := formatRows(headers, rows)
	maxRows := avail - len(lines) - 3 // 見出し2行 + 件数ヒント1行
	if maxRows < 1 {
		maxRows = 1
	}
	lines = append(lines, "  "+formatted[0], "  "+formatted[1])
	start, end := windowList(len(rows), cursor, maxRows)
	for i := start; i < end; i++ {
		plain := "  " + formatted[2+i]
		if i == cursor {
			lines = append(lines, styleSelected.Render(truncateWidth("> "+formatted[2+i], w)))
		} else {
			lines = append(lines, truncateWidth(plain, w))
		}
	}
	if len(rows) > maxRows {
		lines = append(lines, styleDim.Render(fmt.Sprintf("  (%d件中 %d-%d を表示)", len(rows), start+1, end)))
	}
	return lines
}

func (m *tuiModel) statusLines(w, avail int) []string {
	devs := filterKind(m.principals, "device")
	ais := filterKind(m.principals, "ai")
	devOn, aiOn := 0, 0
	for _, d := range devs {
		if !d.Disabled {
			devOn++
		}
	}
	for _, a := range ais {
		if !a.Disabled {
			aiOn++
		}
	}
	lines := []string{
		styleTitle.Render(" MCP Hub の状態"),
		"",
		fmt.Sprintf("  クライアント (hubctl端末) : %d 台", len(m.clients)),
		fmt.Sprintf("  Windows PC (device)      : %d 台  (有効 %d / 無効 %d)", len(devs), devOn, len(devs)-devOn),
		fmt.Sprintf("  AI                       : %d 件  (有効 %d / 無効 %d)", len(ais), aiOn, len(ais)-aiOn),
		fmt.Sprintf("  承認待ち                 : %d 件", len(m.approvals)),
		fmt.Sprintf("  緊急停止                 : %d 件", len(m.stops)),
		"",
	}
	if len(m.stops) > 0 {
		lines = append(lines, styleTitle.Render(" 緊急停止中のもの:"))
		for i, st := range m.stops {
			if len(lines) >= avail {
				break
			}
			lines = append(lines, truncateWidth("  ・"+scopeLabel(st.Scope)+": "+stopTargetLabel(m.principals, st)+"  理由: "+orDash(st.Reason)+"  (ID "+st.ID+")", w))
			_ = i
		}
		lines = append(lines, "")
	}
	if len(m.approvals) > 0 {
		lines = append(lines, styleTitle.Render(" 承認待ちの依頼:"))
		for _, a := range m.approvals {
			if len(lines) >= avail {
				break
			}
			lines = append(lines, truncateWidth("  ・["+a.ID+"] "+actorLabel(m.principals, a.RequesterID)+" — "+joinOr(a.Permissions)+"  "+orDash(a.Summary), w))
		}
	}
	return lines
}

func (m *tuiModel) devicesLines(w, avail int) []string {
	devs := filterKind(m.principals, "device")
	rows := make([][]string, len(devs))
	for i, d := range devs {
		rows[i] = []string{d.ID, d.Name, agentVersionLabel(d, m.meta), enabledLabel(d.Disabled)}
	}
	return renderList(w, fmt.Sprintf("Windows PC (device) — %d 台", len(devs)), []string{"ID", "名前", "Agent版", "状態"}, rows, m.cursor[scrDevices], avail,
		"まだ PC が登録されていません。インストーラーに表示されたコードを a で承認してください。")
}

func (m *tuiModel) aiLines(w, avail int) []string {
	ais := filterKind(m.principals, "ai")
	rows := make([][]string, len(ais))
	for i, a := range ais {
		rows[i] = []string{a.ID, a.Name, enabledLabel(a.Disabled)}
	}
	return renderList(w, fmt.Sprintf("AI — %d 件", len(ais)), []string{"ID", "名前", "状態"}, rows, m.cursor[scrAI], avail,
		"AI はまだありません。n で追加できます。")
}

func (m *tuiModel) grantsLines(w, avail int) []string {
	ts := m.grantTargets()
	if len(ts) == 0 {
		return []string{styleTitle.Render(" 権限"), "", "  付与できる主体（AI・持ち主）がありません。"}
	}
	idx := m.grantTargetIdx()
	t := ts[idx]
	head := fmt.Sprintf(" 対象: [%d/%d] %s — %s   ( [ / ] で切替 )", idx+1, len(ts), principalLabel(t), kindLabel(t.Kind))
	if m.grantDirty {
		head += "   ★ 未保存 (s で保存)"
	}
	lines := []string{
		styleTitle.Render(truncateWidth(head, w)),
		styleDim.Render(truncateWidth(fmt.Sprintf(" 版(ETag): %s   Space は「許可」のオン/オフ", orDash(m.grantETag)), w)),
		"",
	}
	maxRows := avail - len(lines) - 2
	if maxRows < 3 {
		maxRows = 3
	}
	start, end := windowList(len(allPermissions), m.cursor[scrGrants], maxRows)
	for i := start; i < end; i++ {
		perm := allPermissions[i]
		mark := "[ ]"
		if m.grantChecked[perm] {
			mark = "[x]"
		}
		extra := ""
		if hasExtraGrant(m.grantGrants, perm) {
			extra = "  *条件付き・拒否などの設定あり"
		}
		line := fmt.Sprintf(" %s %-13s %s%s", mark, perm, permissionDesc[perm], extra)
		line = truncateWidth(line, w)
		if i == m.cursor[scrGrants] {
			lines = append(lines, styleSelected.Render(">"+line))
		} else {
			lines = append(lines, " "+line)
		}
	}
	lines = append(lines, "", styleDim.Render(truncateWidth(" p: プリセット   Space: オン/オフ   s: 保存   [ ]: 対象切替   r: 読み直し", w)))
	return lines
}

func (m *tuiModel) approvalsLines(w, avail int) []string {
	rows := make([][]string, len(m.approvals))
	for i, a := range m.approvals {
		rows[i] = []string{a.ID, actorLabel(m.principals, a.RequesterID), truncateWidth(joinOr(a.Permissions), 24), truncateWidth(orDash(a.Summary), 28), fmtTime(a.ExpiresAt)}
	}
	return renderList(w, fmt.Sprintf("承認待ち — %d 件", len(m.approvals)), []string{"ID", "依頼元", "権限", "内容", "期限"}, rows, m.cursor[scrApprovals], avail,
		"承認待ちはありません。")
}

func (m *tuiModel) clientsLines(w, avail int) []string {
	rows := make([][]string, len(m.clients))
	for i, c := range m.clients {
		rows[i] = []string{c.ID, c.Name, fmtTime(c.CreatedAt)}
	}
	return renderList(w, fmt.Sprintf("クライアント (hubctl端末) — %d 台", len(m.clients)), []string{"ID", "名前", "登録"}, rows, m.cursor[scrSettings], avail,
		"クライアントは登録されていません。")
}

func (m *tuiModel) stopsLines(w, avail int) []string {
	rows := make([][]string, len(m.stops))
	for i, st := range m.stops {
		rows[i] = []string{st.ID, scopeLabel(st.Scope), truncateWidth(stopTargetLabel(m.principals, st), 28), truncateWidth(orDash(st.Reason), 28)}
	}
	return renderList(w, fmt.Sprintf("緊急停止 — %d 件", len(m.stops)), []string{"ID", "対象", "値", "理由"}, rows, m.cursor[scrStops], avail,
		"緊急停止はありません。n で追加できます。")
}

func (m *tuiModel) auditLines(w, avail int) []string {
	rows := make([][]string, len(m.audit))
	for i, e := range m.audit {
		res := "OK"
		if !e.Allowed {
			res = "拒否"
		}
		rows[i] = []string{fmtTime(e.At), actorLabel(m.principals, e.ActorID), actionLabel(e.Action), truncateWidth(auditTargetLabel(m.principals, e.Target), 14), res, truncateWidth(e.Detail, 26)}
	}
	return renderList(w, "監査ログ — 新しい順", []string{"時刻", "実行者", "動作", "対象", "結果", "詳細"}, rows, m.cursor[scrAudit], avail,
		"監査ログはまだありません。")
}

func (m *tuiModel) stopAddLines(w, avail int) []string {
	cands := m.stopCandidates()
	lines := []string{styleTitle.Render(" 緊急停止を追加 — 止めたいものを選んで Enter"), ""}
	maxRows := avail - len(lines) - 1
	if maxRows < 1 {
		maxRows = 1
	}
	start, end := windowList(len(cands), m.stopCursor, maxRows)
	for i := start; i < end; i++ {
		line := truncateWidth(cands[i].label, w-4)
		if i == m.stopCursor {
			lines = append(lines, styleSelected.Render("> "+line))
		} else {
			lines = append(lines, "  "+line)
		}
	}
	if len(cands) > maxRows {
		lines = append(lines, styleDim.Render(fmt.Sprintf("  (%d件中 %d-%d を表示)", len(cands), start+1, end)))
	}
	return lines
}

// ---- ヘルプ画面 ----

func wrapWidth(s string, w int) []string {
	if w < 10 {
		w = 10
	}
	if s == "" {
		return []string{""}
	}
	var out []string
	var cur strings.Builder
	curW := 0
	for _, r := range s {
		rw := runewidth.RuneWidth(r)
		if curW+rw > w {
			out = append(out, cur.String())
			cur.Reset()
			curW = 0
		}
		cur.WriteRune(r)
		curW += rw
	}
	out = append(out, cur.String())
	return out
}

// helpLines は全画面ぶんのヘルプ (CLI の helpText) を折り返す。
func helpLines(w int) []string {
	var out []string
	for _, l := range strings.Split(helpText(), "\n") {
		out = append(out, wrapWidth(l, w)...)
	}
	return out
}

// helpLinesFor は「いまの画面の操作」を先頭に、そのあと全体のヘルプを並べる (#40 画面別ヘルプ)。
func (m *tuiModel) helpLines(w int) []string {
	var out []string
	out = append(out, wrapWidth("■ いまの画面: "+screenNames[m.scr]+" の操作", w)...)
	for _, l := range strings.Split(screenHelp(m.scr), "\n") {
		out = append(out, wrapWidth(l, w)...)
	}
	out = append(out, wrapWidth("", w)...)
	out = append(out, helpLines(w)...)
	return out
}

func (m *tuiModel) viewHelp(w, h int) string {
	lines := m.helpLines(w - 2)
	viewH := h - 4
	if viewH < 3 {
		viewH = 3
	}
	maxScroll := len(lines) - viewH
	if maxScroll < 0 {
		maxScroll = 0
	}
	scroll := m.helpScroll
	if scroll > maxScroll {
		scroll = maxScroll
	}
	if scroll < 0 {
		scroll = 0
	}
	end := scroll + viewH
	if end > len(lines) {
		end = len(lines)
	}
	var b strings.Builder
	b.WriteString(styleTitle.Render(" ヘルプ — hubctl v" + Version))
	b.WriteString("\n\n")
	for _, l := range lines[scroll:end] {
		b.WriteString(l)
		b.WriteString("\n")
	}
	b.WriteString("\n" + styleDim.Render(fmt.Sprintf(" ↑↓/jk スクロール  PgDn/PgUp   ? / Esc / q で閉じる   (%d-%d / %d行)", scroll+1, end, len(lines))))
	return b.String()
}
