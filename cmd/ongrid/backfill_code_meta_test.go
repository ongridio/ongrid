package main

// ---------------------------------------------------------------------------
// T-66c 的 CLI 层验证（**仅 47**：cmd/ongrid 含 onnxruntime 的 cgo，本机编不了）
//
// 四组东西，都是纯函数（不碰 DB、不碰 os.Args）：
//
//	① flag 解析的边界（缺省 dry-run / --apply / 冲突组合 / 越界 / 位置参数）
//	② CSV 读写往返（含父目录创建）与缺列报错
//	③ 回滚目标的筛选（old_* 非空的行不许被回滚 —— 那会清掉别人填的值）
//	④ 摘要字段齐全（47 上 dry-run 的结论就是这份文本）
//
// 退出码与"真的写库"那半边只能在 47 上验（docs/17 §A-6）。
// ---------------------------------------------------------------------------

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	bizmechops "github.com/ongridio/ongrid/internal/manager/biz/mechops"
)

// ① 缺省必须是 dry-run（误 apply 的代价是台账上两列登记信息被改）。
func TestParseCodeMetaFlagsDefaults(t *testing.T) {
	o, err := parseCodeMetaFlags(nil)
	if err != nil {
		t.Fatalf("parseCodeMetaFlags: %v", err)
	}
	if !o.DryRun || o.Apply {
		t.Errorf("缺省 DryRun=%v Apply=%v, want true/false（缺省即 dry-run）", o.DryRun, o.Apply)
	}
	if o.Batch != codeMetaDefaultBatch {
		t.Errorf("缺省 batch = %d, want %d", o.Batch, codeMetaDefaultBatch)
	}
	if o.Timeout != codeMetaDefaultTimeout {
		t.Errorf("缺省 timeout = %v, want %v", o.Timeout, codeMetaDefaultTimeout)
	}
	if o.Actor != "system" {
		t.Errorf("缺省 actor = %q, want system", o.Actor)
	}
	if o.Limit != 0 || o.Dom != "" || o.Rollback != "" {
		t.Errorf("缺省 limit/dom/rollback = %d/%q/%q, want 0/\"\"/\"\"", o.Limit, o.Dom, o.Rollback)
	}
	wantPrefix := "./" + codeMetaSubcommand + "-"
	if !strings.HasPrefix(o.Out, wantPrefix) || !strings.HasSuffix(o.Out, ".csv") {
		t.Errorf("缺省 out = %q, want %s<UTC>.csv", o.Out, wantPrefix)
	}
}

// ① --apply 是唯一能写库的开关。
func TestParseCodeMetaFlagsApply(t *testing.T) {
	o, err := parseCodeMetaFlags([]string{"--apply"})
	if err != nil {
		t.Fatalf("parseCodeMetaFlags(--apply): %v", err)
	}
	if o.DryRun || !o.Apply {
		t.Errorf("--apply ⇒ DryRun=%v Apply=%v, want false/true", o.DryRun, o.Apply)
	}
	o, err = parseCodeMetaFlags([]string{"--dry-run"})
	if err != nil {
		t.Fatalf("parseCodeMetaFlags(--dry-run): %v", err)
	}
	if !o.DryRun || o.Apply {
		t.Errorf("--dry-run ⇒ DryRun=%v Apply=%v, want true/false", o.DryRun, o.Apply)
	}
}

// ① 参数冲突一律报错，不静默挑一个。
func TestParseCodeMetaFlagsRejectsConflicts(t *testing.T) {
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
			if _, err := parseCodeMetaFlags(c.args); err == nil {
				t.Fatalf("parseCodeMetaFlags(%v) = nil error, want 参数错误", c.args)
			}
		})
	}
}

// ① 其余 flags 原样带过（含 --out / --dom / 回滚档）。
func TestParseCodeMetaFlagsPassThrough(t *testing.T) {
	o, err := parseCodeMetaFlags([]string{
		"--batch=500", "--dom=dom:2", "--limit=10", "--out=/tmp/x.csv",
		"--actor=ops@example.test", "--timeout=30s",
	})
	if err != nil {
		t.Fatalf("parseCodeMetaFlags: %v", err)
	}
	if o.Batch != 500 || o.Dom != "dom:2" || o.Limit != 10 || o.Out != "/tmp/x.csv" ||
		o.Actor != "ops@example.test" || o.Timeout != 30*time.Second {
		t.Errorf("解析结果 = %+v", o)
	}
	rb, err := parseCodeMetaFlags([]string{"--rollback=out.csv", "--batch=1"})
	if err != nil {
		t.Fatalf("parseCodeMetaFlags(--rollback): %v", err)
	}
	if rb.Rollback != "out.csv" || rb.Batch != 1 {
		t.Errorf("回滚档解析结果 = %+v", rb)
	}
}

// ① 缺省文件名带 UTC 时间戳（可排序、可区分多次运行），且子命令名与 recode 不撞。
func TestDefaultCodeMetaOutPath(t *testing.T) {
	ts := time.Date(2026, 12, 18, 9, 30, 5, 0, time.UTC)
	got := defaultCodeMetaOutPath(ts)
	if want := "./backfill-code-meta-20261218T093005Z.csv"; got != want {
		t.Errorf("defaultCodeMetaOutPath = %q, want %q", got, want)
	}
	if codeMetaSubcommand == recodeSubcommand {
		t.Fatal("两个维护子命令撞名了（main.go 的拦截会互相吃掉）")
	}
}

// ② CSV 写手：父目录不存在时创建，且读写往返一致。
func TestCodeMetaCSVWriterCreatesDirAndRoundTrips(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nested", "deep", codeMetaSubcommand+".csv")
	w, err := newCodeMetaCSVWriter(path)
	if err != nil {
		t.Fatalf("newCodeMetaCSVWriter: %v", err)
	}
	rows := []codeMetaCSVRow{
		{ID: 12, Dom: "dom:2", ResourceType: "camera", Name: "验收摄像机001",
			SiteCode: "ACC-A-SITE-TN01", OldNameCode: "", NewNameCode: "SB006",
			OldPosCode: "", NewPosCode: "ACC-A-SITE-TN01", Rule: "camera.type_fallback",
			Status: codeMetaStatusApplied},
		{ID: 13, Dom: "dom:2", ResourceType: "tunnel_device", Name: "检修设备01",
			SiteCode: "ACC-A-SITE-TN01", Status: codeMetaStatusSkipped,
			Reason: bizmechops.CodeMetaReasonNoRule},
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
	got, err := readCodeMetaCSV(path)
	if err != nil {
		t.Fatalf("readCodeMetaCSV: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("读回 %d 行, want 2（表头不算行）", len(got))
	}
	if got[0] != rows[0] || got[1] != rows[1] {
		t.Errorf("往返不一致：\n got=%+v\nwant=%+v", got, rows)
	}
}

// ② 缺列要报错（回滚拿错文件必须当场停，不能默默回滚 0 行然后 exit 0）。
func TestReadCodeMetaCSVNeedsColumns(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "bad.csv")
	if err := os.WriteFile(path, []byte("id,dom,status\ndom:1,dom:1,applied\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := readCodeMetaCSV(path); err == nil {
		t.Fatal("缺 old_*/new_* 列时 readCodeMetaCSV 应报错")
	}
	if _, err := readCodeMetaCSV(filepath.Join(dir, "nope.csv")); err == nil {
		t.Fatal("文件不存在时 readCodeMetaCSV 应报错")
	}
	// 空行 / 残行跳过而不是报错（手工编辑过的 CSV 常有尾空行）。
	withBlank := filepath.Join(dir, "blank.csv")
	content := "id,dom,resource_type,name,site_code,old_equ_name_code,new_equ_name_code," +
		"old_equ_position_code,new_equ_position_code,rule,status,reason\n" +
		"7,dom:1,camera,摄像机1,ACC-A-SITE-TN01,,SB006,,ACC-A-SITE-TN01,camera.type_fallback,applied,\n" +
		",,,,,,,,,\n"
	if err := os.WriteFile(withBlank, []byte(content), 0o644); err != nil {
		t.Fatalf("write blank: %v", err)
	}
	rows, err := readCodeMetaCSV(withBlank)
	if err != nil {
		t.Fatalf("readCodeMetaCSV(blank): %v", err)
	}
	if len(rows) != 1 || rows[0].ID != 7 || rows[0].NewNameCode != "SB006" {
		t.Errorf("读回 %+v, want 只有 id=7 那一行", rows)
	}
}

// ③ 回滚目标筛选：old_* 非空的行**不许**被回滚（会清掉别人填的值）。
func TestRollbackCodeMetaTargets(t *testing.T) {
	rows := []codeMetaCSVRow{
		// 可回滚：两列原本都是空串
		{ID: 1, Status: codeMetaStatusApplied, NewNameCode: "SB006", NewPosCode: "ACC-A-SITE-TN01"},
		// 不可回滚：原本已有名称码（半填行）
		{ID: 2, Status: codeMetaStatusApplied, OldNameCode: "SB074",
			NewNameCode: "SB074", NewPosCode: "ACC-A-SITE-TN01"},
		// 不可回滚：原本已有位置码
		{ID: 3, Status: codeMetaStatusApplied, OldPosCode: "ACC-B-SEC1",
			NewNameCode: "SB006", NewPosCode: "ACC-B-SEC1"},
		// 不可回滚：new_* 缺值（CSV 被手改过；空谓词会清一批行）
		{ID: 4, Status: codeMetaStatusApplied, NewNameCode: "SB006"},
		// 不是 applied：本来就不在回滚范围（也不算 skippedRows）
		{ID: 5, Status: codeMetaStatusPlanned, NewNameCode: "SB006", NewPosCode: "ACC-A-SITE-TN01"},
		{ID: 6, Status: codeMetaStatusSkipped, Reason: bizmechops.CodeMetaReasonNoRule},
		{ID: 7, Status: codeMetaStatusConflict, Reason: bizmechops.CodeMetaReasonCASMiss},
		// QA-R4-04：回滚产物的 status 是 reverted（不是 applied）→ 拿回滚产出的
		// CSV 再回滚，必须**不认**（否则回滚能被回滚成第三种状态）。
		{ID: 8, Status: codeMetaStatusReverted, OldNameCode: "SB006", OldPosCode: "ACC-A-SITE-TN01"},
	}
	targets, skippedRows := rollbackCodeMetaTargets(rows)
	if len(targets) != 1 || targets[0].ID != 1 {
		t.Fatalf("targets = %v, want 只有 id=1", codeMetaRowIDs(targets))
	}
	if len(skippedRows) != 3 {
		t.Errorf("skippedRows = %v, want id=2/3/4（3 行回滚不了）", codeMetaRowIDs(skippedRows))
	}
	for _, s := range skippedRows {
		if s.ID == 5 || s.ID == 6 || s.ID == 7 || s.ID == 8 {
			t.Errorf("非 applied 行 %d 被算进 skippedRows 了", s.ID)
		}
	}
	// status 闭集：reverted 与 applied 必须是两个不同的词（写成同一个会让
	// "哪份 CSV 是正向、哪份是反向"在一堆文件里分不出来）。
	if codeMetaStatusReverted == codeMetaStatusApplied {
		t.Error("codeMetaStatusReverted 与 codeMetaStatusApplied 撞名")
	}
}

// QA-R4-03：dry-run 的 CSV 必须把跳过行写成 skipped + reason。
//
// 47 上实测过的那种错：循环里对 plan 全量写 `planned` → CSV 150 planned /
// 0 skipped，与同一份摘要里的 `planned=133 skippedMissing=17` 对不上。
func TestCodeMetaDryRunRowRespectsSkip(t *testing.T) {
	planned := bizmechops.CodeMetaPlanRow{
		ID: 1, Dom: "dom:1", ResourceType: "camera", Name: "验收摄像机001",
		SiteCode: "ACC-A-SITE-TN01", NewNameCode: "SB006", NewPosCode: "ACC-A-SITE-TN01",
		PosName: "验收隧道TN01", Rule: "camera.type_fallback",
	}
	row := codeMetaDryRunRow(planned)
	if row.Status != codeMetaStatusPlanned || row.Reason != "" {
		t.Errorf("非跳过行 ⇒ status/reason = %q/%q, want planned/空", row.Status, row.Reason)
	}
	if row.NewNameCode != "SB006" || row.NewPosCode != "ACC-A-SITE-TN01" || row.Rule == "" {
		t.Errorf("非跳过行丢了内容：%+v", row)
	}

	for _, reason := range []string{
		bizmechops.CodeMetaReasonNoRule, bizmechops.CodeMetaReasonNoSite,
		bizmechops.CodeMetaReasonEmptySiteCode, bizmechops.CodeMetaReasonBadSiteCode,
		bizmechops.CodeMetaReasonExisting,
	} {
		skip := bizmechops.CodeMetaPlanRow{ID: 2, Dom: "dom:1", Skip: true, Reason: reason}
		got := codeMetaDryRunRow(skip)
		if got.Status != codeMetaStatusSkipped {
			t.Errorf("跳过行（%s）⇒ status = %q, want %q（dry-run 的 CSV 与摘要必须能对上）",
				reason, got.Status, codeMetaStatusSkipped)
		}
		if got.Reason != reason {
			t.Errorf("跳过行（%s）⇒ reason = %q, want 原样带过", reason, got.Reason)
		}
	}
}

// codeMetaRowIDs 把 CSV 行投影成 id 列表（失败信息好读）。
func codeMetaRowIDs(rows []codeMetaCSVRow) []uint64 {
	out := make([]uint64, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.ID)
	}
	return out
}

// ④ 摘要字段齐全（dry-run 与 apply 同一份口径，只有 mode 不同）。
func TestFormatCodeMetaRunSummary(t *testing.T) {
	plan := []bizmechops.CodeMetaPlanRow{
		{ID: 1, Dom: "dom:1", ResourceType: "camera", Name: "验收摄像机001",
			SiteCode: "ACC-A-SITE-TN01", OldNameCode: "", NewNameCode: "SB006",
			OldPosCode: "", NewPosCode: "ACC-A-SITE-TN01", PosName: "验收隧道TN01",
			Rule: "camera.type_fallback"},
		{ID: 2, Dom: "dom:1", ResourceType: "acc_a2_type_01", Name: "A2 自定义设备01",
			SiteCode: "ACC-1216-TUN", Rule: "", Skip: true, Reason: bizmechops.CodeMetaReasonNoRule},
	}
	_, counts := bizmechops.PlanCodeMeta([]bizmechops.CodeMetaRow{
		{ID: 1, Dom: "dom:1", ResourceType: "camera", Name: "验收摄像机001",
			SiteID: 1, SiteCode: "ACC-A-SITE-TN01"},
		{ID: 2, Dom: "dom:1", ResourceType: "acc_a2_type_01", Name: "A2 自定义设备01",
			SiteID: 2, SiteCode: "ACC-1216-TUN"},
	}, map[uint64]string{1: "验收隧道TN01", 2: "1216复验-隧道站"})
	dictLines := []bizmechops.CodeMetaDictLine{
		{DictType: bizmechops.DictTypeEquName, FromVersion: "v1", ToVersion: "v2",
			Added: 11, Skipped: 0, Pending: bizmechops.CodeMetaNewEquNameEntries},
	}
	out := formatCodeMetaRunSummary("dry-run", codeMetaOptions{Out: "./out.csv"},
		counts, 0, 0, plan, dictLines)
	for _, want := range []string{
		"backfill-code-meta: dry-run",
		"total=2 planned=1 applied=0 skippedExisting=0 skippedNoSite=0 skippedBadSite=0 skippedMissing=1",
		"by_rule:",
		"camera.type_fallback 1",
		"by_equ_code:",
		"SB006 1",
		"dict:",
		"equ_name: v1 -> v2 (+11 new / 0 skipped)",
		"pending (first 20):",
		"equ_name SB006 摄像机",
		"sample (first 1):",
		"id=1 dom=dom:1 camera 验收摄像机001 -> SB006/ACC-A-SITE-TN01 (camera.type_fallback)",
		"out: ./out.csv",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("摘要里缺少 %q：\n%s", want, out)
		}
	}
	// 样例里不许出现跳过行。
	if strings.Contains(out, "id=2 dom=dom:1 acc_a2_type_01") {
		t.Errorf("样例里出现了跳过行：\n%s", out)
	}
	applied := formatCodeMetaRunSummary("apply", codeMetaOptions{Out: "./out.csv"},
		counts, 1, 0, plan, dictLines)
	if !strings.HasPrefix(applied, "backfill-code-meta: apply") {
		t.Errorf("apply 摘要首行 = %q", strings.SplitN(applied, "\n", 2)[0])
	}
	if !strings.Contains(applied, "applied=1") {
		t.Errorf("apply 摘要里没有 applied=1：\n%s", applied)
	}
}

// ④ 附加：计划的 CSV 投影与审计 resource_id 区间。
func TestCodeMetaCSVRowOfAndIDRange(t *testing.T) {
	p := bizmechops.CodeMetaPlanRow{
		ID: 42, Dom: "dom:2", ResourceType: "lane_device", Name: "验收车道1-barrier_gate",
		SiteCode: "ACC-A-SITE-LN01", OldNameCode: "", NewNameCode: "SB096",
		OldPosCode: "", NewPosCode: "ACC-A-SITE-LN01", PosName: "验收3号车道",
		Rule: "lane_device.name_barrier_gate",
	}
	row := codeMetaCSVRowOf(p, codeMetaStatusPlanned, "")
	if row.ID != 42 || row.NewNameCode != "SB096" || row.NewPosCode != "ACC-A-SITE-LN01" ||
		row.Rule != "lane_device.name_barrier_gate" || row.Status != codeMetaStatusPlanned {
		t.Errorf("投影结果 = %+v", row)
	}
	// 跳过行的 reason 就是 plan 的 reason（不另写一份口径）。
	skip := codeMetaCSVRowOf(bizmechops.CodeMetaPlanRow{
		ID: 43, Skip: true, Reason: bizmechops.CodeMetaReasonNoRule,
	}, codeMetaStatusSkipped, bizmechops.CodeMetaReasonNoRule)
	if skip.Status != codeMetaStatusSkipped || skip.Reason != bizmechops.CodeMetaReasonNoRule {
		t.Errorf("跳过行 = %+v", skip)
	}
	if got := codeMetaIDRange(12, 34); got != "ids:12-34" {
		t.Errorf("codeMetaIDRange = %q, want ids:12-34", got)
	}
	// CSV 表头必须含回滚要按列名读的 5 列（缺列会让 rollback 直接拒绝读）。
	head := strings.Join(codeMetaCSVHeader, ",")
	for _, need := range []string{
		"id", "old_equ_name_code", "new_equ_name_code",
		"old_equ_position_code", "new_equ_position_code", "status", "reason", "rule",
	} {
		if !strings.Contains(","+head+",", ","+need+",") {
			t.Errorf("CSV 表头缺列 %q：%s", need, head)
		}
	}
}
