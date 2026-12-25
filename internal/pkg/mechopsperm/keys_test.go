package mechopsperm

import (
	"os"
	"testing"
)

// TestKeySurfaceIsFortyFive pins the surface size. 45 is a business number
// (HLD 11.2.1's 36 + the 8 keys of T-51 + alerts:export, which P0-3.1's review
// pulled out of the borrowed alerts:list), not an implementation detail: the
// front end, the casbin seeding and the /permissions/me contract all read it.
func TestKeySurfaceIsFortyFive(t *testing.T) {
	if len(Keys) != KeyCount {
		t.Fatalf("len(Keys) = %d, want %d", len(Keys), KeyCount)
	}
	if len(Keys) != 45 {
		t.Fatalf("len(Keys) = %d, want the frozen 45", len(Keys))
	}
	if got := len(KeySet()); got != len(Keys) {
		t.Fatalf("KeySet() = %d entries, want %d (duplicate key in the table?)", got, len(Keys))
	}
	if got := len(keyTable); got != len(Keys) {
		t.Fatalf("keyTable = %d rows, want %d", got, len(Keys))
	}
	// Every key must bucket onto a real casbin action. An empty act would mean
	// the key is unreachable in the p rows (actFor would never match it).
	for _, key := range Keys {
		if act := ActOf(key); act != "read" && act != "write" {
			t.Errorf("key %q has act %q, want read|write", key, act)
		}
	}
	if ActOf("mechops:nope:list") != "" {
		t.Error("unknown keys must map to an empty act, never to read")
	}
	if Has("mechops:nope:list") {
		t.Error("Has accepted a key outside the closed set")
	}
}

// TestEveryKeyIsHeldByAtLeastOneRole is the "no dead key" assertion: a key
// nobody holds is a key whose routes can never be opened by anyone, i.e. a
// permission outage waiting for its first caller.
func TestEveryKeyIsHeldByAtLeastOneRole(t *testing.T) {
	held := map[string]bool{}
	for _, role := range Roles {
		for _, key := range KeysOf(role) {
			held[key] = true
		}
	}
	for _, key := range Keys {
		if !held[key] {
			t.Errorf("key %q is held by no role", key)
		}
	}
	// And the other direction: no role may hold a key outside the surface.
	for role, list := range Grants {
		for _, key := range list {
			if !Has(key) {
				t.Errorf("role %s grants unknown key %q", role, key)
			}
		}
	}
}

// TestGrantsMatchFrozenCounts replaces the old "28 / 78 / {28,20,19,11}"
// freeze. Those numbers were iam-local and drifted from the domain's own table
// for two releases, which is why the matrix now lives in one package and the
// counts are asserted here, next to the data.
func TestGrantsMatchFrozenCounts(t *testing.T) {
	// PRD-001 §2.4 对齐后的冻结值：A 45 / D 27 / S 30 / V 15 / F 13。
	wantPerRole := map[string]int{
		RoleAdmin:    45,
		RoleOperator: 27,
		RoleSection:  30,
		RoleViewer:   15,
		RoleField:    13,
	}
	if len(Grants) != len(wantPerRole) {
		t.Fatalf("roles = %d, want %d (A/D/S/V/F)", len(Grants), len(wantPerRole))
	}
	total := 0
	for role, want := range wantPerRole {
		got := len(KeysOf(role))
		if got != want {
			t.Errorf("role %s grants %d keys, want %d", role, got, want)
		}
		total += got
		// No duplicates inside one role: a duplicate would silently inflate the
		// p-row count while granting nothing extra.
		seen := map[string]bool{}
		for _, key := range KeysOf(role) {
			if seen[key] {
				t.Errorf("role %s grants %q twice", role, key)
			}
			seen[key] = true
		}
	}
	if total != 130 {
		t.Fatalf("total p rows = %d, want 130 (45/27/30/15/13)", total)
	}
	if got := len(ExpectedPolicies()); got != 130 {
		t.Fatalf("ExpectedPolicies() = %d rows, want 130", got)
	}
}

// TestRoleBoundariesThatMatter pins the boundaries the whole design turns on.
// Each one is a P0 acceptance criterion (or a PRD-001 §2.4 rule), so each gets
// its own error text.
func TestRoleBoundariesThatMatter(t *testing.T) {
	// P0-3.1: the three data-export keys are denied to V (and only to V).
	// alerts:export is the third one: before T-51 the two alert exports were
	// guarded by alerts:list, which V holds, so this criterion was only 2/3 true.
	for _, key := range []string{
		"mechops:resources:export", "mechops:status:export",
		"mechops:alerts:export",
	} {
		if roleHolds(RoleViewer, key) {
			t.Errorf("viewer must not hold %q (P0-3.1)", key)
		}
		if roleHolds(RoleField, key) {
			t.Errorf("field must not hold %q (P0-3.1: 现场只上报，不带走数据)", key)
		}
		if !roleHolds(RoleSection, key) || !roleHolds(RoleOperator, key) {
			t.Errorf("%q must be held by S and D (exporting is triage work)", key)
		}
	}
	// PRD-001 §2.4 M9「平台管理」：D / S / V 都是「—」，所以两个审计键只属 A。
	//
	// 这是本轮**唯一一处收授权**（上一条的 audit:export 原来在 D/S 手里）。
	// 只改矩阵不删 casbin 陈旧行等于没有收紧 —— 那条收敛在
	// authz.PruneMechopsPolicies（§2.2.4），这里钉的是矩阵本身。
	for _, key := range []string{"mechops:audit:list", "mechops:audit:export"} {
		if !roleHolds(RoleAdmin, key) {
			t.Errorf("A must hold %q（M9 全权）", key)
		}
		for _, role := range []string{RoleOperator, RoleSection, RoleViewer, RoleField} {
			if roleHolds(role, key) {
				t.Errorf("%s must not hold %q（§2.4 M9 平台管理对该角色是「—」）", role, key)
			}
		}
	}
	// P0-3.2: performance is the one key V lacks beyond the exports.
	if roleHolds(RoleViewer, "mechops:performance:list") {
		t.Error("viewer must not hold mechops:performance:list (P0-3.2)")
	}
	if !roleHolds(RoleSection, "mechops:performance:list") {
		t.Error("S must hold performance:list (it is the section's own report)")
	}
	// P0-1.2: F executes plans, it never writes them.
	if roleHolds(RoleField, "mechops:inspection:plan") {
		t.Error("F must not hold mechops:inspection:plan (P0-1.2)")
	}
	if !roleHolds(RoleSection, "mechops:inspection:plan") {
		t.Error("S must hold inspection:plan, otherwise nobody can write a plan")
	}
	// A's bullseye: iam:list is admin-only.
	for _, role := range []string{RoleOperator, RoleSection, RoleViewer, RoleField} {
		if roleHolds(role, "mechops:iam:list") {
			t.Errorf("%s must not hold mechops:iam:list", role)
		}
	}
	// §2.4 M8「现场端 H5」：h5:use 是**入口/只读面**键，五个角色全部持有。
	//
	// 本条替换了 T-51 的旧断言（"h5:use 只有 F，D/S/V 必须不持"）。改的理由不是
	// 放宽：旧形态下 V 连设备卡都打不开，而一旦给她 h5:use，她就能 POST
	// /h5/reports 建单 —— 键语义与路由语义错位。本轮的解法是把写/读路由挂回
	// PC 同义键（orders:write / orders:list / inspection:list），h5:use 因此
	// 回归"能进 H5、能看只读面"这一层（§2.2.3）。
	for _, role := range Roles {
		if !roleHolds(role, "mechops:h5:use") {
			t.Errorf("%s must hold mechops:h5:use（M8 五角色全持入口键）", role)
		}
	}
	// V 的"H5 只读"由**写键缺失**表达：她持 h5:use，但没有两条 H5 写键。
	if roleHolds(RoleViewer, "mechops:orders:write") {
		t.Error("viewer must not hold orders:write（否则 V 能在 H5 建单/填结果/领件）")
	}
	if roleHolds(RoleViewer, "mechops:inspection:write") {
		t.Error("viewer must not hold inspection:write（否则 V 能在 H5 交巡检）")
	}
	// §2.4 M4 / M5 / M6：D 拿到执行与回填，S 拿到 orders:action。
	if !roleHolds(RoleOperator, "mechops:inspection:write") {
		t.Error("D must hold inspection:write（M5「执行」）")
	}
	if !roleHolds(RoleOperator, "mechops:knowledge:write") {
		t.Error("D must hold knowledge:write（M6「回填」）")
	}
	if !roleHolds(RoleSection, "mechops:orders:action") {
		t.Error("S must hold orders:action（M4「域内读写」）")
	}
	// §2.4 M2 / M3：F 拿到三个读键（三个读面同时补了行级谓词，§2.2.5）。
	for _, key := range []string{
		"mechops:collect:list", "mechops:status:list", "mechops:alerts:list",
	} {
		if !roleHolds(RoleField, key) {
			t.Errorf("F must hold %q（§2.4 M2/M3「读」）", key)
		}
	}
	// F may not write master data.
	for _, key := range []string{
		"mechops:resources:write", "mechops:types:write", "mechops:alerts:write",
	} {
		if roleHolds(RoleField, key) {
			t.Errorf("F must not hold %q", key)
		}
	}
}

// TestPendingEndpointsAreWellFormed is the batch-1 half of the §3.3.1 gate: the
// debt table must be honest about *which* keys it covers. The other half
// (pending set == keys with no route) needs T51-07 to re-hang
// inspection:plan / governance:write / spare:list and lands with T51-08.
func TestPendingEndpointsAreWellFormed(t *testing.T) {
	if len(PendingEndpoints) != PendingEndpointsMax {
		t.Fatalf("PendingEndpoints = %d rows, want %d (D-2 拍板值)",
			len(PendingEndpoints), PendingEndpointsMax)
	}
	for key, owner := range PendingEndpoints {
		if !Has(key) {
			t.Errorf("PendingEndpoints 里的键 %q 不在 %d 键闭集内", key, KeyCount)
		}
		if owner == "" {
			t.Errorf("PendingEndpoints[%q] 没有 owner 任务号：欠账必须记名", key)
		}
	}
}

// TestRouteKeysInjectionIsNotVacuous guards the shape of the gate itself: a
// route-key set of zero entries makes the T51-08 cross-check pass vacuously
// (depending on how it is written), so an empty injection must be visible here.
func TestRouteKeysInjectionIsNotVacuous(t *testing.T) {
	ResetRouteKeysForTest()
	if got := len(RouteKeySet()); got != 0 {
		t.Fatalf("RouteKeySet() = %d before injection, want 0", got)
	}
	SetRouteKeys([]string{"mechops:orders:list", "", "mechops:sites:list"})
	if got := len(RouteKeySet()); got != 2 {
		t.Fatalf("RouteKeySet() = %d, want 2 (empty strings must be dropped)", got)
	}
	if _, ok := RouteKeySet()["mechops:orders:list"]; !ok {
		t.Fatal("injected key missing from RouteKeySet()")
	}
	// The returned map is a copy: mutating it must not corrupt the gate input.
	m := RouteKeySet()
	m["mechops:fake"] = struct{}{}
	if _, ok := RouteKeySet()["mechops:fake"]; ok {
		t.Fatal("RouteKeySet() returned the internal map")
	}
	ResetRouteKeysForTest()
}

// ResetRouteKeysForTest clears the injected set. Exported because the server
// package's tests inject their own route table.
func ResetRouteKeysForTest() { routeKeys.Store(map[string]struct{}{}) }

func roleHolds(role, key string) bool {
	for _, k := range KeysOf(role) {
		if k == key {
			return true
		}
	}
	return false
}

// TestParseModeIsFailSafe: a typo in the flag must degrade to off (the rollback
// stage), never to enforce.
func TestParseModeIsFailSafe(t *testing.T) {
	cases := map[string]Mode{
		"off":      ModeOff,
		" OFF ":    ModeOff,
		"shadow":   ModeShadow,
		"enforce":  ModeEnforce,
		"":         ModeOff,
		"enforce2": ModeOff,
		"yes":      ModeOff,
	}
	for raw, want := range cases {
		if got := ParseMode(raw); got != want {
			t.Errorf("ParseMode(%q) = %q, want %q", raw, got, want)
		}
	}
}

// TestCurrentModeReadsTheEnvironment covers the hot-read path: the value comes
// from the env var, and ResetModeCache makes a flip visible without a restart.
func TestCurrentModeReadsTheEnvironment(t *testing.T) {
	t.Cleanup(func() {
		_ = os.Unsetenv(EnvMode)
		ResetModeCache()
	})
	ResetModeCache()
	_ = os.Unsetenv(EnvMode)
	if got := CurrentMode(); got != ModeOff {
		t.Fatalf("default mode = %q, want off", got)
	}
	t.Setenv(EnvMode, "enforce")
	ResetModeCache()
	if got := CurrentMode(); got != ModeEnforce {
		t.Fatalf("mode after flip = %q, want enforce", got)
	}
}
