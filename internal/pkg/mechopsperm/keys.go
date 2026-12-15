// Package mechopsperm is the single source of truth for the mechops
// permission surface: the closed 45-key set, the 45 × 5 role matrix and the
// RBAC rollout mode.
//
// Why this package exists (T-51 §3.1): the matrix used to live twice — once in
// iam/biz/authz (28 keys × 4 roles) and once in manager/biz/mechops
// (36 keys × 5 roles) — and the two copies had already drifted by 8 keys and a
// whole role while every test stayed green, because each copy was only ever
// asserted against itself. A shared package is not a refactor: it removes the
// "two definitions disagree" failure mode structurally, and the only remaining
// assertion is "what iam seeds == ExpectedPolicies()".
//
// Layering: this package must stay dependency-free (pure constants + pure
// functions) so both iam/biz and manager/biz may import it. .go-arch-lint.yml
// grants shared_pkg to both.
package mechopsperm

import "sync/atomic"

// KeyCount is the frozen size of the permission surface (HLD 11.2.1 36 keys +
// the 8 keys T-51 adds + alerts:export, which T-51 adds on review because
// P0-3.1 names the two borrowed alert exports). Asserted by
// TestKeySurfaceIsFortyFive; every key test downstream derives from it instead
// of hardcoding a number.
const KeyCount = 45

// keyTable is the permission surface in design order: the key and the casbin
// action bucket it maps onto. Keeping the act next to the key is what makes
// "actFor(key) == act" a table lookup instead of a second switch that can drift
// (that drift is exactly how `:plan` would silently land in the read bucket).
//
// Order matters only for humans and for /permissions/me's objs[] order; it is
// the §3.2 table order, so a reviewer can read this file side by side with the
// design doc.
var keyTable = []struct {
	Key string
	Act string
}{
	{"mechops:types:list", "read"},
	{"mechops:types:write", "write"},
	{"mechops:sites:list", "read"},
	{"mechops:sites:write", "write"},
	{"mechops:resources:list", "read"},
	{"mechops:resources:write", "write"},
	{"mechops:resources:export", "write"},
	{"mechops:collect:list", "read"},
	{"mechops:collect:write", "write"},
	{"mechops:collect:dispatch", "write"},
	{"mechops:collect:test", "write"},
	{"mechops:status:list", "read"},
	{"mechops:status:export", "write"},
	{"mechops:status:manual", "write"},
	{"mechops:alerts:list", "read"},
	{"mechops:alerts:write", "write"},
	{"mechops:alerts:ack", "write"},
	{"mechops:alerts:escalate", "write"},
	// T-51 P0-3.1: the two alert exports (quality-board / labels) used to borrow
	// alerts:list, which V holds — so V could pull a CSV. This key is what makes
	// "V cannot take data out" true on that surface too.
	{"mechops:alerts:export", "write"},
	{"mechops:diagnosis:list", "read"},
	{"mechops:orders:list", "read"},
	{"mechops:orders:write", "write"},
	{"mechops:orders:action", "write"},
	{"mechops:audit:list", "read"},
	{"mechops:audit:export", "write"},
	{"mechops:iam:list", "read"},
	{"mechops:views:list", "read"},
	{"mechops:views:write", "write"},
	{"mechops:screen:view", "read"},
	{"mechops:contracts:write", "write"},
	{"mechops:fa:list", "read"},
	{"mechops:fa:write", "write"},
	{"mechops:ledger:write", "write"},
	{"mechops:h5:use", "read"},
	{"mechops:inspection:write", "write"},
	{"mechops:inspection:list", "read"},
	{"mechops:stock:write", "write"},
	// ---- T-51 additions (8 keys; alerts:export landed with the alert block) ----
	{"mechops:inspection:plan", "write"},
	{"mechops:symptoms:write", "write"},
	{"mechops:governance:write", "write"},
	{"mechops:spare:list", "read"},
	{"mechops:knowledge:list", "read"},
	{"mechops:knowledge:write", "write"},
	{"mechops:performance:list", "read"},
	{"mechops:settings:write", "write"},
}

// Keys is the closed permission set, in design order. Treat it as read-only:
// it is exported because every assertion in the project reads it
// (`len(mechopsperm.Keys) == KeyCount`), not because callers should mutate it.
// Copy it (KeySet / AllObjActs) when a caller needs its own slice.
var Keys = keysFromTable()

func keysFromTable() []string {
	out := make([]string, 0, len(keyTable))
	for _, k := range keyTable {
		out = append(out, k.Key)
	}
	return out
}

// acts is the key → casbin action lookup behind ActOf.
var acts = func() map[string]string {
	out := make(map[string]string, len(keyTable))
	for _, k := range keyTable {
		out[k.Key] = k.Act
	}
	return out
}()

var keySet = func() map[string]struct{} {
	out := make(map[string]struct{}, len(keyTable))
	for _, k := range keyTable {
		out[k.Key] = struct{}{}
	}
	return out
}()

// ActOf returns the casbin action bucket ("read" / "write") of a key.
// Unknown keys return "" — callers must treat that as a closed-set violation,
// never as "read".
func ActOf(key string) string { return acts[key] }

// Has reports whether key belongs to the closed KeyCount-key surface.
func Has(key string) bool {
	_, ok := keySet[key]
	return ok
}

// KeySet returns a fresh copy of the closed set, so a caller cannot corrupt
// the package-level one by writing into it.
func KeySet() map[string]struct{} {
	out := make(map[string]struct{}, len(keySet))
	for k := range keySet {
		out[k] = struct{}{}
	}
	return out
}

// ---------------------------------------------------------------------------
// Pending endpoints (D-2)
// ---------------------------------------------------------------------------

// PendingEndpoints registers the keys that exist in this release but whose
// endpoints are delivered by a later task; the value is the owning task.
//
// Why this bookkeeping is mandatory: S0's rule was "a key appears together with
// its route" (permissions_uc.go's header comment). T-51 pushes the surface to 45
// in one step, so five keys legally break that rule — and a legal exception must
// be *recorded*, otherwise the next person cannot tell a borrowed key from a
// debt.
//
// Gate (T51-08, after T51-07 re-hangs the three routes):
// the key set of this table must be **exactly** "keys that appear in no route
// guard". One extra row → someone forgot to settle the debt; one missing row →
// a new key with no endpoint slipped in.
//
// NOTE (as of T-51 batch 1): inspection:plan, governance:write and spare:list
// are deliberately absent. Their endpoints already exist (POST/PATCH
// /inspection/plans, POST /rule-templates/{code}/stage, the 18 spare read
// routes) but are still guarded by the old key until T51-07 re-hangs them;
// "has an endpoint" is the criterion here, not "the new key is mounted yet".
//
// NOTE (as of T-52): `mechops:settings:write` is **settled** — T-52 mounted
// GET/PATCH /settings, POST /notifications/test and GET /retention/status on it
// (four routes, one key: the key surface is frozen at 45 and the settings domain
// has no read key). The row was removed here in the same commit that added the
// guards, which is what TestPendingEndpointsAreHonest exists to force.
// NOTE (as of T-44/T-45): `mechops:knowledge:list` and
// `mechops:knowledge:write` are **settled** — the 12 knowledge routes landed
// (GET/POST /knowledge/entries, GET/PATCH/DELETE /knowledge/entries/{code},
// the four lifecycle actions, /hits, /candidates and /search). Both rows were
// removed in the same commit that added the guards, which is exactly what
// TestPendingEndpointsAreHonest exists to force ("已挂路由但仍在欠账表里").
//
// NOTE (as of T-49/T-50): `mechops:performance:list` is **settled** — 13
// performance/report routes landed on it (4 performance + 9 report). The row was
// removed here in the same commit that added the guards, which is exactly what
// TestPendingEndpointsAreHonest exists to force.
//
// NOTE (as of PRD-001 §2.3.2): `mechops:orders:action` 本轮**新进欠账表**。
// 它的端点 `POST /orders/{id}/actions` 按裁决③删除（FR-404 标 P2/二期），而键
// 面冻结在 45（删键会连锁 KeyCount × 5 处矩阵 + 播种 + 9 处测试字面量），所以
// 正确做法是**记账而不是删键**：键留在一期闭集内（casbin 可以提前授权），端点
// 由二期交付。S 仍按 §2.4 M4「域内读写」持有该键，F 不持。
//
// 剩下的一条不是遗漏：
//
//	symptoms:write  T-26 后续（POST /symptoms/{id}/ack 还没做）
var PendingEndpoints = map[string]string{
	"mechops:symptoms:write": "T-26 后续（POST /symptoms/{id}/ack）",
	// FR-404 二期（处置动作，P2）。端点 `POST /orders/{id}/actions` 已按裁决③
	// 下线（routes.go 的注释里留了同一句话），二期交付时把这一行删掉并降
	// PendingEndpointsMax（同提交，否则 TestPendingEndpointsAreHonest 会红）。
	"mechops:orders:action": "FR-404 二期（处置动作，P2）",
}

// PendingEndpointsMax is the maximum allowed debt (D-2). It is not "roughly
// five": len(PendingEndpoints) must equal it. Allowing debt does not mean
// allowing unlimited debt, and it does not mean allowing *less* than the cap
// either — fewer rows means somebody built a key and forgot the route, or
// forgot to record it, and neither should pass silently.
//
// 5 → 4 at T-52 (settings:write settled), 4 → 2 at T-44/T-45 (the two
// knowledge keys settled), 2 → 1 at T-49/T-50 (performance:list settled),
// 1 → 2 at PRD-001 §2.3.2 (orders:action's endpoint deleted, debt recorded).
// The number is the *cap*, not "how many are left": it must keep equalling
// len(PendingEndpoints) or the gate becomes a rubber stamp.
const PendingEndpointsMax = 2

// ---------------------------------------------------------------------------
// Route keys (the gate's input)
// ---------------------------------------------------------------------------

// routeKeys holds the key set the route guards actually use. It is injected
// once at assembly time (cmd/ongrid/bootstrap_mechops.go, right after
// Register, because that is when routes.go records them) and never hardcoded
// here — hardcoding would make it a third definition of the surface.
var routeKeys atomic.Value // map[string]struct{}

// SetRouteKeys records the guard keys observed in the route table.
func SetRouteKeys(keys []string) {
	out := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		if k == "" {
			continue
		}
		out[k] = struct{}{}
	}
	routeKeys.Store(out)
}

// RouteKeySet returns the injected guard keys. An empty map means the
// injection did not happen — the T51-08 gate must fail loudly in that case
// instead of passing vacuously.
func RouteKeySet() map[string]struct{} {
	v, ok := routeKeys.Load().(map[string]struct{})
	if !ok {
		return map[string]struct{}{}
	}
	out := make(map[string]struct{}, len(v))
	for k := range v {
		out[k] = struct{}{}
	}
	return out
}
