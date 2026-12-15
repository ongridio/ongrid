package acceptance

// T-31 独立验证（QA）：真实 SQLite + 真实 store + 真实 biz + 真实 chi 路由，
// 三层贯通。工程师各层各用一份 fake，缝从来没被同时穿过；本文件专门走那条缝。
//
// 覆盖：
//
//	① n=8 候选（症状锚点 8 台证据设备）→ 先截断再分配：5 条 + Σ == score + total 如实报 8
//	② 七个 retrieval_mode 里的三个由**真实数据**触发：matched_local / family_only / unclassified
//	   （unclassified 的候选必须不是编造结论：basis=incident_only、score=10、无因果措辞）
//	③ limit 边界：>5 → 400（不是静默截断）；缺省/0 → 5
//	④ 影响面 250 台：Truncated / Total 的实际语义（与设计 §7.2 对照）
//	⑤ 13 个种子模板的反向覆盖（以数据库为准，不读工程师的映射表）
//	⑥ active_incidents 与根因候选出处同源（同一份谓词集算出来的集合一致）

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	mechopsserver "github.com/ongridio/ongrid/internal/manager/server/mechops"
	auditmw "github.com/ongridio/ongrid/internal/manager/server/middleware"
	mechopssvc "github.com/ongridio/ongrid/internal/manager/service/mechops"

	bizmechops "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	mechopsdata "github.com/ongridio/ongrid/internal/manager/data/mechops/store"
	alertmodel "github.com/ongridio/ongrid/internal/manager/model/alert"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// seedVerifyResource 建一台设备并返回实体。
func seedVerifyResource(t *testing.T, h *harness, repo *mechopsdata.Repo, code, section string, nodeID *uint64) *mechops.Resource {
	t.Helper()
	res := &mechops.Resource{
		ResourceCode: code, Name: code, ResourceType: "switch",
		SiteID: 1, SiteCode: "SITE-V", SectionCode: section, Dom: "dom:1001",
		NodeID: nodeID,
		Status: mechops.StatusUnknown, Reachability: mechops.ReachabilityUnknown,
		Health: mechops.HealthUnknown, Availability: mechops.AvailabilityUnknown,
		LabelsJSON: "{}", PropsJSON: "{}", Enabled: true,
	}
	if err := repo.CreateResource(context.Background(), res); err != nil {
		t.Fatalf("create resource %s: %v", code, err)
	}
	return res
}

// seedVerifyIncident 写一条告警 + 它的域投影。
func seedVerifyIncident(t *testing.T, h *harness, repo *mechopsdata.Repo, inc *alertmodel.Incident, res *mechops.Resource) {
	t.Helper()
	if inc.LabelsJSON == "" {
		inc.LabelsJSON = fmt.Sprintf(`{"resource_id":"%d","mechops_level":"P2"}`, res.ID)
	}
	if inc.AnnotationsJSON == "" {
		inc.AnnotationsJSON = "{}"
	}
	if inc.Severity == "" {
		inc.Severity = "major"
	}
	if inc.Summary == "" {
		inc.Summary = inc.Title
	}
	if inc.Description == "" {
		inc.Description = inc.Title
	}
	if inc.FirstFiredAt.IsZero() {
		inc.FirstFiredAt = time.Now().Add(-time.Hour)
	}
	if inc.LastFiredAt.IsZero() {
		inc.LastFiredAt = inc.FirstFiredAt
	}
	if err := h.DB.Create(inc).Error; err != nil {
		t.Fatalf("create incident %d: %v", inc.ID, err)
	}
	if err := repo.UpsertScope(context.Background(), []*mechops.AlertScope{{
		IncidentID: inc.ID, Dom: res.Dom, SectionCode: res.SectionCode, SiteCode: res.SiteCode,
		PrimaryResourceID: res.ID, ResourceType: res.ResourceType, LevelCode: "P2",
		Status: inc.Status, FirstFiredAt: &inc.FirstFiredAt,
	}}); err != nil {
		t.Fatalf("upsert scope %d: %v", inc.ID, err)
	}
}

func verifyUint64Ptr(v uint64) *uint64 { return &v }

// wireSymptoms 重建一个**症状端口已装配**的 domain 服务（验收栈的默认 harness
// 没接 T-18 的 SymptomRepo，症状锚点会直接降级成 symptom_evidence_unavailable）。
//
// 只在需要"8 台证据设备"这种规模的真实现场里用：不然它会把 harness 的装配
// 意图改掉（其他用例依赖默认装配）。
func (h *harness) wireSymptoms(t *testing.T) {
	t.Helper()
	repo := mechopsdata.New(h.DB)
	log := slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
	domain := bizmechops.New(bizmechops.Options{
		Config:     bizmechops.Config{Enabled: true, SeedCatalogs: true},
		Types:      repo,
		Sites:      repo,
		Resources:  repo,
		Collect:    repo,
		Status:     repo,
		Alerts:     repo,
		Orders:     repo,
		Views:      repo,
		Contracts:  repo,
		FA:         repo,
		Ledger:     repo,
		Audit:      repo,
		IAM:        h.IAM,
		Metrics:    h.Metrics,
		Notify:     h.Notify,
		EdgeConfig: h.EdgeConfig,
		Skills:     h.Skills,
		Edges:      h.Edges,
		Labels:     repo,
		Symptoms:   repo,
		Log:        log,
	})
	svc := mechopssvc.New(domain, h.IAM)
	router := chi.NewRouter()
	router.Use(auditmw.AuditMiddleware(h.Audit))
	router.Use(h.identityMiddleware)
	mechopsserver.New(svc).Register(router)
	h.Server.Close()
	h.Server = httptest.NewServer(router)
	t.Cleanup(h.Server.Close)
}

func disableVerifyTemplate(t *testing.T, h *harness, code string) {
	t.Helper()
	res := h.DB.Exec("UPDATE mechops_rule_templates SET enabled = 0 WHERE template_code = ?", code)
	if res.Error != nil {
		t.Fatalf("disable template %s: %v", code, res.Error)
	}
	if res.RowsAffected != 1 {
		t.Fatalf("disable template %s: 影响 %d 行，seed 里没有这条模板？", code, res.RowsAffected)
	}
}

type rootCauseBody struct {
	IncidentID      uint64 `json:"incident_id"`
	AnchorResource  uint64 `json:"anchor_resource_id"`
	Axis            string `json:"axis"`
	FaultCode       string `json:"fault_code"`
	FaultFamily     string `json:"fault_family"`
	RetrievalMode   string `json:"retrieval_mode"`
	Score           int    `json:"score"`
	MaxScore        int    `json:"max_score"`
	CandidatesTotal int    `json:"candidates_total"`
	ScoringVersion  string `json:"scoring_version"`
	Degraded        []string
	Candidates      []struct {
		Rank         int    `json:"rank"`
		ResourceID   uint64 `json:"resource_id"`
		Axis         string `json:"axis"`
		FaultCode    string `json:"fault_code"`
		FaultFamily  string `json:"fault_family"`
		Title        string `json:"title"`
		Basis        string `json:"basis"`
		RawScore     int    `json:"raw_score"`
		Contribution int    `json:"contribution"`
		Factors      []struct {
			ID    string `json:"id"`
			Value int    `json:"value"`
		} `json:"factors"`
		Evidence []struct {
			Kind       string `json:"kind"`
			IncidentID uint64 `json:"incident_id"`
			ResourceID uint64 `json:"resource_id"`
			Ref        string `json:"ref"`
		} `json:"evidence"`
	} `json:"candidates"`
}

// assertSumInvariant 是验收硬约束的 HTTP 层版本。
func (b rootCauseBody) assertSumInvariant(t *testing.T) {
	t.Helper()
	if b.MaxScore != 100 {
		t.Fatalf("max_score = %d, want 100", b.MaxScore)
	}
	if b.Score <= 0 || b.Score > b.MaxScore {
		t.Fatalf("score = %d, want 0 < score <= %d", b.Score, b.MaxScore)
	}
	if len(b.Candidates) < 1 {
		t.Fatal("候选为空：验收要求不空集")
	}
	sum := 0
	for i, c := range b.Candidates {
		if c.Rank != i+1 {
			t.Fatalf("第 %d 条 rank = %d", i, c.Rank)
		}
		if c.Contribution < 1 {
			t.Fatalf("第 %d 条 contribution = %d, want >= 1", i, c.Contribution)
		}
		fsum := 0
		for _, f := range c.Factors {
			fsum += f.Value
		}
		if fsum != c.RawScore {
			t.Fatalf("第 %d 条 Σ factors = %d != raw_score %d", i, fsum, c.RawScore)
		}
		sum += c.Contribution
	}
	if sum != b.Score {
		t.Fatalf("Σ contribution = %d != score = %d（验收硬约束破了）", sum, b.Score)
	}
}

// ---------------------------------------------------------------------------
// ① n=8：先截断再分配
// ---------------------------------------------------------------------------

func TestVerifyRootCausesEightCandidatesTruncateBeforeAllocate(t *testing.T) {
	h := newHarness(t)
	h.wireSymptoms(t)
	repo := mechopsdata.New(h.DB)
	now := time.Now()

	anchor := seedVerifyResource(t, h, repo, "VR-SYM-ANCHOR", "GXV1", nil)
	const symptomID = uint64(990001)
	seedVerifyIncident(t, h, repo, &alertmodel.Incident{
		ID: symptomID, Scope: "mechops", ScopeType: "fa", Rule: "mechops_symptom",
		RuleName: "symptom", Severity: "major", Status: alertmodel.StatusOpen,
		Title: "症状：一段路通信中断", DedupeKey: "vr-sym", EventCount: 8,
		FaultFamily: "unreachable", FirstFiredAt: now.Add(-time.Hour),
	}, anchor)

	// 8 台证据设备，各自一条同族告警（同一码，落在 90 天窗口内）。
	for i := 0; i < 8; i++ {
		res := seedVerifyResource(t, h, repo, fmt.Sprintf("VR-EV-%02d", i), "GXV1", nil)
		seedVerifyIncident(t, h, repo, &alertmodel.Incident{
			ID: uint64(990100 + i), Scope: "mechops", ScopeType: "resource",
			Rule: "mechops_server_unreachable", RuleName: "server_unreachable",
			Severity: "major", Status: alertmodel.StatusOpen,
			Title: fmt.Sprintf("证据 %02d", i), DedupeKey: fmt.Sprintf("vr-ev-%02d", i),
			EventCount: 1, FaultFamily: "unreachable",
			FirstFiredAt: now.Add(-time.Duration(i+1) * time.Hour),
			ParentID:     verifyUint64Ptr(symptomID),
		}, res)
	}

	resp := h.do(http.MethodGet,
		fmt.Sprintf("/v1/mechops/diagnosis/root-causes?incident_id=%d", symptomID), nil, super)
	if resp.Status != http.StatusOK {
		t.Fatalf("status = %d, body = %.400s", resp.Status, resp.Body)
	}
	var body rootCauseBody
	resp.JSON(t, &body)

	if body.Axis != "fault_family" {
		t.Fatalf("axis = %q, want fault_family（症状锚点）", body.Axis)
	}
	if body.CandidatesTotal != 8 {
		t.Fatalf("candidates_total = %d, want 8（截断前的总数必须如实报）", body.CandidatesTotal)
	}
	if len(body.Candidates) != 5 {
		t.Fatalf("返回 %d 条, want 5（Top-5）", len(body.Candidates))
	}
	body.assertSumInvariant(t)
	// 拓扑端口未装配 → matched_local（80）。这一条同时钉住"先截断再分配"：
	// 若是先分配再截断，被砍掉的 3 份会凭空消失，Σ 会小于 score。
	if body.RetrievalMode != "matched_local" || body.Score != 80 {
		t.Fatalf("mode/score = %q/%d, want matched_local/80（degraded=%v）",
			body.RetrievalMode, body.Score, body.Degraded)
	}
}

// ---------------------------------------------------------------------------
// ② 三个 mode 由真实数据触发
// ---------------------------------------------------------------------------

func TestVerifyRootCausesMatchedLocalRealPath(t *testing.T) {
	h := newHarness(t)
	repo := mechopsdata.New(h.DB)
	now := time.Now()

	// NodeID=nil：新设备未建模 → 拓扑不可用（与 diagnosis_uc.go:42 同一判据）。
	anchor := seedVerifyResource(t, h, repo, "VR-LOCAL", "GXV2", nil)
	seedVerifyIncident(t, h, repo, &alertmodel.Incident{
		ID: 991001, Scope: "mechops", ScopeType: "resource", Rule: "mechops_server_unreachable",
		RuleName: "server_unreachable", Severity: "major", Status: alertmodel.StatusOpen,
		Title: "锚点失联", DedupeKey: "vr-local", EventCount: 3,
		FaultFamily: "unreachable", FirstFiredAt: now.Add(-30 * time.Minute),
	}, anchor)

	resp := h.do(http.MethodGet, "/v1/mechops/diagnosis/root-causes?incident_id=991001", nil, super)
	if resp.Status != http.StatusOK {
		t.Fatalf("status = %d, body = %.400s", resp.Status, resp.Body)
	}
	var body rootCauseBody
	resp.JSON(t, &body)
	body.assertSumInvariant(t)
	if body.RetrievalMode != "matched_local" {
		t.Fatalf("retrieval_mode = %q, want matched_local（同码历史 + 拓扑不可用）", body.RetrievalMode)
	}
	if body.Score != 80 {
		t.Fatalf("score = %d, want 80", body.Score)
	}
	if body.Candidates[0].ResourceID != anchor.ID {
		t.Fatalf("第 1 条设备 = %d, want 锚点 %d", body.Candidates[0].ResourceID, anchor.ID)
	}
	if body.Candidates[0].Basis != "active_incident" {
		t.Fatalf("basis = %q, want active_incident", body.Candidates[0].Basis)
	}
}

func TestVerifyRootCausesFamilyOnlyRealPath(t *testing.T) {
	h := newHarness(t)
	repo := mechopsdata.New(h.DB)
	now := time.Now()

	anchor := seedVerifyResource(t, h, repo, "VR-FAMILY", "GXV3", nil)
	// 族非空、无同码历史、无活跃（只有这一条自身，会被同码历史数到 → 所以用
	// 一个不会被查的码：先写锚点告警，再把它的 rule 改成模板不存在的码？
	// 不行：那会落到 family_only 没错，但更真实的路径是"模板停用"。
	// 这里用真实路径①：PATCH enabled=false。
	inc := &alertmodel.Incident{
		ID: 992001, Scope: "mechops", ScopeType: "resource", Rule: "mechops_server_unreachable",
		RuleName: "server_unreachable", Severity: "major", Status: alertmodel.StatusResolved,
		Title: "模板停用后的存量告警", DedupeKey: "vr-family", EventCount: 1,
		FaultFamily:  "unreachable",
		FirstFiredAt: now.Add(-20 * 24 * time.Hour),
	}
	seedVerifyIncident(t, h, repo, inc, anchor)
	disableVerifyTemplate(t, h, "server_unreachable")
	// 让"同码历史"落空：把这条告警挪到窗口外（100 天前）。
	if err := h.DB.Exec("UPDATE alert_incidents SET first_fired_at = ?, last_fired_at = ? WHERE id = ?",
		now.Add(-100*24*time.Hour), now.Add(-100*24*time.Hour), inc.ID).Error; err != nil {
		t.Fatalf("age incident: %v", err)
	}

	resp := h.do(http.MethodGet, fmt.Sprintf("/v1/mechops/diagnosis/root-causes?incident_id=%d", inc.ID), nil, super)
	if resp.Status != http.StatusOK {
		t.Fatalf("status = %d, body = %.400s", resp.Status, resp.Body)
	}
	var body rootCauseBody
	resp.JSON(t, &body)
	body.assertSumInvariant(t)
	if body.RetrievalMode != "family_only" {
		t.Fatalf("retrieval_mode = %q, want family_only（模板停用 + 族非空，degraded=%v）",
			body.RetrievalMode, body.Degraded)
	}
	if body.Score != 20 {
		t.Fatalf("score = %d, want 20", body.Score)
	}
	if len(body.Candidates) != 1 {
		t.Fatalf("候选 %d 条, want 1", len(body.Candidates))
	}
	c := body.Candidates[0]
	if c.Basis != "family" {
		t.Fatalf("basis = %q, want family", c.Basis)
	}
	if c.Contribution != 20 {
		t.Fatalf("contribution = %d, want 20（raw_score=0 的兜底候选也必须拿满这一档预算）", c.Contribution)
	}
	if c.FaultFamily != "unreachable" {
		t.Fatalf("族 = %q, want unreachable（这一档的候选必须带族信息）", c.FaultFamily)
	}
	if !strings.Contains(c.Title, "unreachable") {
		t.Fatalf("title = %q, want 含族信息（与 unclassified 的'未归类'必须可区分）", c.Title)
	}
	for _, want := range []string{"no_history", "template_unavailable", "topology_unavailable"} {
		if !contains(body.Degraded, want) {
			t.Fatalf("degraded = %v, want 含 %q", body.Degraded, want)
		}
	}
}

func TestVerifyRootCausesUnclassifiedRealPath(t *testing.T) {
	h := newHarness(t)
	repo := mechopsdata.New(h.DB)
	now := time.Now()

	anchor := seedVerifyResource(t, h, repo, "VR-UNCLS", "GXV4", nil)
	inc := &alertmodel.Incident{
		ID: 993001, Scope: "mechops", ScopeType: "resource", Rule: "mechops_server_unreachable",
		RuleName: "server_unreachable", Severity: "major", Status: alertmodel.StatusResolved,
		Title: "存量行：既没模板也没族", DedupeKey: "vr-uncls", EventCount: 1,
		FaultFamily:  "", // T-18 降级版没有回填
		FirstFiredAt: now.Add(-100 * 24 * time.Hour),
	}
	seedVerifyIncident(t, h, repo, inc, anchor)
	disableVerifyTemplate(t, h, "server_unreachable")

	resp := h.do(http.MethodGet, fmt.Sprintf("/v1/mechops/diagnosis/root-causes?incident_id=%d", inc.ID), nil, super)
	if resp.Status != http.StatusOK {
		t.Fatalf("status = %d, body = %.400s", resp.Status, resp.Body)
	}
	var body rootCauseBody
	resp.JSON(t, &body)
	body.assertSumInvariant(t)

	if body.RetrievalMode != "unclassified" {
		t.Fatalf("retrieval_mode = %q, want unclassified（模板不可用 + 族为空，degraded=%v）",
			body.RetrievalMode, body.Degraded)
	}
	if body.Score != 10 || body.MaxScore != 100 {
		t.Fatalf("score/max_score = %d/%d, want 10/100（未知不许伪装成确定）", body.Score, body.MaxScore)
	}
	if len(body.Candidates) != 1 {
		t.Fatalf("候选 %d 条, want 1", len(body.Candidates))
	}
	c := body.Candidates[0]
	if c.Basis != "incident_only" {
		t.Fatalf("basis = %q, want incident_only", c.Basis)
	}
	if c.Contribution != 10 {
		t.Fatalf("contribution = %d, want 10（全部预算，但仍只有 10%%）", c.Contribution)
	}
	if c.FaultFamily != "" {
		t.Fatalf("族 = %q, want 空串", c.FaultFamily)
	}
	if !strings.Contains(c.Title, "未归类") {
		t.Fatalf("title = %q, want 含'未归类'（视觉可分）", c.Title)
	}
	// 不得主张因果。
	for _, banned := range []string{"原因是", "可能是", "导致", "因为"} {
		if strings.Contains(c.Title, banned) {
			t.Fatalf("title = %q 含因果措辞 %q（自证候选只许陈述事实）", c.Title, banned)
		}
	}
	// evidence 只许是这条告警自身（不得出现历史/拓扑类型出处）。
	for _, e := range c.Evidence {
		switch e.Kind {
		case "fault_history", "topology_neighbour", "active_incident":
			t.Fatalf("自证候选带了历史/拓扑出处 %q", e.Kind)
		}
		if e.IncidentID != inc.ID {
			t.Fatalf("出处 incident = %d, want %d", e.IncidentID, inc.ID)
		}
	}
	if len(body.Degraded) == 0 {
		t.Fatal("degraded 为空：兜底档必须自曝缺什么")
	}
	if !contains(body.Degraded, "family_unclassified") {
		t.Fatalf("degraded = %v, want 含 family_unclassified", body.Degraded)
	}
	if len(c.Evidence) != 1 {
		t.Fatalf("evidence = %d 条, want 1", len(c.Evidence))
	}
}

// ---------------------------------------------------------------------------
// ③ limit 边界
// ---------------------------------------------------------------------------

func TestVerifyRootCausesLimitBoundaries(t *testing.T) {
	h := newHarness(t)
	repo := mechopsdata.New(h.DB)
	now := time.Now()

	anchor := seedVerifyResource(t, h, repo, "VR-LIMIT", "GXV5", nil)
	seedVerifyIncident(t, h, repo, &alertmodel.Incident{
		ID: 994001, Scope: "mechops", ScopeType: "resource", Rule: "mechops_server_unreachable",
		RuleName: "server_unreachable", Severity: "major", Status: alertmodel.StatusOpen,
		Title: "边界用告警", DedupeKey: "vr-limit", EventCount: 1,
		FaultFamily: "unreachable", FirstFiredAt: now.Add(-time.Hour),
	}, anchor)

	// >5 → 400，不是静默截到 5。
	for _, limit := range []string{"6", "10", "99"} {
		resp := h.do(http.MethodGet,
			fmt.Sprintf("/v1/mechops/diagnosis/root-causes?incident_id=994001&limit=%s", limit), nil, super)
		if resp.Status != http.StatusBadRequest {
			t.Fatalf("limit=%s 的 status = %d, want 400（body %.300s）", limit, resp.Status, resp.Body)
		}
	}
	// 缺省 / 0 / 负数 → 5。
	for _, query := range []string{"", "&limit=0", "&limit=-3"} {
		resp := h.do(http.MethodGet,
			"/v1/mechops/diagnosis/root-causes?incident_id=994001"+query, nil, super)
		if resp.Status != http.StatusOK {
			t.Fatalf("query %q 的 status = %d, want 200（body %.300s）", query, resp.Status, resp.Body)
		}
		var body rootCauseBody
		resp.JSON(t, &body)
		body.assertSumInvariant(t)
		if body.Score != 80 {
			t.Fatalf("query %q 的 score = %d, want 80", query, body.Score)
		}
	}
	// incident_id 缺失 → 400。
	if resp := h.do(http.MethodGet, "/v1/mechops/diagnosis/root-causes", nil, super); resp.Status != http.StatusBadRequest {
		t.Fatalf("缺 incident_id 的 status = %d, want 400", resp.Status)
	}
}

// ---------------------------------------------------------------------------
// ④ 影响面 250 台：Truncated / Total 的真实语义
// ---------------------------------------------------------------------------

func TestVerifyImpactTotalSemanticsOverPageSize(t *testing.T) {
	h := newHarness(t)
	repo := mechopsdata.New(h.DB)
	const section = "GX250"
	const n = 250
	for i := 0; i < n; i++ {
		seedVerifyResource(t, h, repo, fmt.Sprintf("VR-PAGE-%03d", i), section, nil)
	}

	resp := h.do(http.MethodGet, "/v1/mechops/diagnosis/impact?section_code="+section, nil, super)
	if resp.Status != http.StatusOK {
		t.Fatalf("status = %d, body = %.400s", resp.Status, resp.Body)
	}
	var body struct {
		AffectedResources []struct {
			ID uint64 `json:"id"`
		} `json:"affected_resources"`
		Summary map[string]int `json:"summary"`
		Total   int            `json:"total"`
		Trunc   bool           `json:"truncated"`
	}
	resp.JSON(t, &body)

	if len(body.AffectedResources) != 200 {
		t.Fatalf("明细 %d 行, want 200（PageSize 固定 200）", len(body.AffectedResources))
	}
	if !body.Trunc {
		t.Fatal("truncated = false：库里 250 台只返回 200 行，必须如实披露")
	}
	if body.Summary["switch"] != 200 {
		t.Fatalf("summary = %v, want switch:200（摘要与明细同源，都是这 200 行）", body.Summary)
	}
	// 设计 §7.2 的定义：Total 是"过滤后的受影响资源**总数**（不是本页条数）"，
	// 判据是能区分"只有 12 台"与"有 1200 台，只给了前 200 台"。按此定义这里
	// 必须是 250。实现给的是 len(AffectedResources)=200（enrichImpact 第 225 行），
	// 于是"影响 200 台"是一句低报，且 truncated=true 与 total=200 互相矛盾
	// （都截断了，为什么总数正好是页大小？）。
	if body.Total != n {
		t.Fatalf("total = %d, want %d（设计 §7.2：Total 是存在的台数，不是本页条数；"+
			"现在 total == len(affected_resources) == 200，前端会显示'影响 200 台'而实际 250 台）",
			body.Total, n)
	}
}

// ---------------------------------------------------------------------------
// ⑤ 13 个种子模板的反向覆盖（以数据库为准）
// ---------------------------------------------------------------------------

func TestVerifySeedTemplatesFaultCodeCoverage(t *testing.T) {
	h := newHarness(t)

	var codes []string
	if err := h.DB.Table("mechops_rule_templates").
		Where("delete_marker = 0").Pluck("template_code", &codes).Error; err != nil {
		t.Fatalf("query templates: %v", err)
	}
	// 自己数一遍：种子表里有几条，就对几条做断言。
	// r25 新增 collect_pool_saturated（FR-204，共 15 条）；断言跟随种子表。
	if len(codes) != 15 {
		t.Fatalf("种子模板 %d 条, want 15（%v）", len(codes), codes)
	}
	asserted := 0
	for _, code := range codes {
		got, ok := bizmechops.FaultCodeOfRule("mechops_" + code)
		if !ok || got == "" {
			t.Fatalf("模板 %q 解析不出非空 fault_code", code)
		}
		if got != code {
			t.Fatalf("模板 %q 解析成 %q", code, got)
		}
		if bizmechops.FaultFamilyOfTemplate(got) == "" {
			t.Fatalf("模板 %q 的族为空", code)
		}
		asserted++
	}
	if asserted != 15 {
		t.Fatalf("只断言了 %d 条, want 15", asserted)
	}
}

// ---------------------------------------------------------------------------
// ⑥ 影响面 active_incidents 与根因候选出处同源
// ---------------------------------------------------------------------------

func TestVerifyActiveIncidentsSharedBetweenImpactAndRootCause(t *testing.T) {
	h := newHarness(t)
	repo := mechopsdata.New(h.DB)
	now := time.Now()
	const section = "GXSHARE"

	a := seedVerifyResource(t, h, repo, "VR-SHARE-A", section, nil)
	b := seedVerifyResource(t, h, repo, "VR-SHARE-B", section, nil)
	seedVerifyIncident(t, h, repo, &alertmodel.Incident{
		ID: 995001, Scope: "mechops", ScopeType: "resource", Rule: "mechops_server_unreachable",
		RuleName: "server_unreachable", Severity: "major", Status: alertmodel.StatusOpen,
		Title: "B 失联", DedupeKey: "vr-share", EventCount: 1,
		FaultFamily: "unreachable", FirstFiredAt: now.Add(-time.Hour),
	}, b)

	// 影响面看到的活跃告警。
	resp := h.do(http.MethodGet, "/v1/mechops/diagnosis/impact?section_code="+section, nil, super)
	if resp.Status != http.StatusOK {
		t.Fatalf("impact status = %d, body = %.300s", resp.Status, resp.Body)
	}
	var impact struct {
		AffectedResources []struct {
			ID uint64 `json:"id"`
		} `json:"affected_resources"`
		ActiveIncidents []struct {
			ID         uint64 `json:"id"`
			ResourceID uint64 `json:"resource_id"`
			FaultCode  string `json:"fault_code"`
		} `json:"active_incidents"`
		ActiveTruncated bool `json:"active_truncated"`
	}
	resp.JSON(t, &impact)
	if len(impact.AffectedResources) != 2 {
		t.Fatalf("affected = %d, want 2（A、B）", len(impact.AffectedResources))
	}
	if len(impact.ActiveIncidents) != 1 || impact.ActiveIncidents[0].ID != 995001 {
		t.Fatalf("active_incidents = %+v, want [995001]", impact.ActiveIncidents)
	}
	if impact.ActiveIncidents[0].FaultCode != "server_unreachable" {
		t.Fatalf("fault_code = %q, want server_unreachable（归一后的码）",
			impact.ActiveIncidents[0].FaultCode)
	}

	// 根因视图对同一条告警给出的出处必须指向同一个 incident_id（同一份谓词集）。
	resp = h.do(http.MethodGet, "/v1/mechops/diagnosis/root-causes?incident_id=995001", nil, super)
	if resp.Status != http.StatusOK {
		t.Fatalf("root-causes status = %d, body = %.300s", resp.Status, resp.Body)
	}
	var body rootCauseBody
	resp.JSON(t, &body)
	body.assertSumInvariant(t)
	found := false
	for _, c := range body.Candidates {
		if c.ResourceID != b.ID {
			continue
		}
		for _, e := range c.Evidence {
			if e.IncidentID == 995001 {
				found = true
			}
		}
	}
	if !found {
		t.Fatalf("根因候选里没有指向 995001 的出处：%+v（两处消费了不同的谓词集）", body.Candidates)
	}
	_ = a
}

// TestVerifyAlertListResourceFilter 是 ResourceID 谓词的**HTTP 层**验证：
// 传了只返回该设备，不传与改动前一致（行集合只增不减）。
func TestVerifyAlertListResourceFilter(t *testing.T) {
	h := newHarness(t)
	repo := mechopsdata.New(h.DB)
	now := time.Now()
	const section = "GXALERT"

	a := seedVerifyResource(t, h, repo, "VR-ALERT-A", section, nil)
	b := seedVerifyResource(t, h, repo, "VR-ALERT-B", section, nil)
	for i := 0; i < 2; i++ {
		seedVerifyIncident(t, h, repo, &alertmodel.Incident{
			ID: uint64(996010 + i), Scope: "mechops", ScopeType: "resource",
			Rule: "mechops_server_unreachable", RuleName: "server_unreachable",
			Severity: "major", Status: alertmodel.StatusOpen,
			Title: fmt.Sprintf("A-%d", i), DedupeKey: fmt.Sprintf("vr-alert-a-%d", i),
			EventCount: 1, FaultFamily: "unreachable", FirstFiredAt: now.Add(-time.Hour),
		}, a)
	}
	seedVerifyIncident(t, h, repo, &alertmodel.Incident{
		ID: 996020, Scope: "mechops", ScopeType: "resource", Rule: "mechops_server_unreachable",
		RuleName: "server_unreachable", Severity: "major", Status: alertmodel.StatusOpen,
		Title: "B-0", DedupeKey: "vr-alert-b-0", EventCount: 1,
		FaultFamily: "unreachable", FirstFiredAt: now.Add(-2 * time.Hour),
	}, b)

	type alertBody struct {
		Items []struct {
			ID uint64 `json:"id"`
		} `json:"items"`
		Total int64 `json:"total"`
	}
	read := func(query string) alertBody {
		t.Helper()
		resp := h.do(http.MethodGet, "/v1/mechops/alerts?page_size=100"+query, nil, super)
		if resp.Status != http.StatusOK {
			t.Fatalf("alerts%s status = %d, body = %.300s", query, resp.Status, resp.Body)
		}
		var body alertBody
		resp.JSON(t, &body)
		return body
	}

	all := read("")
	filtered := read(fmt.Sprintf("&resource_id=%d", a.ID))
	if filtered.Total != 2 || len(filtered.Items) != 2 {
		t.Fatalf("resource_id=%d 的 total/items = %d/%d, want 2/2", a.ID, filtered.Total, len(filtered.Items))
	}
	for _, it := range filtered.Items {
		if it.ID != 996010 && it.ID != 996011 {
			t.Fatalf("resource_id=%d 的列表里出现了 %d（别的设备的行）", a.ID, it.ID)
		}
	}
	// 不传 → 至少包含这批（不是被新谓词意外收窄）。
	seen := map[uint64]bool{}
	for _, it := range all.Items {
		seen[it.ID] = true
	}
	for _, want := range []uint64{996010, 996011, 996020} {
		if !seen[want] {
			t.Fatalf("不传 resource_id 时看不到 %d：新谓词把默认行为收窄了", want)
		}
	}
	if all.Total <= filtered.Total {
		t.Fatalf("不传 total=%d 不大于传 total=%d：谓词没生效", all.Total, filtered.Total)
	}
}
