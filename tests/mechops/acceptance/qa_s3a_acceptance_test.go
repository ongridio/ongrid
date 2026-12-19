package acceptance

// QA 独立验证（T-52 / T-53）：**真实 SQLite** 端到端。
//
// 工程师自报"未做 SQLite 端到端，只有替身级覆盖"。替身能证明"分批循环调用了
// 一个按 limit 截断的函数"，但证明不了下面这几件事，而它们恰好是验收原文：
//
//	① 真表的 DELETE 真的按 occurred_at / labeled_at 切（而不是写了另一个列名）
//	② 清理之后**回头看表**，过期行真的是 0（不是"删了 N 行"这种过程指标）
//	③ 三个保留期从 system_settings 读到真表并驱动真删除（settings → policy → SQL）
//	④ 新的配置写入口碰不到 mechops_cost（T-30 的 write-once 快照）
//
// 这四条只要有一条只靠替身，就会出现"测试全绿但装机后数据没删干净"。

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"gorm.io/gorm"

	auditbiz "github.com/ongridio/ongrid/internal/manager/biz/audit"
	bizmechops "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	bizsetting "github.com/ongridio/ongrid/internal/manager/biz/setting"
	auditstore "github.com/ongridio/ongrid/internal/manager/data/audit/store"
	mechopsdata "github.com/ongridio/ongrid/internal/manager/data/mechops/store"
	settingstore "github.com/ongridio/ongrid/internal/manager/data/setting/store"
	auditmodel "github.com/ongridio/ongrid/internal/manager/model/audit"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	settingmodel "github.com/ongridio/ongrid/internal/manager/model/setting"
	mechopsserver "github.com/ongridio/ongrid/internal/manager/server/mechops"
	auditmw "github.com/ongridio/ongrid/internal/manager/server/middleware"
	mechopssvc "github.com/ongridio/ongrid/internal/manager/service/mechops"
	"github.com/ongridio/ongrid/internal/pkg/auditctx"
	"github.com/ongridio/ongrid/tests/mechops/fixtures"
)

// qaStack 是"真实 store → 真实 biz → 真实 HTTP"的机电运维栈，唯一的替身是 IAM
// （脚本化域集合，与 harness_test.go 同一取舍）。
//
// 与 harness 的差别：这里**装配了 T-53 的 Retention 端口与真实的 setting.Service**
// —— harness 没装，所以它跑不了"清理之后再数一遍"这条验收。
type qaStack struct {
	tb     testing.TB
	DB     *gorm.DB
	DS     *fixtures.Dataset
	Repo   *mechopsdata.Repo
	Domain *bizmechops.Service
	Server *httptest.Server
}

func newQAStack(tb testing.TB) *qaStack {
	tb.Helper()

	db, ds := fixtures.SeededDBWith(tb, fixtures.DefaultOptions())
	if err := settingstore.Migrate(db); err != nil {
		tb.Fatalf("setting store Migrate: %v", err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))

	repo := mechopsdata.New(db)
	settings := bizsetting.New(settingstore.NewRepo(db), log)
	iam := fixtures.NewFakeIAM()

	domain := bizmechops.New(bizmechops.Options{
		// HistoryRetentionDays 留 0 → 服务内部按 StatusHistoryRetentionDefaultDays
		// （90）跑，与生产默认一致。
		Config:    bizmechops.Config{Enabled: true, SeedCatalogs: true},
		Types:     repo,
		Sites:     repo,
		Resources: repo,
		Collect:   repo,
		Status:    repo,
		Alerts:    repo,
		Orders:    repo,
		Views:     repo,
		Contracts: repo,
		FA:        repo,
		Ledger:    repo,
		Audit:     repo,
		Labels:    repo,
		// T-53：与 cmd/ongrid/bootstrap_mechops.go 同一装配（同一个 *store.Repo）。
		Retention: repo,
		// T-52：真实 setting.Service（含它自己的缓存与校验），与 bootstrap 的
		// settingsAdapter 同形。
		Settings: settingServicePort{svc: settings},
		IAM:      iam,
		Log:      log,
	})
	svc := mechopssvc.New(domain, iam)
	auditUC := auditbiz.New(auditstore.New(db), log)

	router := chi.NewRouter()
	router.Use(auditmw.AuditMiddleware(auditUC))
	router.Use(verifyIdentityMiddleware)
	mechopsserver.New(svc).Register(router)

	h := &qaStack{tb: tb, DB: db, DS: ds, Repo: repo, Domain: domain}
	h.Server = httptest.NewServer(router)
	tb.Cleanup(h.Server.Close)
	return h
}

// do 发一次真实 HTTP 请求。
func (h *qaStack) do(method, path string, body any, as caller) response {
	h.tb.Helper()
	raw := marshalBody(h.tb, body)
	var reader io.Reader
	if raw != nil {
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, h.Server.URL+path, reader)
	if err != nil {
		h.tb.Fatalf("new request: %v", err)
	}
	if raw != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if as.Name != "" {
		req.Header.Set(callerSelector, as.Name)
	}
	resp, err := h.Server.Client().Do(req)
	if err != nil {
		h.tb.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	buf, err := io.ReadAll(resp.Body)
	if err != nil {
		h.tb.Fatalf("read body: %v", err)
	}
	return response{Status: resp.StatusCode, Header: resp.Header, Body: buf}
}

// ---------------------------------------------------------------------------
// 造数
// ---------------------------------------------------------------------------

// seedFAStateHistory 直接往真表里插 n 行，occurredAt 由调用方给。
func (h *qaStack) seedFAStateHistory(n int, occurredAt time.Time) {
	h.tb.Helper()
	rows := make([]*mechops.FaStateHistory, 0, n)
	for i := 0; i < n; i++ {
		rows = append(rows, &mechops.FaStateHistory{
			FunctionalAssetID: uint64(i%9 + 1),
			FaCode:            "QA-FA",
			FromState:         "healthy",
			ToState:           "degraded",
			Reason:            "qa_seed",
			Score:             0.5,
			OccurredAt:        occurredAt,
		})
	}
	if err := h.DB.CreateInBatches(rows, 500).Error; err != nil {
		h.tb.Fatalf("seed fa_state_history: %v", err)
	}
}

// qaLabelIncidentSeq 给合成标注发号。它必须跨用例唯一：表上是
// uk_al_incident（incident_id 唯一），同一个用例里造两批就会撞。
var qaLabelIncidentSeq atomic.Uint64

func init() { qaLabelIncidentSeq.Store(900000) }

// seedAlertLabels 直接往真表里插 n 行。incident_id 用远离夹具的基数，
// 避免撞 uk_al_incident（表上没有真实 FK，所以不需要真的建 incident）。
func (h *qaStack) seedAlertLabels(n int, labeledAt time.Time) {
	h.tb.Helper()
	rows := make([]*mechops.AlertLabel, 0, n)
	for i := 0; i < n; i++ {
		rows = append(rows, &mechops.AlertLabel{
			IncidentID:         qaLabelIncidentSeq.Add(1),
			IsTrue:             mechops.IsTrueTrue,
			RootCauseConfirmed: mechops.RootCauseConfirmed,
			Rework:             mechops.ReworkNo,
			LabeledBy:          7,
			LabeledAt:          labeledAt,
		})
	}
	if err := h.DB.CreateInBatches(rows, 200).Error; err != nil {
		h.tb.Fatalf("seed alert labels: %v", err)
	}
}

// countRows 是"回头看表"的唯一口径：直接 SQL 数一遍。
func (h *qaStack) countRows(model any, where string, args ...any) int64 {
	h.tb.Helper()
	q := h.DB.Model(model)
	if where != "" {
		q = q.Where(where, args...)
	}
	var n int64
	if err := q.Count(&n).Error; err != nil {
		h.tb.Fatalf("count rows: %v", err)
	}
	return n
}

// ---------------------------------------------------------------------------
// ① 清理后过期数据为 0（真实 SQLite，>5000 行，必须分两批以上）
// ---------------------------------------------------------------------------

// TestQA_T53_CleanupLeavesZeroOverdueRowsInSQLite 是本次最重要的一条验收。
//
// 造数 → 跑真实清理 → **回头数表**：过期行必须是 0，且在保留期内的行一行都不能
// 少。同时用真实库证明 6,000 行不是一条 DELETE 全扫掉（单批 ≤5,000、批数 ≥2）。
func TestQA_T53_CleanupLeavesZeroOverdueRowsInSQLite(t *testing.T) {
	h := newQAStack(t)
	ctx := context.Background()
	now := time.Now()

	const (
		faOverdue  = 6000 // > 5000：必须分成 5000 + 1000 两批
		faFresh    = 25
		labelOver  = 7
		labelFresh = 5
	)
	// 造得离边界远一些（200 天 vs 180、400 天 vs 365）：断言的是"过期/未过期"
	// 这个二元判断，不该被 180 天那一刻的毫秒差弄成 flaky。
	h.seedFAStateHistory(faOverdue, now.AddDate(0, 0, -200))
	h.seedFAStateHistory(faFresh, now.Add(-24*time.Hour))
	h.seedAlertLabels(labelOver, now.AddDate(0, 0, -400))
	h.seedAlertLabels(labelFresh, now.AddDate(0, 0, -30))

	faCutoff := now.AddDate(0, 0, -mechops.FaStateHistoryRetentionDays)
	labelCutoff := now.AddDate(0, 0, -mechops.AlertLabelRetentionDays)

	// 前提：库里真的有这么多过期数据（否则"清理后为 0"是空断言）。
	if got := h.countRows(&mechops.FaStateHistory{}, "occurred_at < ?", faCutoff); got < faOverdue {
		t.Fatalf("清理前过期流水 = %d, want ≥%d（造数没进去）", got, faOverdue)
	}
	if got := h.countRows(&mechops.AlertLabel{}, "labeled_at < ?", labelCutoff); got < labelOver {
		t.Fatalf("清理前过期标注 = %d, want ≥%d", got, labelOver)
	}
	freshFABefore := h.countRows(&mechops.FaStateHistory{}, "occurred_at >= ?", faCutoff)
	freshLabelBefore := h.countRows(&mechops.AlertLabel{}, "labeled_at >= ?", labelCutoff)

	// ---- 触发一次真实清理（RunCleanupLoop 的 6h ticker 内部调的就是它）----
	res, err := h.Domain.CleanupOnce(ctx)
	if err != nil {
		t.Fatalf("CleanupOnce: %v", err)
	}

	// ★ 硬指标：回头数一遍，过期行必须为 0。
	if got := h.countRows(&mechops.FaStateHistory{}, "occurred_at < ?", faCutoff); got != 0 {
		t.Fatalf("清理后 mechops_fa_state_history 仍有过期行 %d 行，验收要求 0", got)
	}
	if got := h.countRows(&mechops.AlertLabel{}, "labeled_at < ?", labelCutoff); got != 0 {
		t.Fatalf("清理后 mechops_alert_labels 仍有过期行 %d 行，验收要求 0", got)
	}
	// 反向：保留期内的行一行都不能少（"删干净"不能靠多删实现）。
	if got := h.countRows(&mechops.FaStateHistory{}, "occurred_at >= ?", faCutoff); got != freshFABefore {
		t.Fatalf("保留期内的流水从 %d 行变成 %d 行：清理误删了未过期数据", freshFABefore, got)
	}
	if got := h.countRows(&mechops.AlertLabel{}, "labeled_at >= ?", labelCutoff); got != freshLabelBefore {
		t.Fatalf("保留期内的标注从 %d 行变成 %d 行：清理误删了未过期数据", freshLabelBefore, got)
	}
	// 删除量对得上（6000 + 夹具里可能已有的过期行，所以用 ≥）。
	if res.PrunedFAStateHistory < faOverdue {
		t.Fatalf("PrunedFAStateHistory = %d, want ≥%d", res.PrunedFAStateHistory, faOverdue)
	}
	if res.Skipped["mechops_fa_state_history"] != "" || res.Skipped["mechops_alert_labels"] != "" {
		t.Fatalf("两张表被跳过：%v（端口没装配的话这条验收不成立）", res.Skipped)
	}
	// 分批：6000 行不能一条 DELETE 扫完。
	if len(res.PerBatch) < 2 {
		t.Fatalf("PerBatch = %v（%d 批）：6000 行必须分批，单条 DELETE 会锁库",
			res.PerBatch, len(res.PerBatch))
	}
	for i, n := range res.PerBatch {
		if n > 5000 {
			t.Fatalf("第 %d 批删了 %d 行, 验收要求每批 ≤5000", i+1, n)
		}
		if n <= 0 {
			t.Fatalf("第 %d 批删了 %d 行：PerBatch 里不该出现 0（那是退出条件，不是一批）", i+1, n)
		}
	}
}

// qaRetentionRow 是 GET /retention/status 里的一张表。
type qaRetentionRow struct {
	Table         string `json:"table"`
	RetentionDays int    `json:"retention_days"`
	Enabled       bool   `json:"enabled"`
	Wired         bool   `json:"wired"`
	Overdue       int64  `json:"overdue"`
	OverdueKnown  bool   `json:"overdue_known"`
	LastPruned    int64  `json:"last_pruned"`
}

// qaRetentionStatus 是 GET /retention/status 的响应体。
type qaRetentionStatus struct {
	Tables       []qaRetentionRow `json:"tables"`
	BatchCeiling int              `json:"batch_ceiling"`
	PaceMillis   int64            `json:"pace_millis"`
}

// qaRowOf 取一张表的行；找不到返回零值（调用方的断言会因此变红）。
func qaRowOf(rows []qaRetentionRow, table string) qaRetentionRow {
	for _, row := range rows {
		if row.Table == table {
			return row
		}
	}
	return qaRetentionRow{}
}

// TestQA_T53_RetentionStatusEndpointProvesZeroOverdue 用**真端点**回答
// "清理后过期数据为 0"，并证明"没测 ≠ 0"。
//
// 注意 mechops_status_history 没有过期行计数端口：它必须如实报
// overdue_known=false。把"没验"报成 0 是这套验收最危险的作弊方式。
func TestQA_T53_RetentionStatusEndpointProvesZeroOverdue(t *testing.T) {
	h := newQAStack(t)
	now := time.Now()
	h.seedFAStateHistory(3, now.AddDate(0, 0, -200))
	h.seedAlertLabels(2, now.AddDate(0, 0, -400))

	var before qaRetentionStatus
	resp := h.do(http.MethodGet, "/v1/mechops/retention/status", nil, super)
	if resp.Status != http.StatusOK {
		t.Fatalf("GET /retention/status = %d (body %.300s)", resp.Status, resp.Body)
	}
	resp.JSON(t, &before)

	// 清理前：三张表都在报表里，且两串数字与实现一致。
	if len(before.Tables) != 3 {
		t.Fatalf("tables = %d, want 3", len(before.Tables))
	}
	if before.BatchCeiling > 5000 || before.BatchCeiling <= 0 {
		t.Fatalf("batch_ceiling = %d, 验收要求 0 < ceiling ≤ 5000", before.BatchCeiling)
	}
	if before.PaceMillis < 200 {
		t.Fatalf("pace_millis = %d, 验收要求 ≥200", before.PaceMillis)
	}
	if got := qaRowOf(before.Tables, "mechops_fa_state_history"); !got.OverdueKnown || got.Overdue < 3 {
		t.Fatalf("清理前 fa 过期行 = %d (known=%v), want ≥3/true", got.Overdue, got.OverdueKnown)
	}
	// P2-9 修复后：status_history 也有计数端口（CountStatusHistoryBefore），
	// 装配齐全（Status + Retention）时 wired/overdue_known 必须为 true ——
	// 既不能把「没验」伪装成 0，也不能在端口已接时继续报未知。
	if got := qaRowOf(before.Tables, "mechops_status_history"); !got.Wired || !got.OverdueKnown {
		t.Fatalf("mechops_status_history wired=%v overdue_known=%v, want true/true", got.Wired, got.OverdueKnown)
	}

	// 跑一次真实清理，再用同一个端点回答。
	if _, err := h.Domain.CleanupOnce(context.Background()); err != nil {
		t.Fatalf("CleanupOnce: %v", err)
	}
	var after qaRetentionStatus
	resp = h.do(http.MethodGet, "/v1/mechops/retention/status", nil, super)
	if resp.Status != http.StatusOK {
		t.Fatalf("GET /retention/status（清理后）= %d (body %.300s)", resp.Status, resp.Body)
	}
	resp.JSON(t, &after)
	for _, name := range []string{"mechops_fa_state_history", "mechops_alert_labels"} {
		row := qaRowOf(after.Tables, name)
		if !row.OverdueKnown {
			t.Fatalf("%s 的过期行数未知（overdue_known=false）：这条验收不成立", name)
		}
		if row.Overdue != 0 {
			t.Fatalf("%s 清理后仍有过期行 %d 行", name, row.Overdue)
		}
		if row.LastPruned == 0 {
			t.Fatalf("%s 的 last_pruned = 0：清理的账没记上（页面无法回答'上次删了多少'）", name)
		}
		if !row.Enabled || !row.Wired {
			t.Fatalf("%s enabled=%v wired=%v, want true/true", name, row.Enabled, row.Wired)
		}
	}
	if got := qaRowOf(after.Tables, "mechops_status_history"); !got.OverdueKnown || got.Overdue != 0 {
		t.Fatalf("mechops_status_history 清理后 overdue=%d known=%v, want 0/true", got.Overdue, got.OverdueKnown)
	}
}

// ---------------------------------------------------------------------------
// ② 保留期从 system_settings 热更新到**真删除**
// ---------------------------------------------------------------------------

// TestQA_T52_RetentionChangeReachesTheSQL 把 T-52 与 T-53 串起来：
//
//	PATCH /settings → system_settings 真表 → 下一次 CleanupOnce 的 WHERE 子句
//
// 只测 biz 层会漏掉"配置存进去了但清理循环读的是启动配置"这一类缺陷（那正是
// 本任务要消灭的"改了要重启"）。
func TestQA_T52_RetentionChangeReachesTheSQL(t *testing.T) {
	h := newQAStack(t)
	ctx := context.Background()
	now := time.Now()

	// 100 天前的流水：在默认 180 天保留期之内 → 第一轮不该删。
	h.seedFAStateHistory(4, now.AddDate(0, 0, -100))
	cutoff100 := now.AddDate(0, 0, -100)
	beforeCount := h.countRows(&mechops.FaStateHistory{}, "occurred_at < ?", now.AddDate(0, 0, -90))
	_ = beforeCount
	if got := h.countRows(&mechops.FaStateHistory{}, "occurred_at <= ?", cutoff100); got < 4 {
		t.Fatalf("造数没进去：100 天前的行只有 %d 行", got)
	}
	if _, err := h.Domain.CleanupOnce(ctx); err != nil {
		t.Fatalf("第一轮 CleanupOnce: %v", err)
	}
	if got := h.countRows(&mechops.FaStateHistory{}, "occurred_at <= ?", cutoff100); got < 4 {
		t.Fatalf("默认 180 天保留期下，100 天前的流水被删了（剩 %d 行）", got)
	}

	// 运维把保留期改成 30 天（真实 PATCH）。
	thirty := 30
	resp := h.do(http.MethodPatch, "/v1/mechops/settings",
		map[string]any{"retention_fa_state_history_days": thirty}, super)
	if resp.Status != http.StatusOK {
		t.Fatalf("PATCH /settings = %d (body %.300s)", resp.Status, resp.Body)
	}
	var view struct {
		Items []struct {
			Key    string `json:"key"`
			Value  string `json:"value"`
			Source string `json:"source"`
		} `json:"items"`
	}
	resp.JSON(t, &view)
	found := false
	for _, item := range view.Items {
		if item.Key == "retention_fa_state_history_days" {
			found = true
			if item.Value != "30" || item.Source != "db" {
				t.Fatalf("保存后的生效值 = %s/%s, want 30/db", item.Value, item.Source)
			}
		}
	}
	if !found {
		t.Fatal("PATCH 返回体里没有 retention_fa_state_history_days")
	}
	// 库里真的有这行（走的是 settings 域自己的写路径，不是内存）。
	var row settingmodel.Setting
	if err := h.DB.Where("category = ? AND `key` = ?", settingmodel.CategoryMechopsOps,
		settingmodel.KeyMechopsRetentionFAStateHistoryDays).First(&row).Error; err != nil {
		t.Fatalf("system_settings 里没有这一行：%v", err)
	}
	if row.Value != "30" {
		t.Fatalf("system_settings 里的值 = %q, want 30", row.Value)
	}

	// 下一轮清理：100 天前的流水必须被删（不重启、不等 6h ticker）。
	if _, err := h.Domain.CleanupOnce(ctx); err != nil {
		t.Fatalf("第二轮 CleanupOnce: %v", err)
	}
	if got := h.countRows(&mechops.FaStateHistory{}, "occurred_at <= ?", cutoff100); got != 0 {
		t.Fatalf("保留期改成 30 天并跑了一轮清理后，100 天前的流水还剩 %d 行："+
			"配置没有热更新到清理路径上（运维只能重启）", got)
	}
}

// ---------------------------------------------------------------------------
// ④ 配置变更审计（真实 audit_logs 表）
// ---------------------------------------------------------------------------

// TestQA_T52_ConfigChangeIsAuditedWithBeforeAndAfter 钉住"配置变更审计"。
//
// 判据是**审计行里带改前/改后两个值**：只记"谁点了保存"而不记改成什么，等于
// 追查不了"昨天谁把保留期从 180 改成 30"。成功与失败各一条（失败的那条要带
// error_code，否则"为什么没保存"只能靠猜）。
func TestQA_T52_ConfigChangeIsAuditedWithBeforeAndAfter(t *testing.T) {
	h := newQAStack(t)

	resp := h.do(http.MethodPatch, "/v1/mechops/settings",
		map[string]any{"retention_fa_state_history_days": 30, "notifications_enabled": false}, super)
	if resp.Status != http.StatusOK {
		t.Fatalf("PATCH /settings = %d (body %.300s)", resp.Status, resp.Body)
	}

	var rows []auditmodel.Log
	if err := h.DB.Where("action = ?", auditctx.ActionMechopsSettingsUpdate).
		Order("id asc").Find(&rows).Error; err != nil {
		t.Fatalf("query audit_logs: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("审计行 = %d, want 1（一次保存一条）", len(rows))
	}
	row := rows[0]
	if row.Status != auditctx.StatusSuccess {
		t.Fatalf("审计 status = %q, want success", row.Status)
	}
	var payload struct {
		Changes []struct {
			Key  string `json:"key"`
			From string `json:"from"`
			To   string `json:"to"`
		} `json:"changes"`
	}
	if err := json.Unmarshal([]byte(row.PayloadJSON), &payload); err != nil {
		t.Fatalf("payload 不是 JSON: %v (raw=%.200s)", err, row.PayloadJSON)
	}
	if len(payload.Changes) != 2 {
		t.Fatalf("payload.changes = %d 条, want 2（改了哪两项就要记哪两项）", len(payload.Changes))
	}
	got := map[string]string{}
	for _, c := range payload.Changes {
		got[c.Key] = c.From + "->" + c.To
	}
	if got["retention_fa_state_history_days"] != "180->30" {
		t.Fatalf("保留期变更 = %q, want 180->30（改前必须是**生效值**，不是空）",
			got["retention_fa_state_history_days"])
	}
	if got["notifications_enabled"] != "true->false" {
		t.Fatalf("通知开关变更 = %q, want true->false", got["notifications_enabled"])
	}

	// 校验失败也要留痕，并带 error_code。
	resp = h.do(http.MethodPatch, "/v1/mechops/settings",
		map[string]any{"retention_alert_labels_days": -1}, super)
	if resp.Status != http.StatusBadRequest {
		t.Fatalf("负数保留期 = %d, want 400 (body %.200s)", resp.Status, resp.Body)
	}
	rows = nil
	if err := h.DB.Where("action = ? AND status = ?", auditctx.ActionMechopsSettingsUpdate,
		auditctx.StatusFailure).Find(&rows).Error; err != nil {
		t.Fatalf("query failed audit: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("失败审计行 = %d, want 1", len(rows))
	}
	if rows[0].ErrorCode == "" {
		t.Fatal("失败审计缺 error_code：只有 400 说明不了为什么没保存")
	}
}

// ---------------------------------------------------------------------------
// ③ 新的配置写入口碰不到 mechops_cost（T-30 write-once）
// ---------------------------------------------------------------------------

// TestQA_T30_SettingsPatchCannotRewriteCostRates 是 T-52 对 T-30 的回归门。
//
// T-30 的语义是"费率冻结在工单行上"。T-52 给 SettingsPort 加了 Write 侧，
// 最危险的实现方式是把它接到 mechops_cost 类目上（一次保存就把费率改了，
// 半年后复算历史单会得出不同的数字，而且快照已被覆写、无法回滚）。
//
// 断言用**行为**而不是注释：走新的 PATCH /settings 改五项配置，然后
//
//	① mechops_cost 类目的每一行必须逐字节不变
//	② 已存在工单的成本与行上快照费率必须不变
func TestQA_T30_SettingsPatchCannotRewriteCostRates(t *testing.T) {
	s := newVerifyStack(t)
	s.putRate("labor_rate_cent_per_hour", "12000")
	s.putRate("downtime_loss_cent_per_minute", "500")

	inc := s.DS.IncidentsIn(fixtures.DomA)[0]
	order := s.createOrder(map[string]any{"incident_id": inc.ID, "level_code": "P3", "title": "QA 费率冻结"})
	if got := s.patchCost(order.ID, map[string]any{"labor_minutes": 60}); got.Status != http.StatusOK {
		t.Fatalf("PATCH cost: %d (body %.300s)", got.Status, got.Body)
	}
	before, _ := s.detail(order.ID)
	if before.Cost.LaborCostCent == nil || *before.Cost.LaborCostCent != 12000 {
		t.Fatalf("建单后人工成本 = %v, want 12000", before.Cost.LaborCostCent)
	}

	// 快照：mechops_cost 类目的每一行。
	costRows := func() map[string]string {
		var rows []settingmodel.Setting
		if err := s.DB.Where("category = ?", settingmodel.CategoryMechopsCost).Find(&rows).Error; err != nil {
			t.Fatalf("query mechops_cost: %v", err)
		}
		out := make(map[string]string, len(rows))
		for _, r := range rows {
			out[r.Key] = r.Value
		}
		return out
	}
	ratesBefore := costRows()
	if len(ratesBefore) == 0 {
		t.Fatal("mechops_cost 一行都没有：前提不成立")
	}

	// 通过新的配置写入口改**全部五项**运行开关（含三个保留期）。
	off := false
	severity := "critical"
	days := map[string]int{
		"retention_status_history_days":   45,
		"retention_fa_state_history_days": 120,
		"retention_alert_labels_days":     200,
	}
	resp := s.do(http.MethodPatch, "/v1/mechops/settings", map[string]any{
		"notifications_enabled":           off,
		"notify_min_severity":             severity,
		"retention_status_history_days":   days["retention_status_history_days"],
		"retention_fa_state_history_days": days["retention_fa_state_history_days"],
		"retention_alert_labels_days":     days["retention_alert_labels_days"],
	}, super)
	if resp.Status != http.StatusOK {
		t.Fatalf("PATCH /settings = %d (body %.300s)", resp.Status, resp.Body)
	}

	// ① 费率行逐字节不变。
	ratesAfter := costRows()
	if len(ratesAfter) != len(ratesBefore) {
		t.Fatalf("mechops_cost 行数从 %d 变成 %d：新写入口动到了成本类目",
			len(ratesBefore), len(ratesAfter))
	}
	for key, want := range ratesBefore {
		if got := ratesAfter[key]; got != want {
			t.Fatalf("mechops_cost/%s 从 %q 变成 %q：配置页保存改写了费率（T-30 的 write-once 被打破）",
				key, want, got)
		}
	}

	// ② 老单的成本与快照费率不变。
	after, _ := s.detail(order.ID)
	if after.Cost.LaborCostCent == nil || *after.Cost.LaborCostCent != 12000 {
		t.Fatalf("保存配置后老单人工成本 = %v, want 12000（费率必须冻结在行上）",
			after.Cost.LaborCostCent)
	}
	if after.Cost.LaborRateCent == nil || *after.Cost.LaborRateCent != 12000 {
		t.Fatalf("保存配置后老单 labor_rate_cent = %v, want 12000", after.Cost.LaborRateCent)
	}

	// ③ 新写入口只能写 mechops_ops 类目：其它类目的行数不变。
	var opsRows int64
	if err := s.DB.Model(&settingmodel.Setting{}).
		Where("category = ?", settingmodel.CategoryMechopsOps).Count(&opsRows).Error; err != nil {
		t.Fatalf("count mechops_ops: %v", err)
	}
	if opsRows != 5 {
		t.Fatalf("mechops_ops 行数 = %d, want 5（一次 PATCH 写五项）", opsRows)
	}
}
