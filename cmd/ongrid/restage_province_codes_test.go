package main

// ---------------------------------------------------------------------------
// C2（docs/21 §4.2）的 CLI 层验证
//
// 全是纯函数（不碰 DB、不碰 os.Args）：
//
//	① flag 解析的边界：缺省 dry-run / --apply+--dry-run 互斥 / --batch 越界 /
//	   --rollback 互斥 / **--site-az-map 必需**（非回滚档）/ --out 缺省值 /
//	   多余位置参数
//	② `--site-az-map` 的解析口径：表头可有可无、site_code 大写归一、
//	   az_code 必须 `AZ\d{4}`、重复站点报错、**共码（多站共用同一 AZ）允许**
//	③ CSV 10 列的读写往返 + 必填列 + 缺列报错
//	④ 回滚的 status 口径（O-R5-1）：回滚产物写 `reverted`，`--rollback` 只认
//	   `applied` ⇒ 回滚产物再喂回滚时 targets=0（防二次回滚）
//	⑤ dry-run 的 status 闭集（planned / skipped / conflict）—— 全写 planned
//	   会让 CSV 行数与摘要的 `planned=133 skippedMissing=17` 对不上（QA-R4-03）
//
// 退出码与"真的写库"那半边只能在 47 上验（本机编不了 cmd/ongrid：onnxruntime cgo）。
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

// TestRestageSubcommandIsDistinct：新子命令名不能与既有两个撞（撞了就是"悄悄
// 改了 recode 的行为"，docs/21 R-7）。
func TestRestageSubcommandIsDistinct(t *testing.T) {
	if restageSubcommand == recodeSubcommand || restageSubcommand == codeMetaSubcommand {
		t.Fatalf("子命令名撞了：restage=%q recode=%q codeMeta=%q",
			restageSubcommand, recodeSubcommand, codeMetaSubcommand)
	}
	if restageSubcommand != "restage-province-codes" {
		t.Errorf("restageSubcommand = %q, want restage-province-codes（Runbook 按这个名字写）",
			restageSubcommand)
	}
	// 缺省 --out 的文件名要带得上子命令名里那一段（操作者靠它认文件）。
	ts := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	if got, want := defaultRestageOutPath(ts),
		"./restage-province-codes-20261219T000000Z.csv"; got != want {
		t.Errorf("defaultRestageOutPath = %q, want %q", got, want)
	}
}

// TestParseRestageFlagsDefaults：缺省必须是 dry-run（误 apply 的代价是标签上的码）。
func TestParseRestageFlagsDefaults(t *testing.T) {
	o, err := parseRestageFlags([]string{"--site-az-map=site-az.csv"})
	if err != nil {
		t.Fatalf("parseRestageFlags: %v", err)
	}
	if !o.DryRun || o.Apply {
		t.Errorf("缺省 DryRun=%v Apply=%v, want true/false（缺省即 dry-run）", o.DryRun, o.Apply)
	}
	if o.Batch != restageDefaultBatch {
		t.Errorf("缺省 batch = %d, want %d", o.Batch, restageDefaultBatch)
	}
	if o.Timeout != restageDefaultTimeout {
		t.Errorf("缺省 timeout = %v, want %v", o.Timeout, restageDefaultTimeout)
	}
	if o.Actor != "system" {
		t.Errorf("缺省 actor = %q, want system", o.Actor)
	}
	if o.Limit != 0 || o.Dom != "" || o.Rollback != "" {
		t.Errorf("缺省 limit/dom/rollback = %d/%q/%q, want 0/\"\"/\"\"", o.Limit, o.Dom, o.Rollback)
	}
	if o.SiteAZMap != "site-az.csv" {
		t.Errorf("site-az-map = %q, want site-az.csv", o.SiteAZMap)
	}
	// 缺省 --out 形如 ./restage-province-codes-<UTC 时间>.csv。
	if !strings.HasPrefix(o.Out, "./"+restageSubcommand+"-") || !strings.HasSuffix(o.Out, ".csv") {
		t.Errorf("缺省 out = %q, want ./%s-<UTC>.csv", o.Out, restageSubcommand)
	}
}

// TestParseRestageFlagsApply：--apply 是唯一能写库的开关。
func TestParseRestageFlagsApply(t *testing.T) {
	o, err := parseRestageFlags([]string{"--apply", "--site-az-map=map.csv"})
	if err != nil {
		t.Fatalf("parseRestageFlags(--apply): %v", err)
	}
	if o.DryRun || !o.Apply {
		t.Errorf("--apply ⇒ DryRun=%v Apply=%v, want false/true", o.DryRun, o.Apply)
	}
	o, err = parseRestageFlags([]string{"--dry-run", "--site-az-map=map.csv"})
	if err != nil {
		t.Fatalf("parseRestageFlags(--dry-run): %v", err)
	}
	if !o.DryRun || o.Apply {
		t.Errorf("--dry-run ⇒ DryRun=%v Apply=%v, want true/false", o.DryRun, o.Apply)
	}
}

// TestParseRestageFlagsRejectsConflicts：参数冲突一律报错，不静默挑一个。
func TestParseRestageFlagsRejectsConflicts(t *testing.T) {
	cases := []struct {
		name string
		args []string
	}{
		// 位置段只从映射表来：没有它连 dry-run 都跑不了（不是"全落 skippedNoMapping"）。
		{"缺 --site-az-map", []string{"--dry-run"}},
		{"缺 --site-az-map（apply）", []string{"--apply"}},
		{"--site-az-map 空白", []string{"--site-az-map=   "}},
		{"--apply 与 --dry-run 同时给", []string{"--apply", "--dry-run", "--site-az-map=m.csv"}},
		{"--batch 0", []string{"--batch", "0", "--site-az-map=m.csv"}},
		{"--batch 1001", []string{"--batch", "1001", "--site-az-map=m.csv"}},
		{"--rollback 与 --apply 互斥", []string{"--rollback", "x.csv", "--apply"}},
		{"--rollback 与 --dry-run 互斥", []string{"--rollback", "x.csv", "--dry-run"}},
		{"--limit 为负", []string{"--limit", "-1", "--site-az-map=m.csv"}},
		{"--timeout 非正", []string{"--timeout", "0s", "--site-az-map=m.csv"}},
		{"--actor 空白", []string{"--actor", "   ", "--site-az-map=m.csv"}},
		{"多余的位置参数", []string{"extra", "--site-az-map=m.csv"}},
		{"不认识的 flag", []string{"--nope"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := parseRestageFlags(c.args); err == nil {
				t.Fatalf("parseRestageFlags(%v) = nil error, want 参数错误", c.args)
			}
		})
	}
}

// TestParseRestageFlagsPassThrough：其余 flags 原样带过。
func TestParseRestageFlagsPassThrough(t *testing.T) {
	o, err := parseRestageFlags([]string{
		"--site-az-map=/tmp/site-az.csv", "--batch=500", "--dom=dom:2", "--limit=10",
		"--out=/tmp/x.csv", "--actor=ops@example.test", "--timeout=30s",
	})
	if err != nil {
		t.Fatalf("parseRestageFlags: %v", err)
	}
	if o.SiteAZMap != "/tmp/site-az.csv" || o.Batch != 500 || o.Dom != "dom:2" ||
		o.Limit != 10 || o.Out != "/tmp/x.csv" || o.Actor != "ops@example.test" ||
		o.Timeout != 30*time.Second {
		t.Errorf("解析结果 = %+v", o)
	}
	// 回滚档：不需要 --site-az-map（要换回什么写在 CSV 里）。
	rb, err := parseRestageFlags([]string{"--rollback=out.csv", "--batch=1"})
	if err != nil {
		t.Fatalf("parseRestageFlags(--rollback): %v", err)
	}
	if rb.Rollback != "out.csv" || rb.Batch != 1 {
		t.Errorf("回滚档解析结果 = %+v", rb)
	}
	// 回滚档带了映射表也是合法（审计 payload 的 map 会记它）。
	rb2, err := parseRestageFlags([]string{"--rollback=out.csv", "--site-az-map=m.csv"})
	if err != nil {
		t.Fatalf("parseRestageFlags(--rollback + map): %v", err)
	}
	if rb2.SiteAZMap != "m.csv" {
		t.Errorf("回滚档 site-az-map = %q, want m.csv", rb2.SiteAZMap)
	}
}

// TestParseSiteAZMapRecords：`--site-az-map` 的解析口径（含表头/归一/报错）。
func TestParseSiteAZMapRecords(t *testing.T) {
	t.Run("带表头", func(t *testing.T) {
		m, err := parseSiteAZMapRecords([][]string{
			{"site_code", "az_code"},
			{"ACC-1216-TUN", "AZ0599"},
			{"ACC-A-SITE-LN01", "AZ0351"},
		})
		if err != nil {
			t.Fatalf("parseSiteAZMapRecords: %v", err)
		}
		if len(m) != 2 || m["ACC-1216-TUN"] != "AZ0599" || m["ACC-A-SITE-LN01"] != "AZ0351" {
			t.Errorf("映射 = %v", m)
		}
	})
	t.Run("无表头", func(t *testing.T) {
		m, err := parseSiteAZMapRecords([][]string{{"ACC-1216-TUN", "AZ0599"}})
		if err != nil {
			t.Fatalf("parseSiteAZMapRecords: %v", err)
		}
		if m["ACC-1216-TUN"] != "AZ0599" {
			t.Errorf("映射 = %v", m)
		}
	})
	t.Run("表头大小写与空白", func(t *testing.T) {
		if _, err := parseSiteAZMapRecords([][]string{
			{" Site_Code ", "AZ_CODE "}, {"acc-1216-tun", "AZ0599"},
		}); err != nil {
			t.Fatalf("表头该大小写不敏感：%v", err)
		}
	})
	t.Run("site_code 大写归一", func(t *testing.T) {
		m, err := parseSiteAZMapRecords([][]string{{"  acc-1216-tun  ", "AZ0599"}})
		if err != nil {
			t.Fatalf("parseSiteAZMapRecords: %v", err)
		}
		if m["ACC-1216-TUN"] != "AZ0599" {
			t.Errorf("归一后的映射 = %v（site_code 必须 trim + 大写归一）", m)
		}
	})
	t.Run("共码是预期的", func(t *testing.T) {
		// 4 个隧道站共用 AZ0599（docs/21 Q-02 已答）—— 不许当重复行报错。
		m, err := parseSiteAZMapRecords([][]string{
			{"ACC-A-SITE-TN01", "AZ0599"}, {"ACC-B-TUN1", "AZ0599"},
			{"ACC-C-SITE-01", "AZ0599"}, {"ACC-1216-TUN", "AZ0599"},
		})
		if err != nil {
			t.Fatalf("多站共用同一个 AZ 码被判成重复了：%v", err)
		}
		if len(m) != 4 {
			t.Errorf("映射 = %d 条, want 4", len(m))
		}
	})
	t.Run("空行与 BOM", func(t *testing.T) {
		m, err := parseSiteAZMapRecords([][]string{
			{"\ufeffsite_code", "az_code"},
			{"", ""},
			{"ACC-1216-TUN", "AZ0599"},
			{"   ", "  "},
		})
		if err != nil {
			t.Fatalf("parseSiteAZMapRecords: %v", err)
		}
		if len(m) != 1 {
			t.Errorf("映射 = %v, want 1 条（空行跳过）", m)
		}
	})
	t.Run("报错的四种", func(t *testing.T) {
		cases := []struct {
			name string
			recs [][]string
		}{
			{"az_code 形态非法（站点码形态）", [][]string{{"ACC-1216-TUN", "ACC-1216-TUN"}}},
			{"az_code 8 位（Q-01 前的错形态）", [][]string{{"ACC-1216-TUN", "AZ011401"}}},
			{"az_code 小写不算合法", [][]string{{"ACC-1216-TUN", "az0599"}}},
			{"site_code 重复", [][]string{{"ACC-1216-TUN", "AZ0599"}, {"acc-1216-tun", "AZ0399"}}},
			{"列数不对", [][]string{{"ACC-1216-TUN", "AZ0599", "extra"}}},
			{"只有一列", [][]string{{"ACC-1216-TUN"}}},
			{"site_code 为空", [][]string{{"", "AZ0599"}}},
			{"整表为空", [][]string{{"site_code", "az_code"}}},
			{"没有任何记录", nil},
		}
		for _, c := range cases {
			if _, err := parseSiteAZMapRecords(c.recs); err == nil {
				t.Errorf("%s：parseSiteAZMapRecords(%v) = nil error, want 报错（坏映射要退 1，不能跑到一半）",
					c.name, c.recs)
			}
		}
	})
}

// TestLoadSiteAZMap：读文件 + 校验（读不到不是"空表"）。
func TestLoadSiteAZMap(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "site-az.csv")
	if err := os.WriteFile(good,
		[]byte("site_code,az_code\nACC-1216-TUN,AZ0599\nACC-A-SITE-LN01,AZ0351\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	m, err := loadSiteAZMap(good)
	if err != nil {
		t.Fatalf("loadSiteAZMap: %v", err)
	}
	if len(m) != 2 || m["ACC-A-SITE-LN01"] != "AZ0351" {
		t.Errorf("映射 = %v", m)
	}
	// 坏内容 → 报错（不是空映射：空映射会让 150 行全落 skippedNoMapping 还"看起来正常"）。
	bad := filepath.Join(dir, "bad.csv")
	if err := os.WriteFile(bad, []byte("site_code,az_code\nACC-1216-TUN,NOPE\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := loadSiteAZMap(bad); err == nil {
		t.Fatal("非法 az_code 时 loadSiteAZMap 应报错")
	}
	if _, err := loadSiteAZMap(filepath.Join(dir, "nope.csv")); err == nil {
		t.Fatal("文件不存在时 loadSiteAZMap 应报错")
	}
}

// TestRestagePositionOf：查表（**绝不回落成行上旧的位置码**）。
func TestRestagePositionOf(t *testing.T) {
	posOf := restagePositionOf(map[string]string{"ACC-1216-TUN": "AZ0599"})
	// 站点在表里 → 映射值（大小写/空白归一后查表）。
	if az, reason := posOf(&mechopsmodel.Resource{SiteCode: " acc-1216-tun ", EquipPositionCode: "ACC-1216-TUN"}); az != "AZ0599" || reason != "" {
		t.Errorf("posOf = (%q, %q), want (AZ0599, \"\")", az, reason)
	}
	// 站点不在表里 → 空串 + no_mapping（哪怕行上有合法的旧位置码）。
	if az, reason := posOf(&mechopsmodel.Resource{SiteCode: "ST-C01", EquipPositionCode: "ACC-1216-TUN"}); az != "" || reason != bizmechops.RestageReasonNoMapping {
		t.Errorf("posOf(无映射) = (%q, %q), want (\"\", %q)", az, reason, bizmechops.RestageReasonNoMapping)
	}
	// 站点为空 / nil 行。
	if az, _ := posOf(&mechopsmodel.Resource{SiteCode: "  ", EquipPositionCode: "ACC-1216-TUN"}); az != "" {
		t.Errorf("空 site_code 给了 %q, want 空", az)
	}
	if az, _ := posOf(nil); az != "" {
		t.Errorf("nil 行给了 %q, want 空", az)
	}
}

// TestRestageCSVWriterCreatesDirAndRoundTrips：父目录不存在时**创建**，10 列往返一致。
func TestRestageCSVWriterCreatesDirAndRoundTrips(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nested", "deep", restageSubcommand+".csv")
	w, err := newRestageCSVWriter(path)
	if err != nil {
		t.Fatalf("newRestageCSVWriter: %v", err)
	}
	rows := []restageCSVRow{
		{ID: 12, Dom: "dom:2", ResourceType: "tunnel_device", SiteCode: "ACC-1216-TUN",
			OldPositionCode: "ACC-1216-TUN", NewPositionCode: "AZ0599",
			OldCode: "XT5-SB010-ACC-1216-TUN-0004", NewCode: "XT5-SB010-AZ0599-0008",
			Status: restageStatusApplied},
		{ID: 13, Dom: "dom:2", ResourceType: "tunnel_device", SiteCode: "ST-C01",
			OldPositionCode: "ST-C01", OldCode: "XT5-SB010-ST-C01-0001",
			Status: restageStatusSkipped, Reason: bizmechops.RestageReasonNoMapping},
		{ID: 14, Dom: "dom:2", ResourceType: "tunnel_device", SiteCode: "ACC-B-TUN1",
			OldPositionCode: "ACC-B-TUN1", NewPositionCode: "AZ0599",
			OldCode: "XT5-SB010-ACC-B-TUN1-0001", NewCode: "XT5-SB010-AZ0599-0009",
			Status: restageStatusConflict, Reason: recodeReasonCASMiss},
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
	got, err := readRestageCSV(path)
	if err != nil {
		t.Fatalf("readRestageCSV: %v", err)
	}
	if len(got) != len(rows) {
		t.Fatalf("读回 %d 行, want %d（表头不算行）", len(got), len(rows))
	}
	for i := range rows {
		if got[i] != rows[i] {
			t.Errorf("第 %d 行往返不一致：\n got=%+v\nwant=%+v", i, got[i], rows[i])
		}
	}
	// 表头必须**恰好**是 Runbook 里那 10 列（顺序即列序）。
	wantHeader := "id,dom,resource_type,site_code,old_position_code,new_position_code,old_code,new_code,status,reason"
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read file: %v", err)
	}
	if first := strings.SplitN(strings.TrimPrefix(string(raw), "\ufeff"), "\n", 2)[0]; strings.TrimRight(first, "\r") != wantHeader {
		t.Errorf("表头 = %q, want %q", first, wantHeader)
	}
}

// TestReadRestageCSVNeedsColumns：缺列要报错（回滚拿错文件必须当场停）。
func TestReadRestageCSVNeedsColumns(t *testing.T) {
	dir := t.TempDir()
	// 拿 recode 的 CSV（7 列，没有位置码列）去回滚 restage：必须报错，不能默默回滚 0 行。
	path := filepath.Join(dir, "recode.csv")
	if err := os.WriteFile(path,
		[]byte("id,dom,resource_type,old_code,new_code,status,reason\n1,dom:1,tunnel_device,A,B,applied,\n"),
		0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := readRestageCSV(path); err == nil {
		t.Fatal("缺 old_position_code/new_position_code 列时 readRestageCSV 应报错（位置码还原不了）")
	}
	if _, err := readRestageCSV(filepath.Join(dir, "nope.csv")); err == nil {
		t.Fatal("文件不存在时 readRestageCSV 应报错")
	}
	empty := filepath.Join(dir, "empty.csv")
	if err := os.WriteFile(empty, nil, 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := readRestageCSV(empty); err == nil {
		t.Fatal("空文件时 readRestageCSV 应报错")
	}
}

// TestRestageRollbackTargetsOnlyApplied：`--rollback` **只消费** `status=applied`。
//
// O-R5-1（QA-R4-04 同源）：回滚产物的成功行写的是 `reverted`，所以拿回滚产物
// 再喂一次 `--rollback` 时 targets 必须是 0 —— 调用方走"没有可回滚的内容"分支
// （rc=0、DB 不动）。
func TestRestageRollbackTargetsOnlyApplied(t *testing.T) {
	rows := []restageCSVRow{
		// 唯一可回滚：正向 apply 落库过的行（new_* 是当前库里的值 = 反向 CAS 的谓词）。
		{ID: 1, Dom: "dom:1", ResourceType: "tunnel_device", SiteCode: "ACC-1216-TUN",
			OldPositionCode: "ACC-1216-TUN", NewPositionCode: "AZ0599",
			OldCode: "XT5-SB010-ACC-1216-TUN-0004", NewCode: "XT5-SB010-AZ0599-0001",
			Status: restageStatusApplied},
		// dry-run 的 planned：没写库。
		{ID: 2, Status: restageStatusPlanned, OldPositionCode: "ACC-B-TUN1",
			NewPositionCode: "AZ0599", OldCode: "A", NewCode: "B"},
		// skipped：没改成。
		{ID: 3, Status: restageStatusSkipped, Reason: bizmechops.RestageReasonMissingMeta},
		// conflict（reserved / cas_miss / duplicate）：没改成。
		{ID: 4, Status: restageStatusConflict, Reason: recodeReasonReserved},
		{ID: 5, Status: restageStatusConflict, Reason: recodeReasonCASMiss},
		{ID: 6, Status: restageStatusConflict, Reason: recodeReasonDuplicate},
		// 上一轮回滚的产物（old/new 已互换）：绝不能被二次回滚。
		{ID: 7, OldPositionCode: "AZ0599", NewPositionCode: "ACC-1216-TUN",
			OldCode: "XT5-SB010-AZ0599-0001", NewCode: "XT5-SB010-ACC-1216-TUN-0004",
			Status: restageStatusReverted},
		// applied 但谓词缺一半（CSV 被人手改过）→ 不进 targets（空串谓词不是"匹配不到"）。
		{ID: 8, Status: restageStatusApplied, OldCode: "A", NewCode: "B",
			OldPositionCode: "ACC-C-SITE-01"},
		{ID: 9, Status: restageStatusApplied, NewPositionCode: "AZ0599",
			OldCode: "A", NewCode: ""},
		// status 为空/手改过的值（"applied " 多一个空格）：不认。
		{ID: 10, Status: ""},
		{ID: 11, Status: "applied "},
	}
	targets := restageRollbackTargets(rows)
	if len(targets) != 1 || targets[0].ID != 1 {
		t.Fatalf("targets = %v, want 只有 id=1（只有 status=applied 且 new_* 齐全的行可回滚）",
			restageRowIDs(targets))
	}
	// status 闭集：reverted 与 applied 必须是两个不同的词。
	if restageStatusReverted == restageStatusApplied {
		t.Error("restageStatusReverted 与 restageStatusApplied 撞名")
	}
	if restageStatusReverted != "reverted" {
		t.Errorf("restageStatusReverted = %q, want reverted（与 T-66c / recode 同词）", restageStatusReverted)
	}
	// 闭集五档逐字。
	for _, c := range []struct{ got, want string }{
		{restageStatusPlanned, "planned"}, {restageStatusApplied, "applied"},
		{restageStatusSkipped, "skipped"}, {restageStatusConflict, "conflict"},
		{restageStatusReverted, "reverted"},
	} {
		if c.got != c.want {
			t.Errorf("status 闭集漂了：%q, want %q", c.got, c.want)
		}
	}
	// 空输入不该变成"全部可回滚"（nil 切片上做 filter 的经典坑）。
	if got := restageRollbackTargets(nil); len(got) != 0 {
		t.Errorf("空 CSV ⇒ targets = %v, want 空", restageRowIDs(got))
	}
}

// restageRowIDs 抽出回滚目标的 id，用于报错时看清是哪几行。
func restageRowIDs(rows []restageCSVRow) []uint64 {
	ids := make([]uint64, 0, len(rows))
	for _, r := range rows {
		ids = append(ids, r.ID)
	}
	return ids
}

// TestRestageRollbackOutputNotReconsumable：把"回滚产物"落盘再读回，走一遍真实的
// CSV 往返 —— 成功行是 reverted、位置码与主码成对互换，且 targets=0。
func TestRestageRollbackOutputNotReconsumable(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, restageSubcommand+"-rollback.csv")
	w, err := newRestageCSVWriter(path)
	if err != nil {
		t.Fatalf("newRestageCSVWriter: %v", err)
	}
	// runRestageRollback 成功分支写出的行就是这个形状（"旧"是当前挂着的 AZ 那一组，
	// "新"是换回去的 ACC 那一组；status=reverted）。该分支要连 DB 才能跑到，本机只钉形状。
	rows := []restageCSVRow{
		{ID: 12, Dom: "dom:2", ResourceType: "tunnel_device", SiteCode: "ACC-1216-TUN",
			OldPositionCode: "AZ0599", NewPositionCode: "ACC-1216-TUN",
			OldCode: "XT5-SB010-AZ0599-0001", NewCode: "XT5-SB010-ACC-1216-TUN-0004",
			Status: restageStatusReverted},
		// 回滚时的 cas_miss 行仍是 conflict + reason。
		{ID: 13, Dom: "dom:2", ResourceType: "tunnel_device", SiteCode: "ACC-B-TUN1",
			OldPositionCode: "AZ0599", NewPositionCode: "ACC-B-TUN1",
			OldCode: "XT5-SB010-AZ0599-0002", NewCode: "XT5-SB010-ACC-B-TUN1-0001",
			Status: restageStatusConflict, Reason: recodeReasonCASMiss},
	}
	for _, r := range rows {
		if err := w.write(r); err != nil {
			t.Fatalf("write row: %v", err)
		}
	}
	if err := w.closeErr(); err != nil {
		t.Fatalf("closeErr: %v", err)
	}
	got, err := readRestageCSV(path)
	if err != nil {
		t.Fatalf("readRestageCSV: %v", err)
	}
	if len(got) != len(rows) {
		t.Fatalf("读回 %d 行, want %d", len(got), len(rows))
	}
	for i, r := range got {
		if r != rows[i] {
			t.Errorf("第 %d 行往返不一致：\n got=%+v\nwant=%+v", i, r, rows[i])
		}
	}
	// 关键断言：回滚产物再喂回滚 ⇒ targets=0 ⇒ "没有可回滚的内容"（rc=0、DB 不动）。
	if targets := restageRollbackTargets(got); len(targets) != 0 {
		t.Errorf("回滚产物再喂回滚 ⇒ targets = %v, want 空（防二次回滚）", restageRowIDs(targets))
	}
	// 对照组：同一份 CSV 里追加一行 applied → 只有它被认（证明上面的 0 不是 filter 失灵）。
	got = append(got, restageCSVRow{ID: 99, Status: restageStatusApplied,
		OldPositionCode: "ACC-1216-TUN", NewPositionCode: "AZ0599",
		OldCode: "XT5-SB010-ACC-1216-TUN-0004", NewCode: "XT5-SB010-AZ0599-0099"})
	if targets := restageRollbackTargets(got); len(targets) != 1 || targets[0].ID != 99 {
		t.Errorf("对照组 targets = %v, want 只有 id=99", restageRowIDs(targets))
	}
}

// TestRestageDryRunRow：dry-run 的 status 闭集。
//
// 全写 planned 的话 47 上 dry-run 的 CSV 会是 150 行 planned / 0 skipped，与同一份
// 摘要里的 `planned=133 skippedMissing=17` 直接对不上（T-66c 的 QA-R4-03 同款）。
func TestRestageDryRunRow(t *testing.T) {
	reserved := map[string]struct{}{"XT5-SB010-AZ0599-0007": {}}
	planned := bizmechops.PositionRestagePlanRow{
		ResourceID: 1, SiteCode: "ACC-1216-TUN", OldPositionCode: "ACC-1216-TUN",
		NewPositionCode: "AZ0599", OldCode: "XT5-SB010-ACC-1216-TUN-0004",
		NewCode: "XT5-SB010-AZ0599-0008",
	}
	if got := restageDryRunRow(planned, reserved); got.Status != restageStatusPlanned || got.Reason != "" {
		t.Errorf("要改的行 ⇒ %q/%q, want planned/\"\"", got.Status, got.Reason)
	}
	// 目标码被占（含软删行占的号）→ conflict + reserved_by_soft_deleted。
	taken := planned
	taken.NewCode = "XT5-SB010-AZ0599-0007"
	if got := restageDryRunRow(taken, reserved); got.Status != restageStatusConflict ||
		got.Reason != recodeReasonReserved {
		t.Errorf("被占的行 ⇒ %q/%q, want conflict/%s", got.Status, got.Reason, recodeReasonReserved)
	}
	// 跳过行 → skipped + 各自的原因（原样透传 biz 的 reason）。
	for _, reason := range []string{
		bizmechops.RestageReasonAlreadyTarget, bizmechops.RestageReasonNoMapping,
		bizmechops.RestageReasonMissingMeta, bizmechops.RestageReasonSeqExhausted,
	} {
		skip := bizmechops.PositionRestagePlanRow{ResourceID: 2, Skip: true, Reason: reason}
		got := restageDryRunRow(skip, reserved)
		if got.Status != restageStatusSkipped || got.Reason != reason {
			t.Errorf("跳过行(%s) ⇒ %q/%q, want skipped/%s", reason, got.Status, got.Reason, reason)
		}
		if got.NewCode != "" {
			t.Errorf("跳过行不该带 new_code = %q", got.NewCode)
		}
	}
	// apply 档的 noop 判定：跳过与被占都不进 CAS 批次。
	if _, noop := restageNoopRow(bizmechops.PositionRestagePlanRow{Skip: true}, reserved); !noop {
		t.Error("跳过行必须不进 CAS 批次")
	}
	if _, noop := restageNoopRow(taken, reserved); !noop {
		t.Error("目标码被占的行必须不进 CAS 批次")
	}
	if _, noop := restageNoopRow(planned, reserved); noop {
		t.Error("要改的行必须进 CAS 批次")
	}
}

// TestFormatRestageRunSummary：摘要字段齐全（dry-run 与 apply 同一份口径）。
func TestFormatRestageRunSummary(t *testing.T) {
	rows := []*mechopsmodel.Resource{
		{ID: 1, ResourceType: "tunnel_device", Dom: "dom:2", SiteCode: "ACC-1216-TUN",
			ResourceCode: "XT5-SB010-ACC-1216-TUN-0004"},
		{ID: 2, ResourceType: "custom_type", Dom: "dom:2", SiteCode: "ACC-1216-TUN",
			ResourceCode: "OLD-2"},
	}
	plan := []bizmechops.PositionRestagePlanRow{
		{ResourceID: 1, Dom: "dom:2", SiteCode: "ACC-1216-TUN",
			OldPositionCode: "ACC-1216-TUN", NewPositionCode: "AZ0599",
			OldCode: "XT5-SB010-ACC-1216-TUN-0004", NewCode: "XT5-SB010-AZ0599-0001"},
		{ResourceID: 2, Dom: "dom:2", Skip: true, Reason: bizmechops.RestageReasonMissingMeta},
	}
	out := formatRestageRunSummary("dry-run", restageOptions{Out: "./out.csv"}, rows, plan, 0, 0, 0, 1, 0)
	for _, want := range []string{
		"restage-province-codes: dry-run",
		// 47 的那一行数字形状（docs/21 §4.3）：planned=1 / skippedMissing=1 / conflicts=0。
		"total=2 planned=1 applied=0 skippedExisting=0 skippedMissing=1 skippedNoMapping=0 conflicts=0",
		"by_prefix:",
		"XT5-SB010-AZ0599- 1 (0001-0001)",
		"by_resource_type:",
		"tunnel_device 1",
		// custom_type 不在系统码映射表里 → 进 unmapped_types（诊断用）。
		"unmapped_types: custom_type",
		"id=1 dom=dom:2 site=ACC-1216-TUN XT5-SB010-ACC-1216-TUN-0004 -> XT5-SB010-AZ0599-0001 (pos=AZ0599)",
		"out: ./out.csv",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("摘要里缺少 %q：\n%s", want, out)
		}
	}
	// apply 档的 mode 行必须不同（否则两次运行的日志分不出哪次真的写了库）。
	applied := formatRestageRunSummary("apply", restageOptions{Out: "./out.csv"}, rows, plan, 1, 0, 0, 1, 0)
	if !strings.HasPrefix(applied, "restage-province-codes: apply") {
		t.Errorf("apply 摘要首行 = %q", strings.SplitN(applied, "\n", 2)[0])
	}
	if !strings.Contains(applied, "applied=1") {
		t.Errorf("apply 摘要里没有 applied=1：\n%s", applied)
	}
	// 样例不该含跳过行（跳过行没有 new_code）。
	if strings.Contains(out, "id=2 ") {
		t.Errorf("摘要样例里出现了跳过行：\n%s", out)
	}
}
