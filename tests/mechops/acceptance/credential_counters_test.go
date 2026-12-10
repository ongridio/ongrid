package acceptance

// SRS 8.1 #9 / #11 — 凭据分级下发（首次 Configure）与失败负例的计数器口径.
//
// 能测的那半：`IncCredentialWriteCall/Targets/Applied/Failed` 四个计数器 + 响应
// 体的 `applied` / `failed_targets` + 落到 `write_mechops_secrets` 的密文形态。
//
// 测不了的那半（保持「未验证」）：SRS 要求的 **250 目标**规模与「`secrets` 落库
// =250 且密文」需要真实 secret vault 写入链路（`storage.secretUC` 只在
// `cmd/ongrid` 装配，测试进程拿不到），所以这里用夹具规模（SectionAB 的
// N 台资源）跑同一套口径，不凑 250。
//
// #10（轮换 / `phase=rotation`）单独说明：mechops 里**没有任何轮换入口**，
// `IncCredentialWriteCall` 的唯一调用点是 `collect_uc.go:332` 的 `"configure"`。
// 详见 TestSRS81_10_RotationNote。

import (
	"net/http"
	"strings"
	"testing"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"

	"github.com/ongridio/ongrid/tests/mechops/fixtures"
)

// credentialRecorder captures the R-13 counters while keeping the D-1 overrun
// recorder intact (embedding promotes the rest of MetricWriterPort).
type credentialRecorder struct {
	recordingMetricWriter
	writeCalls   []string
	targets      int
	appliedCalls int
	applied      int
	failed       int
}

func (w *credentialRecorder) IncCredentialWriteCall(phase string) {
	w.writeCalls = append(w.writeCalls, phase)
}
func (w *credentialRecorder) IncCredentialTargets(n int) { w.targets += n }
func (w *credentialRecorder) IncCredentialApplied(n int) {
	w.appliedCalls++
	w.applied += n
}
func (w *credentialRecorder) IncCredentialFailed() { w.failed++ }

// TestSRS81_09_11_CredentialStagingCounters is SRS 8.1 #9 (首次 Configure) and
// #11 (失败注入负例) at the counter-口径 level.
func TestSRS81_09_11_CredentialStagingCounters(t *testing.T) {
	h := newHarnessWith(t, fixtures.SectionABOptions())
	edgeID := h.DS.EdgeID
	h.Edges.SetHostBound(edgeID, true)

	// 该 Edge 上「绑定了资源」的目标才有凭据槽。
	var targetResources []uint64
	for _, tg := range h.DS.CollectTargets {
		if tg.EdgeID == edgeID && tg.ResourceID != nil {
			targetResources = append(targetResources, *tg.ResourceID)
		}
	}
	if len(targetResources) < 3 {
		t.Fatalf("夹具只给该 Edge 绑了 %d 台资源，want ≥3（负例需要至少 1 台失败）",
			len(targetResources))
	}
	const badRef, okRef = "fx-cred-bad", "fx-cred-ok"
	// 最后一台用坏 ref，其余用能解开的 ref。
	for i, id := range targetResources {
		ref := okRef
		if i == len(targetResources)-1 {
			ref = badRef
		}
		if err := h.DB.Model(&mechops.Resource{}).Where("id = ?", id).
			Update("credential_ref", ref).Error; err != nil {
			t.Fatalf("set credential_ref: %v", err)
		}
	}
	badID := targetResources[len(targetResources)-1]
	var badCode string
	if err := h.DB.Raw(`SELECT resource_code FROM mechops_resources WHERE id = ?`, badID).
		Scan(&badCode).Error; err != nil || badCode == "" {
		t.Fatalf("read failing resource_code: %v", err)
	}

	h.Domain.SetCredentialPort(&partialCredential{failRef: badRef})
	rec := &credentialRecorder{}
	h.Domain.SetMetricWriter(rec)

	wantTargets := len(targetResources)
	wantApplied := wantTargets - 1 // 1 台解不开

	// ---- #9：首次 Configure ----
	got := h.do(http.MethodPost, "/v1/mechops/collect/dispatch",
		map[string]any{"edge_id": edgeID}, super)
	if got.Status != http.StatusOK {
		t.Fatalf("dispatch: status = %d (body %.300s)", got.Status, got.Body)
	}
	var body struct {
		Dispatched    int      `json:"dispatched"`
		Applied       int      `json:"applied"`
		FailedTargets []string `json:"failed_targets"`
	}
	got.JSON(t, &body)

	// ① phase=configure 的 write 计数 ==1，targets == 携带凭据的目标数
	if len(rec.writeCalls) != 1 {
		t.Fatalf("IncCredentialWriteCall 调用 %d 次 %v，want 恰好 1 次（一次 Configure 只下发一次 secrets）",
			len(rec.writeCalls), rec.writeCalls)
	}
	if rec.writeCalls[0] != "configure" {
		t.Fatalf("phase = %q, want \"configure\"（首次下发不得记成 rotation）", rec.writeCalls[0])
	}
	if rec.targets != wantTargets {
		t.Errorf("credential_targets = %d, want %d（= 携带 credential_ref 的目标数）",
			rec.targets, wantTargets)
	}
	if rec.applied != wantApplied {
		t.Errorf("credential_applied = %d, want %d（解不开的那 1 个不算 accepted）",
			rec.applied, wantApplied)
	}
	// SRS #9 的 "apply 计数器 =1" 是**调用次数**口径（一次 Configure 只上报一次
	// report_plugin_config_applied），槽位数量走 applied 的值。
	if rec.appliedCalls != 1 {
		t.Errorf("IncCredentialApplied 调用 %d 次，want 1（apply 计数器 =1）", rec.appliedCalls)
	}
	if rec.failed != 1 {
		t.Errorf("credential_failed = %d, want 1（一个 vault 解析失败）", rec.failed)
	}

	// ② 响应体的 applied / failed_targets 与计数器一致
	if body.Applied != wantApplied {
		t.Errorf("响应 applied = %d, want %d", body.Applied, wantApplied)
	}
	if len(body.FailedTargets) != 1 || body.FailedTargets[0] != badCode {
		t.Errorf("响应 failed_targets = %v, want [%q]", body.FailedTargets, badCode)
	}
	// ③ 一个目标失败不得阻断 spec 下发（SRS #11「不自动重试放大」，也不放弃整批）
	if h.EdgeConfig.Count() != 1 {
		t.Fatalf("spec 下发次数 = %d, want 1（凭据失败不得阻断配置下发）", h.EdgeConfig.Count())
	}

	// ④ 落到 Edge 的必须是密文，且键是 "<resource_code>/<slot>"
	staged := h.EdgeConfig.StagedCalls()
	if len(staged) != 1 {
		t.Fatalf("StageCredentials 调用 %d 次，want 1（不自动重试）", len(staged))
	}
	if len(staged[0].Secrets) != wantApplied {
		t.Fatalf("下发凭据槽 = %d 个，want %d", len(staged[0].Secrets), wantApplied)
	}
	for key, value := range staged[0].Secrets {
		if !strings.Contains(key, "/") {
			t.Errorf("凭据槽键 = %q，want \"<resource_code>/<slot>\"", key)
		}
		if !strings.HasPrefix(value, "v1:sealed-") {
			t.Errorf("凭据 %q 的值不是密文：%q（明文不得出 Manager）", key, value)
		}
		if strings.Contains(value, okRef) && !strings.HasPrefix(value, "v1:sealed-") {
			t.Errorf("凭据 %q 的值原样带出了 ref", key)
		}
	}
	// ⑤ 响应体不得回显密文或明文
	if raw := string(got.Body); strings.Contains(raw, "v1:sealed") || strings.Contains(raw, okRef) {
		t.Errorf("dispatch 响应体泄露了凭据材料：%.300s", raw)
	}

	// ---- #11：第二次下发不得删除上一份 generation 的凭据槽 ----
	before := len(staged)
	second := h.do(http.MethodPost, "/v1/mechops/collect/dispatch",
		map[string]any{"edge_id": edgeID}, super)
	if second.Status != http.StatusOK {
		t.Fatalf("second dispatch: status = %d", second.Status)
	}
	staged = h.EdgeConfig.StagedCalls()
	if len(staged) != before+1 {
		t.Fatalf("两次下发共 %d 次 StageCredentials，want %d（每次 dispatch 一次，不重试放大）",
			len(staged), before+1)
	}
	if len(staged[len(staged)-1].Secrets) != wantApplied {
		t.Fatalf("第二次下发凭据槽 = %d 个，want %d（上一份 generation 的槽不得被清空）",
			len(staged[len(staged)-1].Secrets), wantApplied)
	}
	if staged[0].Generation == staged[len(staged)-1].Generation {
		t.Errorf("两次下发 generation 相同（%d），want 递增", staged[0].Generation)
	}
}

// TestSRS81_10_RotationNote records why #10 cannot be asserted yet: there is no
// rotation entry point in the mechops domain at all.
func TestSRS81_10_RotationNote(t *testing.T) {
	t.Log("未实现：`phase=rotation` 从未被使用 —— `IncCredentialWriteCall` 的唯一调用点是 " +
		"`collect_uc.go:332` 的 \"configure\"，mechops 域内没有轮换入口/" +
		"`ONGRID_MECHOPS_*_ROTATION*` 配置项，因此 SRS #10 的「5 批 × ≤50、write=5 + apply=5 " +
		"= 10 次往返、phase=rotation 独立计数」没有触发面。`credentialBatch=50` 存在但只用于" +
		"分页读资源，不切分 RPC（一次 dispatch 只发一次 StageCredentials）。" +
		"另：#9 的「250 目标 + secrets 落库 =250」需要真实 secret vault（storage.secretUC 只在 " +
		"cmd/ongrid 装配），测试进程不可达。")
}
