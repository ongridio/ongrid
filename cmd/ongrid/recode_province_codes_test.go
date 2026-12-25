package main

// ---------------------------------------------------------------------------
// T-66b 的 CLI 层验证（**仅 47**：cmd/ongrid 含 onnxruntime 的 cgo，本机编不了）
//
// 两组东西，都是纯函数（不碰 DB、不碰 os.Args）：
//
//	① flag 解析的七个边界：缺省 dry-run / --apply / --apply+--dry-run /
//	   --batch 越界 / --rollback 互斥 / --out 缺省值 / 多余位置参数
//	② CSV 的读写往返 + 摘要字段齐全（47 上 dry-run 的结论就是这份文本）
//	③ 回滚的 status 口径（O-R5-1）：回滚产物写 `reverted`，`--rollback` 只认
//	   `applied` ⇒ 回滚产物再喂回滚时 targets=0（防二次回滚）
//
// 退出码与"真的写库"那半边只能在 47 上验（docs/15 §7.3）。
// ---------------------------------------------------------------------------

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	bizmechops "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	mechopsmodel "github.com/ongridio/ongrid/internal/manager/model/mechops"
)

// TestParseRecodeFlagsDefaults：缺省必须是 dry-run（误 apply 的代价是标签上的码）。
func TestParseRecodeFlagsDefaults(t *testing.T) {
	o, err := parseRecodeFlags(nil)
	if err != nil {
		t.Fatalf("parseRecodeFlags: %v", err)
	}
	if !o.DryRun || o.Apply {
		t.Errorf("缺省 DryRun=%v Apply=%v, want true/false（缺省即 dry-run）", o.DryRun, o.Apply)
	}
	if o.Batch != recodeDefaultBatch {
		t.Errorf("缺省 batch = %d, want %d", o.Batch, recodeDefaultBatch)
	}
	if o.Timeout != recodeDefaultTimeout {
		t.Errorf("缺省 timeout = %v, want %v", o.Timeout, recodeDefaultTimeout)
	}
	if o.Actor != "system" {
		t.Errorf("缺省 actor = %q, want system", o.Actor)
	}
	if o.Limit != 0 || o.Dom != "" || o.Rollback != "" {
		t.Errorf("缺省 limit/dom/rollback = %d/%q/%q, want 0/\"\"/\"\"", o.Limit, o.Dom, o.Rollback)
	}
	// 缺省 --out 形如 ./recode-province-codes-<UTC 时间>.csv。
	if !strings.HasPrefix(o.Out, "./"+recodeSubcommand+"-") || !strings.HasSuffix(o.Out, ".csv") {
		t.Errorf("缺省 out = %q, want ./%s-<UTC>.csv", o.Out, recodeSubcommand)
	}
}

// TestParseRecodeFlagsApply：--apply 是唯一能写库的开关。
func TestParseRecodeFlagsApply(t *testing.T) {
	o, err := parseRecodeFlags([]string{"--apply"})
	if err != nil {
		t.Fatalf("parseRecodeFlags(--apply): %v", err)
	}
	if o.DryRun || !o.Apply {
		t.Errorf("--apply ⇒ DryRun=%v Apply=%v, want false/true", o.DryRun, o.Apply)
	}
	// 显式 --dry-run 但不给 --apply：仍是 dry-run，且不报错。
	o, err = parseRecodeFlags([]string{"--dry-run"})
	if err != nil {
		t.Fatalf("parseRecodeFlags(--dry-run): %v", err)
	}
	if !o.DryRun || o.Apply {
		t.Errorf("--dry-run ⇒ DryRun=%v Apply=%v, want true/false", o.DryRun, o.Apply)
	}
}

// TestParseRecodeFlagsRejectsConflicts：参数冲突一律报错，不静默挑一个。
func TestParseRecodeFlagsRejectsConflicts(t *testing.T) {
	cases := []struct {
		name string
		args []string
	}{
		{"--apply 与 --dry-run 同时给", []string{"--apply", "--dry-run"}},
		{"--batch 0", []string{"--batch", "0"}},
		{"--batch 1001", []string{"--batch", "1001"}},
		{"--rollback 与 --apply 互斥", []string{"--rollback", "x.csv", "--apply"}},
		{"--rollback 与 --dry-run 互斥", []string{"--rollback", "x.csv", "--dry-run"}},
		{"--limit 为负", []string{"--limit", "-1"}},
		{"--timeout 非正", []string{"--timeout", "0s"}},
		{"--actor 空白", []string{"--actor", "   "}},
		{"多余的位置参数", []string{"extra"}},
		{"不认识的 flag", []string{"--nope"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := parseRecodeFlags(c.args); err == nil {
				t.Fatalf("parseRecodeFlags(%v) = nil error, want 参数错误", c.args)
			}
		})
	}
}

// TestParseRecodeFlagsPassThrough：其余 flags 原样带过（含 --out / --dom / 回滚）。
func TestParseRecodeFlagsPassThrough(t *testing.T) {
	o, err := parseRecodeFlags([]string{
		"--batch=500", "--dom=dom:2", "--limit=10", "--out=/tmp/x.csv",
		"--actor=ops@example.test", "--timeout=30s",
	})
	if err != nil {
		t.Fatalf("parseRecodeFlags: %v", err)
	}
	if o.Batch != 500 || o.Dom != "dom:2" || o.Limit != 10 || o.Out != "/tmp/x.csv" ||
		o.Actor != "ops@example.test" || o.Timeout != 30*time.Second {
		t.Errorf("解析结果 = %+v", o)
	}
	// 回滚档：不需要 --apply / --dry-run（互斥已验），且不吃 --out 缺省值以外的语义。
	rb, err := parseRecodeFlags([]string{"--rollback=out.csv", "--batch=1"})
	if err != nil {
		t.Fatalf("parseRecodeFlags(--rollback): %v", err)
	}
	if rb.Rollback != "out.csv" || rb.Batch != 1 {
		t.Errorf("回滚档解析结果 = %+v", rb)
	}
}

// TestDefaultRecodeOutPath：缺省文件名带 UTC 时间戳（可排序、可区分多次运行）。
func TestDefaultRecodeOutPath(t *testing.T) {
	ts := time.Date(2026, 12, 18, 9, 30, 5, 0, time.UTC)
	got := defaultRecodeOutPath(ts)
	if want := "./recode-province-codes-20261218T093005Z.csv"; got != want {
		t.Errorf("defaultRecodeOutPath = %q, want %q", got, want)
	}
}

// TestRecodeCSVWriterCreatesDirAndRoundTrips：--out 的父目录不存在时**创建**
// （本轮择一的口径：`--out=/tmp/a/b/c.csv` 不该要操作者先 mkdir），并断言读写往返。
func TestRecodeCSVWriterCreatesDirAndRoundTrips(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nested", "deep", recodeSubcommand+".csv")
	w, err := newRecodeCSVWriter(path)
	if err != nil {
		t.Fatalf("newRecodeCSVWriter: %v", err)
	}
	rows := []recodeCSVRow{
		{ID: 12, Dom: "dom:2", ResourceType: "tunnel_device", OldCode: "FAN-001",
			NewCode: "XT5-SB010-ST-T01-0001", Status: recodeStatusApplied},
		{ID: 13, Dom: "dom:2", ResourceType: "tunnel_device", OldCode: "FAN-002",
			NewCode: "XT5-SB010-ST-T01-0002", Status: recodeStatusConflict, Reason: recodeReasonCASMiss},
	}
	for _, r := range rows {
		if err := w.write(r); err != nil {
			t.Fatalf("write row: %v", err)
		}
	}
	if err := w.closeErr(); err != nil {
		t.Fatalf("closeErr: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("--out 文件没落盘：%v", err)
	}
	got, err := readRecodeCSV(path)
	if err != nil {
		t.Fatalf("readRecodeCSV: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("读回 %d 行, want 2（表头不算行）", len(got))
	}
	if got[0] != rows[0] || got[1] != rows[1] {
		t.Errorf("往返不一致：\n got=%+v\nwant=%+v", got, rows)
	}
}

// TestReadRecodeCSVNeedsColumns：缺列要报错（回滚拿错文件必须当场停，不能默默
// 回滚 0 行然后 exit 0）。
func TestReadRecodeCSVNeedsColumns(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "bad.csv")
	if err := os.WriteFile(path, []byte("id,dom\ndom:1,dom:1\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := readRecodeCSV(path); err == nil {
		t.Fatal("缺 status/old_code/new_code 列时 readRecodeCSV 应报错")
	}
	// 不存在文件也要报错（不是空切片）。
	if _, err := readRecodeCSV(filepath.Join(dir, "nope.csv")); err == nil {
		t.Fatal("文件不存在时 readRecodeCSV 应报错")
	}
}

// recodeRowIDs 抽出回滚目标的 id，用于报错时看清是哪几行。
func recodeRowIDs(rows []recodeCSVRow) []uint64 {
	ids := make([]uint64, 0, len(rows))
	for _, r := range rows {
		ids = append(ids, r.ID)
	}
	return ids
}

// TestRollbackRecodeTargetsOnlyApplied：`--rollback` **只消费** `status=applied`。
//
// O-R5-1（QA-R4-04 同源）：回滚产物的成功行写的是 `reverted`，所以拿回滚产物
// 再喂一次 `--rollback` 时 targets 必须是 0 —— 调用方随即走"没有可回滚的内容"
// 分支（rc=0、DB 不动）。这条断言就是防二次回滚的钉子。
func TestRollbackRecodeTargetsOnlyApplied(t *testing.T) {
	rows := []recodeCSVRow{
		// 唯一可回滚：正向 apply 落库过的行
		{ID: 1, Dom: "dom:2", ResourceType: "tunnel_device",
			OldCode: "FAN-001", NewCode: "XT5-SB010-ST-T01-0001", Status: recodeStatusApplied},
		// dry-run 的 planned：没写库，回滚它只会得到一堆 cas_miss
		{ID: 2, Status: recodeStatusPlanned, OldCode: "FAN-002", NewCode: "XT5-SB010-ST-T01-0002"},
		// conflict（reserved / cas_miss / duplicate）：码没改成，没什么可回滚
		{ID: 3, Status: recodeStatusConflict, Reason: recodeReasonReserved},
		{ID: 4, Status: recodeStatusConflict, Reason: recodeReasonCASMiss},
		{ID: 5, Status: recodeStatusConflict, Reason: recodeReasonDuplicate},
		// 上一轮回滚的产物（old/new 已互换）：绝不能被二次回滚
		{ID: 6, Dom: "dom:2", ResourceType: "tunnel_device",
			OldCode: "XT5-SB010-ST-T01-0001", NewCode: "FAN-001", Status: recodeStatusReverted},
		// status 为空/手改过的值：同样不认（判据是字面相等，不做"像 applied 就算"
		// 的模糊匹配；CSV 读入时那层已经 TrimSpace 过了）
		{ID: 7, Status: ""},
		{ID: 8, Status: "applied "},
	}
	targets := rollbackRecodeTargets(rows)
	if len(targets) != 1 || targets[0].ID != 1 {
		t.Fatalf("targets = %v, want 只有 id=1（只有 status=applied 可回滚）", recodeRowIDs(targets))
	}
	// status 闭集：reverted 与 applied 必须是两个不同的词 —— 写成同一个，回滚
	// 产物就又成了"可以被二次回滚"的假凭据。
	if recodeStatusReverted == recodeStatusApplied {
		t.Error("recodeStatusReverted 与 recodeStatusApplied 撞名")
	}
	if recodeStatusReverted != "reverted" {
		t.Errorf("recodeStatusReverted = %q, want reverted（与 T-66c 同词）", recodeStatusReverted)
	}
	// 空输入不该变成"全部可回滚"（nil 切片上做 filter 的经典坑）。
	if got := rollbackRecodeTargets(nil); len(got) != 0 {
		t.Errorf("空 CSV ⇒ targets = %v, want 空", recodeRowIDs(got))
	}
}

// TestRecodeRollbackOutputNotReconsumable：把"回滚产物"这份 CSV 落盘再读回，
// 走一遍真实的 CSV 往返 —— 成功行是 reverted、old/new 已互换，且 targets=0。
func TestRecodeRollbackOutputNotReconsumable(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, recodeSubcommand+"-rollback.csv")
	w, err := newRecodeCSVWriter(path)
	if err != nil {
		t.Fatalf("newRecodeCSVWriter: %v", err)
	}
	// runRecodeRollback 成功分支写出的行就是这个形状（旧码是当前主码、新码是
	// 要回去的码；status=reverted）。该分支要连 DB 才能跑到，本机只钉形状。
	rows := []recodeCSVRow{
		{ID: 12, Dom: "dom:2", ResourceType: "tunnel_device",
			OldCode: "XT5-SB010-ST-T01-0001", NewCode: "FAN-001", Status: recodeStatusReverted},
		{ID: 13, Dom: "dom:2", ResourceType: "tunnel_device",
			OldCode: "XT5-SB010-ST-T01-0002", NewCode: "FAN-002", Status: recodeStatusReverted},
		// 回滚时的 cas_miss 行仍是 conflict + reason（不变）
		{ID: 14, Dom: "dom:2", ResourceType: "tunnel_device",
			OldCode: "XT5-SB010-ST-T01-0003", NewCode: "FAN-003",
			Status: recodeStatusConflict, Reason: recodeReasonCASMiss},
	}
	for _, r := range rows {
		if err := w.write(r); err != nil {
			t.Fatalf("write row: %v", err)
		}
	}
	if err := w.closeErr(); err != nil {
		t.Fatalf("closeErr: %v", err)
	}
	got, err := readRecodeCSV(path)
	if err != nil {
		t.Fatalf("readRecodeCSV: %v", err)
	}
	if len(got) != len(rows) {
		t.Fatalf("读回 %d 行, want %d", len(got), len(rows))
	}
	for i, r := range got {
		if r.Status != rows[i].Status || r.Reason != rows[i].Reason ||
			r.OldCode != rows[i].OldCode || r.NewCode != rows[i].NewCode {
			t.Errorf("第 %d 行往返不一致：\n got=%+v\nwant=%+v", i, r, rows[i])
		}
	}
	// 关键断言：回滚产物再喂回滚 ⇒ targets=0 ⇒ "没有可回滚的内容"（rc=0、DB 不动）。
	if targets := rollbackRecodeTargets(got); len(targets) != 0 {
		t.Errorf("回滚产物再喂回滚 ⇒ targets = %v, want 空（防二次回滚）", recodeRowIDs(targets))
	}
	// 对照组：同一份 CSV 里的 applied 行才会被认（证明上面的 0 不是 filter 失灵）。
	got = append(got, recodeCSVRow{ID: 99, Status: recodeStatusApplied,
		OldCode: "FAN-009", NewCode: "XT5-SB010-ST-T01-0099"})
	if targets := rollbackRecodeTargets(got); len(targets) != 1 || targets[0].ID != 99 {
		t.Errorf("对照组 targets = %v, want 只有 id=99", recodeRowIDs(targets))
	}
}

// TestFormatRecodeRunSummary：摘要字段齐全（dry-run 与 apply 同一份口径）。
func TestFormatRecodeRunSummary(t *testing.T) {
	rows := []*mechopsmodel.Resource{
		{ID: 1, ResourceType: "tunnel_device", Dom: "dom:2", ResourceCode: "XT5-SB010-ST-T01-0001"},
		// 表外类型：service_area_device 已默认落 XT9（S0-1 裁定），要用表外类型才
		// 能覆盖到 unmapped_types 这一行摘要。
		{ID: 2, ResourceType: "custom_type", Dom: "dom:2", ResourceCode: "OLD-2"},
	}
	plan := []bizmechops.ProvinceCodePlanRow{{
		ResourceID: 2, Dom: "dom:2", Name: "自定义设备",
		OldCode: "OLD-2", NewCode: "XT5-SB010-ST-T01-0002",
	}}
	out := formatRecodeRunSummary("dry-run", recodeOptions{Out: "./out.csv"}, rows, plan,
		0, 0, 1, 0)
	for _, want := range []string{
		"recode-province-codes: dry-run",
		"total=2 planned=1 applied=0 skippedExisting=1 skippedMissing=0 conflicts=0",
		"by_prefix:",
		"XT5-SB010-ST-T01- 1 (0002-0002)",
		"by_resource_type:",
		"tunnel_device 1",
		"unmapped_types: custom_type",
		"id=2 dom=dom:2 OLD-2 -> XT5-SB010-ST-T01-0002",
		"out: ./out.csv",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("摘要里缺少 %q：\n%s", want, out)
		}
	}
	// apply 档的 mode 行必须不同（否则两次运行的日志分不出哪次真的写了库）。
	applied := formatRecodeRunSummary("apply", recodeOptions{Out: "./out.csv"}, rows, plan, 1, 0, 1, 0)
	if !strings.HasPrefix(applied, "recode-province-codes: apply") {
		t.Errorf("apply 摘要首行 = %q", strings.SplitN(applied, "\n", 2)[0])
	}
	if !strings.Contains(applied, "applied=1") {
		t.Errorf("apply 摘要里没有 applied=1：\n%s", applied)
	}
}
