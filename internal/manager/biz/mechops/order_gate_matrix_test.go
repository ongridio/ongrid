package mechops

// ---------------------------------------------------------------------------
// T-29 T05 验收：关单三门前禁的完整矩阵（处置措施 × 标注 × 复盘 × 分级）
//
// 三列的组合（2×2）+ 两个分级（P3 / P1）共 8 格。每一格断言三件事：
//
//	① 放行还是拦；
//	② 拦下来的**主错误码**（= blockers[0]，前端只按它选弹窗）；
//	③ blockers 的**全集与顺序**（resolution → label → review）。
//
// 为什么值得单独一张矩阵：三条门禁的顺序是本任务唯一"改一行就改变用户体验"的
// 地方。缺处置措施却先报标注，会让用户补完标注、提交、再被告诉"还要写处置
// 措施"——来回两趟。矩阵表把顺序钉成可读的断言，而不是散在四个用例的注释里。
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"testing"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

func TestCloseGateMatrix(t *testing.T) {
	cases := []struct {
		name         string
		level        string
		resolution   string
		labeled      bool
		review       string
		wantPass     bool
		wantPrimary  string
		wantBlockers []string
		wantSentinel error
		why          string
	}{
		{
			name: "P3 三样全缺", level: mechops.LevelP3,
			resolution: "", labeled: false, review: "{}",
			wantPrimary:  CloseBlockerResolution,
			wantBlockers: []string{CloseBlockerResolution, CloseBlockerLabel},
			wantSentinel: ErrResolutionRequired,
			why:          "P3 不要求复盘，所以只有两道全量门禁",
		},
		{
			name: "P3 缺标注", level: mechops.LevelP3,
			resolution: "已更换电源模块", labeled: false, review: "{}",
			wantPrimary:  CloseBlockerLabel,
			wantBlockers: []string{CloseBlockerLabel},
			wantSentinel: ErrLabelRequired,
			why:          "处置措施补齐后报标注（T-21 的码与语义不变）",
		},
		{
			name: "P3 缺处置措施（已标注）", level: mechops.LevelP3,
			resolution: "   ", labeled: true, review: "{}",
			wantPrimary:  CloseBlockerResolution,
			wantBlockers: []string{CloseBlockerResolution},
			wantSentinel: ErrResolutionRequired,
			why:          "全空白等于没填，且 resolution 排在 label 之前",
		},
		{
			name: "P3 全部满足", level: mechops.LevelP3,
			resolution: "已复位", labeled: true, review: "{}",
			wantPass: true,
			why:      "P3 不需要复盘",
		},
		{
			name: "P1 三样全缺", level: mechops.LevelP1,
			resolution: "", labeled: false, review: "{}",
			wantPrimary:  CloseBlockerResolution,
			wantBlockers: []string{CloseBlockerResolution, CloseBlockerLabel, CloseBlockerReview},
			wantSentinel: ErrResolutionRequired,
			why:          "三道一起报，但 code 只报第一个（全量组内部按依赖成本排）",
		},
		{
			name: "P1 缺标注与复盘", level: mechops.LevelP1,
			resolution: "已更换交换机", labeled: false, review: "{}",
			wantPrimary:  CloseBlockerLabel,
			wantBlockers: []string{CloseBlockerLabel, CloseBlockerReview},
			wantSentinel: ErrLabelRequired,
			why:          "全量条件（标注）排在分级条件（复盘）之前：P1/P2 用户不必来回两趟",
		},
		{
			name: "P1 只缺复盘", level: mechops.LevelP1,
			resolution: "已更换交换机", labeled: true, review: "{}",
			wantPrimary:  CloseBlockerReview,
			wantBlockers: []string{CloseBlockerReview},
			wantSentinel: errs.ErrConflict,
			why:          "复盘缺口不细分，仍是 mechops.conflict（既有测试与前端都按它走）",
		},
		{
			name: "P1 全部满足", level: mechops.LevelP1,
			resolution: "已更换交换机", labeled: true, review: `{"root_cause_class":"power"}`,
			wantPass: true,
			why:      "复盘已提交 → 放行",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newDedupeHarness(t)
			inc := h.incident(9001, 12, "unreachable", "dom-a")
			ctx := context.Background()
			order := h.gateOrder(1, &inc.ID, tc.level, tc.resolution, tc.review)
			if tc.labeled {
				if _, err := h.svc.PutAlertLabel(ctx, superScope(), inc.ID, validAnswer()); err != nil {
					t.Fatalf("PutAlertLabel: %v", err)
				}
			}

			err := h.svc.checkCloseGates(ctx, order)
			if tc.wantPass {
				if err != nil {
					t.Fatalf("应当放行，却报了 %v（%s）", err, tc.why)
				}
				return
			}
			if err == nil {
				t.Fatalf("应当拦下（%s），却放行了", tc.why)
			}
			if !errors.Is(err, tc.wantSentinel) {
				t.Fatalf("err = %v, want %v（%s）", err, tc.wantSentinel, tc.why)
			}
			var gateErr *CloseGateError
			if !errors.As(err, &gateErr) {
				t.Fatalf("err = %T, want *CloseGateError（409 的 details 靠它）", err)
			}
			if gateErr.Primary != tc.wantPrimary {
				t.Fatalf("primary = %q, want %q", gateErr.Primary, tc.wantPrimary)
			}
			if len(gateErr.Blockers) != len(tc.wantBlockers) {
				t.Fatalf("blockers = %v, want %v", gateErr.Blockers, tc.wantBlockers)
			}
			for i := range tc.wantBlockers {
				if gateErr.Blockers[i] != tc.wantBlockers[i] {
					t.Fatalf("blockers = %v, want %v（顺序即报错优先级）", gateErr.Blockers, tc.wantBlockers)
				}
			}
			// 只有 resolution / label 有自己的码；复盘缺口落在 mechops.conflict。
			if tc.wantPrimary != CloseBlockerResolution && errors.Is(err, ErrResolutionRequired) {
				t.Fatalf("err = %v：只有 resolution_missing 该命中 ErrResolutionRequired", err)
			}
			if tc.wantPrimary != CloseBlockerLabel && errors.Is(err, ErrLabelRequired) {
				t.Fatalf("err = %v：只有 label_missing 该命中 ErrLabelRequired", err)
			}
			// 三条都是 409：忘记在 mapError 里单列时必须退化成 conflict，而不是 500。
			if !errors.Is(err, errs.ErrConflict) {
				t.Fatalf("err = %v，必须同时 wrap errs.ErrConflict", err)
			}
		})
	}
}
