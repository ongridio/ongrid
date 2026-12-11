package mechops

// ---------------------------------------------------------------------------
// 验证什么：routes.go 的错误码表在 S0 之后已经变成 **12** 条，但
// routes_maperror_test.go 里的 TestMapErrorTenDistinctCodes 仍然宣称
// 「the union of every branch's output must be exactly these ten literals」，
// 且它的 inputs 列表没有加入 ErrNoContract / ErrContractConflict。
//
// 为什么这是「假绿」：那条用例的 docstring 声称冻结了错误码集合，但它的输入
// 永远走不到新增的两个分支，所以即使 S0 把 no_contract 映射错（例如被前面
// 泛化的 ErrConflict 分支吞成 mechops.conflict），它也照样通过。S0 恰恰把
// ErrNoContract 的判定放在 ErrConflict 之前 —— 这个顺序是该文件唯一真正
// 需要保护的性质，而没有用例保护。
//
// 本文件补上：两个新码的正向映射 + 分支顺序 + 实际码数。
// ---------------------------------------------------------------------------

import (
	"errors"
	"fmt"
	"net/http"
	"testing"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// TestMapErrorNewS0Codes pins the two FR-101 codes at 409.
func TestMapErrorNewS0Codes(t *testing.T) {
	cases := []struct {
		name     string
		err      error
		wantCode string
	}{
		// 裸 sentinel
		{"bare no_contract", biz.ErrNoContract, "mechops.no_contract"},
		{"bare contract_conflict", biz.ErrContractConflict, "mechops.contract_conflict"},
		// biz 层实际返回的形状：noContractError / contractConflictError 同时
		// wrap errs.ErrConflict 与专用 sentinel（双 %w）。
		{"wrapped no_contract",
			fmt.Errorf("%w: %w: no active data contract for (camera, vendor=\"\", model=\"\")",
				errs.ErrConflict, biz.ErrNoContract),
			"mechops.no_contract"},
		{"wrapped contract_conflict",
			fmt.Errorf("%w: %w: contract for (camera, hw, x1, v1) already exists",
				errs.ErrConflict, biz.ErrContractConflict),
			"mechops.contract_conflict"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, code := mapError(tc.err)
			if status != http.StatusConflict {
				t.Fatalf("status = %d, want 409", status)
			}
			if code != tc.wantCode {
				t.Fatalf("code = %q, want %q —— 说明 mapError 的分支顺序把 FR-101 的"+
					"专用码吞成了泛化码", code, tc.wantCode)
			}
			// 同时必须仍然满足「也能匹配到 errs.ErrConflict」这个兜底性质：
			// 否则任何绕开专用分支的调用点会掉到 500。
			if !isConflict(tc.err) {
				t.Fatalf("err = %v 应同时 match errs.ErrConflict（兜底 409）", tc.err)
			}
		})
	}
}

func isConflict(err error) bool {
	return mapErrorStatus(err) == http.StatusConflict
}

func mapErrorStatus(err error) int {
	status, _ := mapError(err)
	return status
}

// TestMapErrorActuallyHasTwelveCodes 记录事实：错误码表已经不是 10 条。
// 这条用例不改任何生产代码，只把「十」这个说法从注释级声明变成可执行断言，
// 让下一次改表的人必须同时更新它。
func TestMapErrorActuallyHasTwelveCodes(t *testing.T) {
	inputs := []error{
		errs.ErrUnauthorized, errs.ErrForbidden, errs.ErrTenantMismatch,
		errs.ErrNotFound, errs.ErrConflict, errs.ErrInvalid,
		errs.ErrTooManyAttempts, errs.ErrBudgetExceeded,
		errs.ErrEdgeOffline, errs.ErrNotWiredYet, biz.ErrStaleVersion,
		biz.ErrNoContract, biz.ErrContractConflict,
		errors.New("connection reset by peer"), // mechops.internal
	}
	seen := map[string]struct{}{}
	for _, err := range inputs {
		_, code := mapError(err)
		seen[code] = struct{}{}
	}
	if len(seen) != 12 {
		codes := make([]string, 0, len(seen))
		for c := range seen {
			codes = append(codes, c)
		}
		t.Fatalf("distinct codes = %d (%v), want 12。"+
			" routes_maperror_test.go 的 TestMapErrorTenDistinctCodes 仍在断言「恰好十条」，"+
			" 它的 inputs 没有加入 S0 的两个新 sentinel，所以恒绿。", len(seen), codes)
	}
	// 「十」这个数字若还有人引用，至少要求它出现在这两条新码之外。
	if _, ok := seen["mechops.no_contract"]; !ok {
		t.Error("no_contract 未出现在码集合里")
	}
	if _, ok := seen["mechops.contract_conflict"]; !ok {
		t.Error("contract_conflict 未出现在码集合里")
	}
}

// TestMapErrorNotWiredIs501 钉住 S0-R2 fail-closed 在 HTTP 层的落点。
//
// 需要这条用例的理由：把「未装配」从 fail-open 改成 fail-closed 之后，采集
// 门禁的拒绝理由变成了 errs.ErrNotWiredYet。这个 sentinel 必须落在
// **501 mechops.not_wired**，而不是
//
//   - 409 mechops.no_contract / mechops.conflict：会把「网关漏传依赖」报成
//     「这台设备没有契约」，运维会去翻契约目录而不是查 bootstrap；
//   - 503 mechops.dependency_unavailable：那是 errs.ErrEdgeOffline 的码，
//     会把人指向边缘节点。
//
// 这三个结果都不阻塞重试，但对排障的指向完全不同，所以必须逐字断言状态码，
// 而不是只断言「非 2xx」。biz 层只能证明返回的是哪个 sentinel，从 sentinel 到
// 状态码的这一跳只有这里能验。
func TestMapErrorNotWiredIs501(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		// 裸 sentinel
		{"bare not_wired", errs.ErrNotWiredYet},
		// biz 层实际返回的形状：RequireActiveContract / ListDataContracts
		// 都用 fmt.Errorf("%w: ...", errs.ErrNotWiredYet) 包一层。
		{"wrapped gate not_wired", fmt.Errorf(
			"%w: the data-contract repository is not wired; a non-icmp collection channel cannot be authorised",
			errs.ErrNotWiredYet)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, code := mapError(tc.err)
			if status != http.StatusNotImplemented {
				t.Fatalf("status = %d, want 501。503 是 ErrEdgeOffline 的码"+
					"（mechops.dependency_unavailable），会把「网关没装配」误导成"+
					"「Edge 掉线」；409 会被误读成业务拒绝。", status)
			}
			if code != "mechops.not_wired" {
				t.Fatalf("code = %q, want mechops.not_wired", code)
			}
			// fail-closed 的两个邻居必须仍然可区分：未装配 ≠ 没有契约。
			if errors.Is(tc.err, biz.ErrNoContract) {
				t.Fatal("未装配被同时标成 ErrNoContract —— 两种语义混用后，" +
					"HTTP 层就再也分不清「我查不了」和「确实没有契约」")
			}
		})
	}
}
