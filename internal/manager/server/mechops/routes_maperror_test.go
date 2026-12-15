package mechops

import (
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"testing"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// TestMapErrorTable pins the HLD 6.5 / SRS 5.3 error table.
//
// The "the domain collapses every failure onto ten codes" claim used to rest on
// reading routes.go by hand. This test is the executable version of that table:
// one row per mapping, both the bare sentinel and the wrapped form the biz layer
// actually returns (`fmt.Errorf("%w: slug", sentinel)`), so a reordering of the
// switch or a dropped sentinel fails here instead of shipping a wrong status.
func TestMapErrorTable(t *testing.T) {
	cases := []struct {
		name       string
		err        error
		wantStatus int
		wantCode   string
	}{
		// No error is not a failure: the handler writes 200 with no code.
		{"nil", nil, http.StatusOK, ""},

		{"unauthorized", errs.ErrUnauthorized, http.StatusUnauthorized, "mechops.unauthenticated"},
		{"forbidden", errs.ErrForbidden, http.StatusForbidden, "mechops.forbidden"},
		{"tenant mismatch", errs.ErrTenantMismatch, http.StatusForbidden, "mechops.forbidden"},
		{"not found", errs.ErrNotFound, http.StatusNotFound, "mechops.not_found"},
		{"conflict", errs.ErrConflict, http.StatusConflict, "mechops.conflict"},
		{"invalid argument", errs.ErrInvalid, http.StatusBadRequest, "mechops.invalid_argument"},
		{"too many attempts", errs.ErrTooManyAttempts, http.StatusTooManyRequests, "mechops.rate_limited"},
		{"budget exceeded", errs.ErrBudgetExceeded, http.StatusTooManyRequests, "mechops.rate_limited"},
		{"edge offline", errs.ErrEdgeOffline, http.StatusServiceUnavailable, "mechops.dependency_unavailable"},
		{"not wired yet", errs.ErrNotWiredYet, http.StatusNotImplemented, "mechops.not_wired"},
		{"stale version", biz.ErrStaleVersion, http.StatusConflict, "mechops.stale_version"},
		// S0 / FR-101: two 409s that must not collapse onto mechops.conflict,
		// because the client branches on them ("register a contract" vs
		// "pick another version").
		{"no contract", biz.ErrNoContract, http.StatusConflict, "mechops.no_contract"},
		{"contract conflict", biz.ErrContractConflict, http.StatusConflict, "mechops.contract_conflict"},
		// T-21：标注门禁。它与 mechops.conflict 同为 409，但**必须是不同的码** ——
		// 客户端要据此弹出关单三问，而 conflict 同时承载"非法流转""终态"
		// "P1/P2 需复盘"三种含义。
		{"label required", biz.ErrLabelRequired, http.StatusConflict, "mechops.label_required"},
		// T-29：判重（同 FA 同族已有在途单）与关单缺处置措施。两者也都是 409，
		// 但客户端分支完全不同：前者弹"已有单 #345 正在处理，仍然新建？"（可
		// force），后者弹"请填写处置措施"。collapsing 到 conflict 会让两个弹窗
		// 都失去触发条件。
		{"order duplicate", biz.ErrOrderDuplicate, http.StatusConflict, "mechops.order_duplicate"},
		{"resolution required", biz.ErrResolutionRequired, http.StatusConflict, "mechops.resolution_required"},
		{"unknown", errors.New("connection reset by peer"), http.StatusInternalServerError, "mechops.internal"},

		// Wrapped forms: this is how biz/mechops surfaces every one of the
		// sentinels above (fmtErrorf / fmt.Errorf with %w).
		{"wrapped forbidden", fmt.Errorf("%w: mechops.forbidden", errs.ErrForbidden), http.StatusForbidden, "mechops.forbidden"},
		{"wrapped invalid", fmt.Errorf("%w: resource_code and name are required", errs.ErrInvalid), http.StatusBadRequest, "mechops.invalid_argument"},
		{"wrapped edge offline", fmt.Errorf("%w: edge 3 unreachable", errs.ErrEdgeOffline), http.StatusServiceUnavailable, "mechops.dependency_unavailable"},
		{"wrapped not wired", fmt.Errorf("%w: mechops.not_wired", errs.ErrNotWiredYet), http.StatusNotImplemented, "mechops.not_wired"},
		{"wrapped stale version", fmt.Errorf("update resource: %w", biz.ErrStaleVersion), http.StatusConflict, "mechops.stale_version"},
		// The shape biz actually returns: both %w (the conflict status) and the
		// slug sentinel must survive the wrap for mapError to see them.
		{"wrapped no contract", fmt.Errorf("%w: %w: no active data contract", errs.ErrConflict, biz.ErrNoContract), http.StatusConflict, "mechops.no_contract"},
		{"wrapped contract conflict", fmt.Errorf("%w: %w: duplicate tuple", errs.ErrConflict, biz.ErrContractConflict), http.StatusConflict, "mechops.contract_conflict"},
		// T-21 的**真实形状**：biz 的 labelRequiredError 同时 wrap 了
		// errs.ErrConflict（给状态码）与 ErrLabelRequired（给可区分的错误码）。
		// 这一行是 mapError 分支顺序的回归：把 ErrLabelRequired 的 case 排到
		// errs.ErrConflict 之后，这里就会得到 mechops.conflict。
		{"wrapped label required", fmt.Errorf("%w: %w: work order 88 requires an alert label", errs.ErrConflict, biz.ErrLabelRequired), http.StatusConflict, "mechops.label_required"},
		// T-29 的**真实形状**：两个自定义 409 载体（不是 fmt.Errorf）。它们的
		// Is 方法同时命中自己的哨兵与 errs.ErrConflict —— 与 labelRequiredError
		// 的双 %w 是同一个坑，所以这里必须用真实类型跑一遍，而不是只测裸哨兵。
		{"order duplicate carrier", &biz.OrderConflictError{
			Key:          biz.OrderDedupeKey{FaID: 12, FaultFamily: "unreachable"},
			Existing:     &mechops.WorkOrder{ID: 345, Status: mechops.OrderProcessing},
			RelatedCount: 2,
		}, http.StatusConflict, "mechops.order_duplicate"},
		{"close gate resolution primary", &biz.CloseGateError{
			OrderID: 88, IncidentID: 9001, Primary: biz.CloseBlockerResolution,
			Blockers: []string{biz.CloseBlockerResolution, biz.CloseBlockerLabel},
		}, http.StatusConflict, "mechops.resolution_required"},
		// 同一个载体、不同 primary → 落到 T-21 既有的 label_required。
		// 这一行钉住"门禁一次收集、code 只报第一个"的对外契约。
		{"close gate label primary", &biz.CloseGateError{
			OrderID: 88, IncidentID: 9001, Primary: biz.CloseBlockerLabel,
			Blockers: []string{biz.CloseBlockerLabel},
		}, http.StatusConflict, "mechops.label_required"},
		// 未知 primary（第三道记录类门禁将来新增、但 Error() 忘了补 case）→
		// 不细分，仍是 mechops.conflict。复盘档 `review_missing` 已按说明书
		// FR-405 摘除，这条 default 分支因此只作兜底：宁可退化成 conflict，
		// 也不要漏成 500。
		{"close gate unknown primary", &biz.CloseGateError{
			OrderID: 88, IncidentID: 9001, Primary: "future_blocker",
			Blockers: []string{"future_blocker"},
		}, http.StatusConflict, "mechops.conflict"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, code := mapError(tc.err)
			if status != tc.wantStatus {
				t.Fatalf("status = %d, want %d (code %q)", status, tc.wantStatus, code)
			}
			if code != tc.wantCode {
				t.Fatalf("code = %q, want %q", code, tc.wantCode)
			}
		})
	}
}

// TestMapErrorDistinctCodes freezes the count: the union of every branch's
// output must be exactly these fifteen literals. Adding a sixteenth code, or
// letting two sentinels drift onto the same code by accident, has to be a
// deliberate change to this list.
//
// The two S0 codes were added here (not only in the companion
// s0_maperror_codes_test.go) because this is the test whose docstring claims to
// enumerate the table: without them it silently stopped covering the two
// FR-101 branches (QA S0-R2). mechops.label_required is the thirteenth (T-21);
// mechops.order_duplicate / mechops.resolution_required are the fourteenth and
// fifteenth (T-29).
func TestMapErrorDistinctCodes(t *testing.T) {
	want := []string{
		"mechops.unauthenticated",
		"mechops.forbidden",
		"mechops.not_found",
		"mechops.conflict",
		"mechops.no_contract",
		"mechops.contract_conflict",
		"mechops.label_required",
		"mechops.order_duplicate",
		"mechops.resolution_required",
		"mechops.invalid_argument",
		"mechops.rate_limited",
		"mechops.dependency_unavailable",
		"mechops.not_wired",
		"mechops.stale_version",
		"mechops.internal",
	}

	// Every sentinel that can reach mapError, including the wrapped shapes.
	inputs := []error{
		nil,
		errs.ErrUnauthorized, errs.ErrForbidden, errs.ErrTenantMismatch,
		errs.ErrNotFound, errs.ErrConflict, errs.ErrInvalid,
		errs.ErrTooManyAttempts, errs.ErrBudgetExceeded,
		errs.ErrEdgeOffline, errs.ErrNotWiredYet, biz.ErrStaleVersion,
		biz.ErrNoContract, biz.ErrContractConflict, biz.ErrLabelRequired,
		biz.ErrOrderDuplicate, biz.ErrResolutionRequired,
		errors.New("boom"),
	}
	seen := map[string]struct{}{}
	for _, err := range inputs {
		_, code := mapError(err)
		if code == "" {
			continue // the nil/no-error branch carries no code
		}
		seen[code] = struct{}{}
	}

	got := make([]string, 0, len(seen))
	for code := range seen {
		got = append(got, code)
	}
	sort.Strings(got)
	sortedWant := append([]string(nil), want...)
	sort.Strings(sortedWant)

	if len(got) != 15 {
		t.Fatalf("distinct codes = %d (%v), want 15", len(got), got)
	}
	if strings.Join(got, ",") != strings.Join(sortedWant, ",") {
		t.Fatalf("codes = %v\nwant %v", got, sortedWant)
	}
}

// TestMapErrorRetiredCodesAreGone is the negative half: the design documents
// retired the old spellings, and a client that still branches on them must fail
// loudly here rather than silently in production.
func TestMapErrorRetiredCodesAreGone(t *testing.T) {
	retired := []string{
		"mechops.edge_offline",       // renamed to mechops.dependency_unavailable (HLD 6.5 / SRS 5.3)
		"mechops.target_unreachable", // never part of the 10-code table
		"mechops.not-wired",          // hyphen spelling retired in favour of not_wired
		"mechops.no-contract",        // S0 code is snake_case like the rest
	}

	inputs := []error{
		nil,
		errs.ErrUnauthorized, errs.ErrForbidden, errs.ErrTenantMismatch,
		errs.ErrNotFound, errs.ErrConflict, errs.ErrInvalid,
		errs.ErrTooManyAttempts, errs.ErrBudgetExceeded,
		errs.ErrEdgeOffline, errs.ErrNotWiredYet, biz.ErrStaleVersion,
		biz.ErrNoContract, biz.ErrContractConflict, biz.ErrLabelRequired,
		errors.New("boom"),
	}
	codePattern := regexp.MustCompile(`^mechops\.[a-z_]+$`)
	for _, err := range inputs {
		_, code := mapError(err)
		if code == "" {
			continue
		}
		for _, bad := range retired {
			if strings.Contains(code, bad) {
				t.Fatalf("mapError(%v) returns the retired code %q", err, code)
			}
		}
		// The whole table is snake_case: a hyphen anywhere is a regression.
		if !codePattern.MatchString(code) {
			t.Fatalf("code %q does not match %s (hyphen or foreign charset)", code, codePattern)
		}
	}
}
