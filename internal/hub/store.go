package hub

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"

	assets "mcphub"
	"mcphub/internal/snp"
)

type bound struct {
	Value       int64  `json:"value"`
	Default     int64  `json:"default"`
	Min         int64  `json:"min"`
	Max         int64  `json:"max"`
	Title       string `json:"title"`
	Description string `json:"description"`
	Unit        string `json:"unit"`
	Category    string `json:"category"`
	Deprecated  bool   `json:"deprecated,omitempty"`
}

type Hub struct {
	db   *sql.DB
	defs map[string]bound
	now  func() time.Time

	challenges map[string]challenge
	mu         sync.Mutex
	idem       fileLocks
	buckets    map[string]*bucket

	// 起動時の設定(hub.toml と環境変数)
	PublicURL, WebClientURL, GeminiKey, GeminiModel string
	GeminiFallbackModels                            []string
	geminiBase                                      string
	changed                                         chan struct{}
	agents                                          map[string]*agentState
	filesDir                                        string
	fileLocks                                       fileLocks

	// MCP subscriptions/listen の購読者
	subMu sync.Mutex
	subs  map[*subscriber]struct{}

	// 管理者向け SSE (/api/admin/events) の購読者 (チャンネル → トークンIDと管理者主体ID)
	adminSubMu sync.Mutex
	adminSubs  map[chan adminEvent]adminSub

	// ライブ画面監視 (screenshot?live=1) の監査を間引くための最終記録時刻 (キー: 主体ID|端末ID|ウィンドウ)
	liveAuditMu sync.Mutex
	liveAuditAt map[string]int64

	// ライブ画面のセッション (キー: ジョブID / device|window|opts)
	liveMu      sync.Mutex
	liveWaiters map[string]*liveSession
	liveByKey   map[string]*liveSession

	// 外部AI のモデルキャッシュと実行中タスクのキャンセル関数
	aiMu          sync.Mutex
	aiCancels     map[string]context.CancelFunc
	aiModelsCache []aiModelInfo
	aiModelsAt    time.Time

	// OAuth CIMD のメタデータ取得(キャッシュと同時取得の上限)
	cimdMu    sync.Mutex
	cimdCache map[string]cimdEntry
	cimdSem   chan struct{}
	// テスト用の差し替え(通常は nil)
	cimdTestFetch  func(ctx context.Context, raw string) (cimdDoc, error)
	cimdTestLookup func(ctx context.Context, host string) ([]net.IPAddr, error)
	cimdTestDial   func(ctx context.Context, network, addr string) (net.Conn, error)
	cimdTestRoots  *x509.CertPool

	// Suzume Node Protocol v0.2 (/node/v0) のサーバー状態
	snpReplay    *snp.ReplayCache
	snpServerKey *snp.Key
	snpE2EEKey   *snp.Key
	snpTests     snpTestHooks

	// 設定値 (settings テーブル) のメモリキャッシュ。ライブ配信では 1 フレーム
	// あたり複数の設定を読むため、毎回 SQLite へ SELECT しない。更新
	// (putSettings) と invalidateSettings で丸ごと捨てる。
	setMu    sync.RWMutex
	setCache map[string]int64

	// ライブ配信ジョブの最新フレーム seq/時刻のメモリ保持 (1 秒に 1 回だけ
	// snp_jobs へ書き戻す)。
	liveProgMu sync.Mutex
	liveProg   map[string]*liveJobProgress
}

// Open はDBを開き、空ならschema.sqlを適用する。
func Open(dbPath string) (*Hub, error) {
	h := &Hub{
		now:         time.Now,
		buckets:     map[string]*bucket{},
		challenges:  map[string]challenge{},
		changed:     make(chan struct{}),
		agents:      map[string]*agentState{},
		geminiBase:  geminiURL,
		subs:        map[*subscriber]struct{}{},
		adminSubs:   map[chan adminEvent]adminSub{},
		liveAuditAt: map[string]int64{},
		liveWaiters: map[string]*liveSession{},
		liveByKey:   map[string]*liveSession{},
		aiCancels:   map[string]context.CancelFunc{},
		cimdCache:   map[string]cimdEntry{},
		setCache:    map[string]int64{},
		liveProg:    map[string]*liveJobProgress{},
	}
	if err := json.Unmarshal(assets.Settings, &h.defs); err != nil {
		return nil, fmt.Errorf("settings.json: %w", err)
	}
	// 設定値のメタ情報 (日本語名・説明・単位・カテゴリ・非推奨) を付与する
	for k, m := range settingsMeta {
		d, ok := h.defs[k]
		if !ok {
			continue
		}
		d.Title, d.Description, d.Unit, d.Category, d.Deprecated = m.Title, m.Description, m.Unit, m.Category, m.Deprecated
		h.defs[k] = d
	}
	db, err := sql.Open(driverName, dbPath)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // PRAGMAを保ち、書き込みを直列化する
	h.db = db
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE name='principals'`).Scan(&n); err != nil {
		return nil, err
	}
	schema := assets.Schema
	if n > 0 { // 既存DB: PRAGMAだけ適用
		schema = "PRAGMA journal_mode=WAL; PRAGMA foreign_keys=ON; PRAGMA busy_timeout=5000;"
	}
	if _, err := db.Exec(schema); err != nil {
		return nil, fmt.Errorf("schema: %w", err)
	}
	// #67: AI呼び出し(calls)廃止に伴い、既存DBに残る呼び出し用テーブルを片付ける。
	// 新規DBの schema.sql には calls / call_urgency_usage を含めない。
	if _, err := db.Exec(`DROP TABLE IF EXISTS calls; DROP TABLE IF EXISTS call_urgency_usage;`); err != nil {
		return nil, fmt.Errorf("schema: %w", err)
	}
	// 手順4より前のDBに表と列を足す
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS upload_parts(file_id TEXT NOT NULL, n INTEGER NOT NULL, PRIMARY KEY(file_id,n));
		CREATE TABLE IF NOT EXISTS file_seq(seq INTEGER PRIMARY KEY AUTOINCREMENT, file_id TEXT NOT NULL UNIQUE);
		CREATE TABLE IF NOT EXISTS mail_attachments(mail_id TEXT NOT NULL REFERENCES mail(id) ON DELETE CASCADE, file_id TEXT NOT NULL, PRIMARY KEY(mail_id,file_id));`); err != nil {
		return nil, fmt.Errorf("schema: %w", err)
	}
	if err := db.QueryRow(`SELECT count(*) FROM pragma_table_info('files') WHERE name='part_size'`).Scan(&n); err != nil {
		return nil, err
	}
	if n == 0 {
		if _, err := db.Exec(`ALTER TABLE files ADD COLUMN part_size INTEGER NOT NULL DEFAULT 0`); err != nil {
			return nil, err
		}
	}
	// 直接転送(PC⇔Hub)、掲示板、重要度予算、AIトークン利用履歴
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS transfers(job_id TEXT PRIMARY KEY REFERENCES jobs(id) ON DELETE CASCADE,
		kind TEXT NOT NULL CHECK(kind IN('push','pull')), requester_id TEXT NOT NULL, device_id TEXT NOT NULL, path TEXT NOT NULL,
		name TEXT, file_id TEXT, size INTEGER NOT NULL DEFAULT 0, sha256 TEXT, received INTEGER NOT NULL DEFAULT 0, created_at INTEGER NOT NULL);
		CREATE INDEX IF NOT EXISTS transfers_device ON transfers(device_id);
		CREATE TABLE IF NOT EXISTS board_threads(seq INTEGER PRIMARY KEY AUTOINCREMENT, id TEXT NOT NULL UNIQUE, title TEXT NOT NULL,
			creator_id TEXT NOT NULL, pinned INTEGER NOT NULL DEFAULT 0, locked INTEGER NOT NULL DEFAULT 0, created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL);
		CREATE TABLE IF NOT EXISTS board_posts(seq INTEGER PRIMARY KEY AUTOINCREMENT, id TEXT NOT NULL UNIQUE,
			thread_id TEXT NOT NULL REFERENCES board_threads(id) ON DELETE CASCADE, author_id TEXT NOT NULL, body TEXT NOT NULL, reply_to TEXT, created_at INTEGER NOT NULL);
		CREATE INDEX IF NOT EXISTS board_posts_thread ON board_posts(thread_id,seq);
		CREATE TABLE IF NOT EXISTS board_reads(principal_id TEXT NOT NULL, thread_id TEXT NOT NULL REFERENCES board_threads(id) ON DELETE CASCADE,
			last_read_seq INTEGER NOT NULL DEFAULT 0, read_at INTEGER NOT NULL, PRIMARY KEY(principal_id,thread_id));
		CREATE TABLE IF NOT EXISTS ai_token_usage(principal_id TEXT NOT NULL, model TEXT NOT NULL, total_tokens INTEGER NOT NULL, at INTEGER NOT NULL);
		CREATE INDEX IF NOT EXISTS ai_token_usage_idx ON ai_token_usage(principal_id,at);
		CREATE TABLE IF NOT EXISTS mcp_tasks(id TEXT PRIMARY KEY, owner_id TEXT NOT NULL, tool TEXT NOT NULL, ref_kind TEXT NOT NULL CHECK(ref_kind IN('job','ai_task')), ref_id TEXT NOT NULL, state TEXT NOT NULL DEFAULT 'working', status_message TEXT NOT NULL DEFAULT '', created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL, ttl_ms INTEGER NOT NULL DEFAULT 0, poll_interval_ms INTEGER NOT NULL DEFAULT 0, result_json TEXT NOT NULL DEFAULT '', error_json TEXT NOT NULL DEFAULT '', input_requests TEXT NOT NULL DEFAULT '', pending_tool TEXT NOT NULL DEFAULT '', pending_args TEXT NOT NULL DEFAULT '', input_expires_at INTEGER NOT NULL DEFAULT 0);
		CREATE TABLE IF NOT EXISTS hub_meta(key TEXT PRIMARY KEY, value TEXT NOT NULL);`); err != nil {
		return nil, fmt.Errorf("schema: %w", err)
	}
	// 承認、PC操作、OAuth、外部AI、主体拡張、ファイル版管理、呼び出し再通知で使う列
	for _, c := range [][3]string{
		{"approvals", "device_id", "TEXT"},
		{"approvals", "path", "TEXT"},
		{"approvals", "file_id", "TEXT"},
		{"approvals", "valid_until", "INTEGER"},
		{"approvals", "decided_by", "TEXT"},
		{"approvals", "decided_at", "INTEGER"},
		{"approvals", "decision_reason", "TEXT"},
		{"jobs", "cancel", "INTEGER NOT NULL DEFAULT 0"},
		{"jobs", "deadline", "INTEGER NOT NULL DEFAULT 0"},
		{"jobs", "detail", "TEXT NOT NULL DEFAULT ''"},
		{"oauth_clients", "principal_id", "TEXT"},
		{"principals", "last_seen_at", "INTEGER"},
		{"principals", "wake_policy", "TEXT NOT NULL DEFAULT ''"},
		{"principals", "wake_detail", "TEXT NOT NULL DEFAULT ''"},
		{"principals", "notify_email", "TEXT NOT NULL DEFAULT ''"},
		{"principals", "notify_enabled", "INTEGER NOT NULL DEFAULT 0"},
		{"files", "logical_id", "TEXT"},
		{"files", "version", "INTEGER NOT NULL DEFAULT 1"},
		{"files", "is_latest", "INTEGER NOT NULL DEFAULT 1"},
		{"mail", "thread_id", "TEXT"},
		{"mail", "priority", "TEXT NOT NULL DEFAULT 'normal'"},
		{"mail", "status_tag", "TEXT NOT NULL DEFAULT ''"},
		{"mail_recipients", "role", "TEXT NOT NULL DEFAULT 'to'"},
		{"mail", "refs", "TEXT NOT NULL DEFAULT '[]'"},
		{"principals", "os", "TEXT NOT NULL DEFAULT ''"},
		{"principals", "display", "TEXT NOT NULL DEFAULT ''"},
		{"principals", "capabilities", "TEXT NOT NULL DEFAULT '[]'"},
		{"approvals", "reason", "TEXT NOT NULL DEFAULT ''"},
		{"approvals", "risk", "TEXT NOT NULL DEFAULT 'medium'"},
		{"screen_logs", "job_id", "TEXT NOT NULL DEFAULT ''"},
		{"screen_logs", "detail", "TEXT NOT NULL DEFAULT ''"},
		{"screen_logs", "window_title", "TEXT NOT NULL DEFAULT ''"},
		{"screen_logs", "app", "TEXT NOT NULL DEFAULT ''"},
		{"mcp_tasks", "input_requests", "TEXT NOT NULL DEFAULT ''"},
		{"mcp_tasks", "pending_tool", "TEXT NOT NULL DEFAULT ''"},
		{"mcp_tasks", "pending_args", "TEXT NOT NULL DEFAULT ''"},
		{"mcp_tasks", "input_expires_at", "INTEGER NOT NULL DEFAULT 0"},
	} {
		if err := db.QueryRow(`SELECT count(*) FROM pragma_table_info(?) WHERE name=?`, c[0], c[1]).Scan(&n); err != nil {
			return nil, err
		}
		if n == 0 {
			if _, err := db.Exec("ALTER TABLE " + c[0] + " ADD COLUMN " + c[1] + " " + c[2]); err != nil {
				return nil, err
			}
		}
	}
	if _, err := db.Exec(`DROP INDEX IF EXISTS principals_board_id;
		DROP INDEX IF EXISTS calls_target;
		DROP INDEX IF EXISTS calls_remind;
		CREATE INDEX IF NOT EXISTS files_name_latest ON files(name,is_latest);
		CREATE INDEX IF NOT EXISTS files_logical ON files(logical_id,version);
		UPDATE files SET logical_id=id WHERE logical_id IS NULL OR logical_id='';
		UPDATE mail SET thread_id=id WHERE thread_id IS NULL OR thread_id='';
		CREATE INDEX IF NOT EXISTS mail_thread ON mail(thread_id,seq);
		CREATE TABLE IF NOT EXISTS activity(seq INTEGER PRIMARY KEY AUTOINCREMENT, id TEXT NOT NULL UNIQUE,
			kind TEXT NOT NULL CHECK(kind IN('mail','board','file','cmd','input','approval','stop')),
			at INTEGER NOT NULL, actor_id TEXT NOT NULL DEFAULT '', target_id TEXT NOT NULL DEFAULT '',
			ai_to_ai INTEGER NOT NULL DEFAULT 0, flagged INTEGER NOT NULL DEFAULT 0, flag_reason TEXT NOT NULL DEFAULT '',
			summary TEXT NOT NULL DEFAULT '', ref_type TEXT NOT NULL DEFAULT '', ref_id TEXT NOT NULL DEFAULT '',
			reviewed INTEGER NOT NULL DEFAULT 0, review_status TEXT NOT NULL DEFAULT '', review_note TEXT NOT NULL DEFAULT '',
			reviewed_by TEXT NOT NULL DEFAULT '', reviewed_at INTEGER);
		CREATE INDEX IF NOT EXISTS activity_at ON activity(at,seq);
		CREATE INDEX IF NOT EXISTS activity_kind ON activity(kind,seq);
		CREATE INDEX IF NOT EXISTS activity_ai ON activity(ai_to_ai,seq);
		CREATE INDEX IF NOT EXISTS activity_flagged ON activity(flagged,reviewed,seq);
		CREATE TABLE IF NOT EXISTS screen_logs(seq INTEGER PRIMARY KEY AUTOINCREMENT, id TEXT NOT NULL UNIQUE, at INTEGER NOT NULL, actor_id TEXT NOT NULL DEFAULT '', actor_kind TEXT NOT NULL DEFAULT '', device_id TEXT NOT NULL DEFAULT '', window_id TEXT NOT NULL DEFAULT '', capture_id TEXT NOT NULL DEFAULT '', action TEXT NOT NULL DEFAULT '', mime TEXT NOT NULL DEFAULT '', width INTEGER NOT NULL DEFAULT 0, height INTEGER NOT NULL DEFAULT 0, image_file TEXT NOT NULL DEFAULT '', size INTEGER NOT NULL DEFAULT 0);
		CREATE INDEX IF NOT EXISTS screen_logs_at ON screen_logs(at);
		CREATE INDEX IF NOT EXISTS screen_logs_device ON screen_logs(device_id,seq);
		CREATE INDEX IF NOT EXISTS screen_logs_capture ON screen_logs(capture_id);
		CREATE TABLE IF NOT EXISTS device_windows(device_id TEXT NOT NULL, window_id TEXT NOT NULL, title TEXT NOT NULL DEFAULT '', app TEXT NOT NULL DEFAULT '', updated_at INTEGER NOT NULL, PRIMARY KEY(device_id,window_id));
		CREATE TABLE IF NOT EXISTS guides(id TEXT PRIMARY KEY, title TEXT NOT NULL, summary TEXT NOT NULL DEFAULT '', when_to_use TEXT NOT NULL DEFAULT '', body TEXT NOT NULL, kind TEXT NOT NULL DEFAULT 'builtin', sort_order INTEGER NOT NULL DEFAULT 0, version INTEGER NOT NULL DEFAULT 1, updated_at INTEGER NOT NULL, updated_by TEXT NOT NULL DEFAULT '');
		CREATE TABLE IF NOT EXISTS guide_proposals(seq INTEGER PRIMARY KEY AUTOINCREMENT, id TEXT NOT NULL UNIQUE, guide_id TEXT NOT NULL, action TEXT NOT NULL, base_version INTEGER NOT NULL DEFAULT 0, title TEXT NOT NULL, summary TEXT NOT NULL DEFAULT '', when_to_use TEXT NOT NULL DEFAULT '', body TEXT NOT NULL, status TEXT NOT NULL DEFAULT 'pending', author_id TEXT NOT NULL, note TEXT NOT NULL DEFAULT '', created_at INTEGER NOT NULL, decided_by TEXT, decided_at INTEGER, decision_reason TEXT NOT NULL DEFAULT '', revised_from TEXT NOT NULL DEFAULT '', applied_version INTEGER);
		CREATE INDEX IF NOT EXISTS guide_proposals_guide ON guide_proposals(guide_id, seq);
		CREATE INDEX IF NOT EXISTS guide_proposals_status ON guide_proposals(status, seq);
		CREATE TABLE IF NOT EXISTS mcp_tasks(id TEXT PRIMARY KEY, owner_id TEXT NOT NULL, tool TEXT NOT NULL, ref_kind TEXT NOT NULL CHECK(ref_kind IN('job','ai_task')), ref_id TEXT NOT NULL, state TEXT NOT NULL DEFAULT 'working', status_message TEXT NOT NULL DEFAULT '', created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL, ttl_ms INTEGER NOT NULL DEFAULT 0, poll_interval_ms INTEGER NOT NULL DEFAULT 0, result_json TEXT NOT NULL DEFAULT '', error_json TEXT NOT NULL DEFAULT '', input_requests TEXT NOT NULL DEFAULT '', pending_tool TEXT NOT NULL DEFAULT '', pending_args TEXT NOT NULL DEFAULT '', input_expires_at INTEGER NOT NULL DEFAULT 0);
		DROP INDEX IF EXISTS mcp_tasks_ref;
		CREATE UNIQUE INDEX IF NOT EXISTS mcp_tasks_ref ON mcp_tasks(ref_kind, ref_id) WHERE ref_id<>'';
		CREATE INDEX IF NOT EXISTS mcp_tasks_owner ON mcp_tasks(owner_id, created_at DESC);
		CREATE TABLE IF NOT EXISTS hub_meta(key TEXT PRIMARY KEY, value TEXT NOT NULL);`); err != nil {
		return nil, fmt.Errorf("schema index: %w", err)
	}
	// 既存DBのadmin(Owner)に未設定の初期許可を補う(既存ルール保持・重複防止・挿入時のみgrants_version加算)
	if err := h.ensureAdminGrants(); err != nil {
		return nil, err
	}
	// builtin ガイドを冪等に投入する (既存の編集済みガイドは上書きしない)
	if err := h.seedBuiltinGuides(); err != nil {
		return nil, fmt.Errorf("guides seed: %w", err)
	}
	// #72: MRTR（Multi Round-Trip Requests）の requestState 署名鍵を初回だけ作る。
	if _, err := db.Exec(`INSERT OR IGNORE INTO hub_meta(key,value) VALUES('mrtr_state_key',?)`, randString(32)); err != nil {
		return nil, fmt.Errorf("hub_meta: %w", err)
	}
	// 前回の起動で実行中だった依頼は続けられない
	if _, err := db.Exec(`UPDATE ai_tasks SET state='failed',result='Hubが再起動しました' WHERE state='running'`); err != nil {
		return nil, err
	}
	h.filesDir = filepath.Join(filepath.Dir(dbPath), "files")
	if err := os.MkdirAll(h.filesDir, 0o700); err != nil {
		return nil, err
	}
	if err := h.snpInit(); err != nil {
		return nil, fmt.Errorf("snp init: %w", err)
	}
	return h, nil
}

func (h *Hub) ensureAdminGrants() error {
	rows, err := h.db.Query(`SELECT id FROM principals WHERE kind='admin'`)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, id := range ids {
		tx, err := h.db.Begin()
		if err != nil {
			return err
		}
		inserted := false
		for _, perm := range permissions {
			var n int
			if err := tx.QueryRow(`SELECT count(*) FROM grants WHERE principal_id=? AND permission=?`, id, perm).Scan(&n); err != nil {
				tx.Rollback()
				return err
			}
			if n > 0 {
				continue
			}
			if _, err := tx.Exec(`INSERT INTO grants(principal_id,permission,effect,device_id,path_prefix,expires_at) VALUES(?,?,'allow','','',NULL)`, id, perm); err != nil {
				tx.Rollback()
				return err
			}
			inserted = true
		}
		if inserted {
			if _, err := tx.Exec(`UPDATE principals SET grants_version=grants_version+1 WHERE id=?`, id); err != nil {
				tx.Rollback()
				return err
			}
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

func (h *Hub) Close() error { return h.db.Close() }

// setting returns the effective value of one settings key. Values are cached
// in memory (invalidateSettings / putSettings clears the cache) so hot paths
// such as live frame delivery do not run a SELECT per frame.
func (h *Hub) setting(key string) int64 {
	if _, ok := h.defs[key]; !ok {
		panic("unknown setting " + key)
	}
	h.setMu.RLock()
	v, cached := h.setCache[key]
	h.setMu.RUnlock()
	if cached {
		return v
	}
	v = h.settingQ(h.db, key)
	h.setMu.Lock()
	if h.setCache == nil {
		h.setCache = map[string]int64{}
	}
	h.setCache[key] = v
	h.setMu.Unlock()
	return v
}

// invalidateSettings drops the in-memory settings cache (after any write to
// the settings table).
func (h *Hub) invalidateSettings() {
	h.setMu.Lock()
	h.setCache = map[string]int64{}
	h.setMu.Unlock()
}

func (h *Hub) settingTx(tx *sql.Tx, key string) int64 {
	return h.settingQ(tx, key)
}

type rowQuerier interface {
	QueryRow(query string, args ...any) *sql.Row
}

func (h *Hub) settingQ(q rowQuerier, key string) int64 {
	d, ok := h.defs[key]
	if !ok {
		panic("unknown setting " + key)
	}
	var v int64
	if q.QueryRow(`SELECT value FROM settings WHERE key=?`, key).Scan(&v) == nil && v >= d.Min && v <= d.Max {
		return v
	}
	return d.Default
}

func (h *Hub) seconds(key string) time.Duration { return time.Duration(h.setting(key)) * time.Second }

func randString(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

func hashToken(s string) []byte { x := sha256.Sum256([]byte(s)); return x[:] }

// audit には本文やトークンを渡さない。
// v0.2.1 (H2): 閲覧系 (読み取り専用) の admin.*.list / admin.*.read / admin.badges などは
// 監査 DB には従来どおり記録するが、SSE のライブ配信には流さない。
func (h *Hub) audit(actor, action, target string, allowed bool, detail string) {
	now := h.now().Unix()
	res, err := h.db.Exec(`INSERT INTO audit(at,actor_id,action,target,allowed,detail) VALUES(?,?,?,?,?,?)`,
		now, actor, action, target, allowed, detail)
	if err == nil {
		seq, _ := res.LastInsertId()
		if !isReadOnlyAuditAction(action) {
			h.publishAdminEvent(adminEvent{Event: "audit", Seq: seq, At: rfc(now), ActorID: actor, Action: action, Target: target, Allowed: allowed, Detail: detail})
		}
	}
}

// Recover は緊急用: 全クライアントと持ち主のセッション・端末トークンを無効にする。
// サーバーにログインできる人だけが実行できる。復旧後は端末の『登録』で英数字 8 文字コードを
// 発行し、サーバーで `mcphub pair <8文字>` を実行して承認する (Owner が居なければ pair が自動作成する)。
func (h *Hub) Recover() error {
	now := h.now().Unix()
	if _, err := h.db.Exec(`UPDATE tokens SET revoked_at=? WHERE type='session' AND revoked_at IS NULL`, now); err != nil {
		return err
	}
	if _, err := h.db.Exec(`UPDATE clients SET revoked_at=? WHERE revoked_at IS NULL`, now); err != nil {
		return err
	}
	if _, err := h.db.Exec(`UPDATE tokens SET revoked_at=? WHERE type='device' AND revoked_at IS NULL`, now); err != nil {
		return err
	}
	h.audit("", "auth.recover", "", true, "")
	return nil
}

// Cleanup は期限を過ぎた監査ログなどを削除する。
func (h *Hub) Cleanup() {
	days := h.setting("audit_retention_days")
	h.db.Exec(`DELETE FROM audit WHERE at<?`, h.now().AddDate(0, 0, -int(days)).Unix())
	actDays := h.setting("activity_retention_days")
	h.db.Exec(`DELETE FROM activity WHERE at<?`, h.now().AddDate(0, 0, -int(actDays)).Unix())
	h.cleanupScreenLogs()
	h.db.Exec(`DELETE FROM codes WHERE expires_at<?`, h.now().Unix())
	h.db.Exec(`DELETE FROM idempotency WHERE expires_at<?`, h.now().Unix())
	h.db.Exec(`DELETE FROM ai_token_usage WHERE at<?`, h.now().AddDate(0, 0, -7).Unix())
	h.cleanupUploads()
	h.sweepExpiredSigns()
	h.sweepJobs()
	old := h.now().Add(-time.Duration(h.setting("history_retention_hours")) * time.Hour).Unix()
	h.db.Exec(`DELETE FROM jobs WHERE state IN('succeeded','failed','cancelled','unknown') AND updated_at<?`, old)
	h.db.Exec(`DELETE FROM ai_tasks WHERE state<>'running' AND created_at<?`, old)
	// #71: 完了済み MCP タスクのうち TTL を過ぎたものを片付ける。
	// #72: 確認期限（input_expires_at）を過ぎた input_required のタスクは先に取り消す。
	nowUnix := h.now().Unix()
	h.db.Exec(`UPDATE mcp_tasks SET state='cancelled',status_message='確認の期限が切れたためキャンセルしました',updated_at=?,
		input_requests='',pending_tool='',pending_args='',input_expires_at=0
		WHERE state='input_required' AND input_expires_at>0 AND input_expires_at<=?`, nowUnix, nowUnix)
	h.db.Exec(`DELETE FROM mcp_tasks WHERE state IN('completed','failed','cancelled') AND ttl_ms>0 AND created_at+ttl_ms/1000<?`, nowUnix)
	h.db.Exec(`DELETE FROM approvals WHERE state<>'pending' AND expires_at<? AND coalesce(valid_until,0)<?`, old, h.now().Unix())
	h.db.Exec(`DELETE FROM tokens WHERE type IN('oauth_access','oauth_refresh') AND expires_at<?`, h.now().Unix())
	h.db.Exec(`DELETE FROM tokens WHERE type IN('session','ai','device') AND expires_at IS NOT NULL AND expires_at<?`, h.now().Unix())
	// 一度も許可されなかったOAuthクライアントは早めに消す(既定12時間)
	dcrOld := h.now().Add(-time.Duration(h.setting("oauth_unused_client_hours")) * time.Hour).Unix()
	h.db.Exec(`DELETE FROM oauth_clients WHERE principal_id IS NULL AND created_at<?`, dcrOld)
	h.db.Exec(`DELETE FROM transfers WHERE job_id NOT IN(SELECT id FROM jobs)`)
	h.cleanTransferFiles()
	h.mu.Lock()
	h.buckets = map[string]*bucket{}
	h.mu.Unlock()
	h.cimdMu.Lock()
	h.cimdCache = map[string]cimdEntry{}
	h.cimdMu.Unlock()
}

type bucket struct {
	tokens float64
	last   time.Time
}

func (h *Hub) allowRate(key string) bool {
	return h.allowRateWith(key, h.setting("rate_limit_per_sec"), h.setting("rate_limit_burst"))
}

// allowRateWith は指定したキー・上限でトークンバケットを消費する。
func (h *Hub) allowRateWith(key string, ratePerSec, burstSize int64) bool {
	rate, burst := float64(ratePerSec), float64(burstSize)
	if rate <= 0 {
		rate = 1
	}
	if burst <= 0 {
		burst = 1
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.now()
	b := h.buckets[key]
	if b == nil {
		if len(h.buckets) > 65536 { // 無限に増やされないよう、いっぱいなら入れ替える
			h.buckets = map[string]*bucket{}
		}
		b = &bucket{tokens: burst, last: now}
		h.buckets[key] = b
	}
	b.tokens = min(burst, b.tokens+max(0, now.Sub(b.last).Seconds())*rate) // 時計が戻っても減らさない
	b.last = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

func (h *Hub) allowDCRRate(ip string) bool {
	perMin := float64(h.setting("oauth_register_per_min"))
	rate := perMin / 60.0
	burst := max(float64(2), perMin)
	key := "dcr:" + ip
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.now()
	b := h.buckets[key]
	if b == nil {
		if len(h.buckets) > 65536 {
			h.buckets = map[string]*bucket{}
		}
		b = &bucket{tokens: burst, last: now}
		h.buckets[key] = b
	}
	b.tokens = min(burst, b.tokens+max(0, now.Sub(b.last).Seconds())*rate)
	b.last = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}
