package main

// ---------------------------------------------------------------------------
// T-66c：存量设备补齐 `equip_name_code` / `equip_position_code`
// —— `/ongrid backfill-code-meta`
//
// 形态与 T-66b 的 `recode-province-codes` 完全并列：**子命令**（复用现有
// 二进制，不加镜像步骤、不加 Dockerfile 层），拦截点在 main()（WorkerArg 与
// recodeSubcommand 之后、run() 之前）。
//
// 它补的是 T-66b 的前置条件：`recode-province-codes` 的 47 dry-run 实测
// `planned=0 skippedMissing=150`，根因是 150 行存量入库时没赋两列
// （PlanProvinceCodeAssignments 判定"缺段"）。本命令把两列按 docs/18 的
// 业务口径补上，并把所需条目落成 equ_name v2 / equ_position v2。
//
// 部署内跑法：
//
//	docker compose exec ongrid /ongrid backfill-code-meta --dry-run --out=/tmp/meta.csv
//	docker compose exec ongrid /ongrid backfill-code-meta --apply --out=/tmp/meta.csv
//
// 八条纪律（改这个文件之前先读，每条都对应一次踩过的坑）：
//
//  1. **默认 dry-run**，只有 `--apply` 能写库。写下去的是贴在设备台账上的
//     两列登记信息，误 apply 的后果是"这批设备被登记成别的类型"。
//  2. **不开 bootstrapStorage**：它跑 27 个 migration + 各 BC 的种子/修复。
//     维护命令只 `config.Load() → dbx.Open()`（与 recode 同）。
//  3. **先字典、后补码**：补出来的码必须在字典里，否则提交/审批路径的
//     `code_dict_missing` 会把它们判成"字典不认的码"。字典走**版本追加**
//     （EnsureCodeDictEntries，幂等、立即生效）。
//  4. **只写三列**（equip_name_code / equip_position_code / equip_position），
//     `updated_at` / `resource_code` / `legacy_code` / `code_state` /
//     `lifecycle_state` / `labels_json` 一律不动，**不写 asset_changes**。
//     逐行 CAS 不套事务。
//  5. **每批 1 行审计**（`mechops_code_meta_backfill`）；审计写失败立即 exit 2
//     —— 补码而无留痕是这张审计表存在的理由。字典追加也各写 1 行（同一个
//     action，payload 带 `phase=dict`）：字典条目**撤不掉**，留痕更要紧。
//  6. **摘要写 stderr**：stdout 被 GORM 的 SQL logger 占着；机器可读的只有
//     `--out` 那个 CSV（逐行 flush：中断时它必须已经写到断点）。
//  7. **退出码**：0 完成且无冲突；2 完成但有冲突 / 回滚有 cas_miss / 审计失败；
//     1 参数、DB 或取数失败。
//  8. **不猜值**：分类器判不到的行留在 CSV 里 `status=skipped reason=no_rule`
//     （进整改清单），绝不写一个"看起来合理"的码。
// ---------------------------------------------------------------------------

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"gorm.io/gorm"

	bizmechops "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	auditstore "github.com/ongridio/ongrid/internal/manager/data/audit/store"
	mechopsdata "github.com/ongridio/ongrid/internal/manager/data/mechops/store"
	auditmodel "github.com/ongridio/ongrid/internal/manager/model/audit"
	mechopsmodel "github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/auditctx"
	"github.com/ongridio/ongrid/internal/pkg/errs"
	"github.com/ongridio/ongrid/internal/pkg/logger"
)

// codeMetaSubcommand 是子命令名（main.go 里按它拦截）。
const codeMetaSubcommand = "backfill-code-meta"

const (
	// codeMetaDefaultBatch 是落库/审计的默认批大小（理由同 recode：200 行一批锁的
	// 是一小段主键区间，同时把审计行数控制在"可读"的量级）。
	codeMetaDefaultBatch = 200
	// codeMetaMinBatch / codeMetaMaxBatch 是 --batch 的合法区间（越界报错，不归一）。
	codeMetaMinBatch = 1
	codeMetaMaxBatch = 1000
	// codeMetaDefaultTimeout 是整个跑批的 ctx 上限。
	codeMetaDefaultTimeout = 10 * time.Minute
	// codeMetaSampleRows 是摘要里打多少行样例。
	codeMetaSampleRows = 20
	// codeMetaOutTimeLayout 是默认 --out 文件名里的 UTC 时间戳。
	codeMetaOutTimeLayout = "20060102T150405Z"
)

// 退出码（与 recode 一致）。
const (
	codeMetaExitOK       = 0
	codeMetaExitFatal    = 1 // 参数 / DB / 取数 / 字典或规划失败
	codeMetaExitConflict = 2 // 跑完但有冲突（或回滚有 cas_miss / 审计写失败）
)

// CSV 的 status 取值（闭集）。
//
// 与 recode 的差别：这里多两档 —— `skipped`（分类器判不到 / 位置码派生不出来）
// 与 `reverted`（回滚成功；docs/17 的口径，QA-R4-04 之前错写成了 applied）。
// 跳过行**不落库**，但要进 CSV —— 不然"为什么 150 行只补了 133 行"要靠人猜。
//
// ⚠️ `reverted` 只出现在 `--rollback` 产出的那份 CSV 里；`--rollback` **只认**
// `status=applied` 的输入行（回滚产出的 CSV 再拿去回滚会因为没有 applied 行而
// 直接报"没有可回滚的内容"—— 这是刻意的，回滚不该能被回滚成第三种状态）。
const (
	codeMetaStatusPlanned  = "planned"
	codeMetaStatusApplied  = "applied"
	codeMetaStatusSkipped  = "skipped"
	codeMetaStatusConflict = "conflict"
	codeMetaStatusReverted = "reverted"
)

// codeMetaCSVHeader 是 --out 的列（顺序即列序；rollback 按列名读，不按位置）。
//
// 两列 `old_*` 留着是有用的：半填行（某一列本来就有值）落库后 `new_*` 等于
// 那一列的旧值，回滚时也只能清"原本是空"的列 —— 见 rollbackCodeMetaTargets。
var codeMetaCSVHeader = []string{
	"id", "dom", "resource_type", "name", "site_code",
	"old_equ_name_code", "new_equ_name_code",
	"old_equ_position_code", "new_equ_position_code",
	"rule", "status", "reason",
}

// codeMetaOptions 是解析后的 flags。
type codeMetaOptions struct {
	DryRun   bool
	Apply    bool
	Batch    int
	Dom      string
	Limit    int
	Out      string
	Rollback string
	Actor    string
	Timeout  time.Duration
}

// codeMetaCSVRow 是 --out 里的一行（也是 rollback 的输入行）。
type codeMetaCSVRow struct {
	ID           uint64
	Dom          string
	ResourceType string
	Name         string
	SiteCode     string
	OldNameCode  string
	NewNameCode  string
	OldPosCode   string
	NewPosCode   string
	Rule         string
	Status       string
	Reason       string
}

// codeMetaDictSpec 是"要追加的一版字典"（条目 + remark）。
type codeMetaDictSpec struct {
	DictType string
	Remark   string
	Entries  []bizmechops.DictEntry
}

// ---------------------------------------------------------------------------
// flags
// ---------------------------------------------------------------------------

// parseCodeMetaFlags 解析并校验 flags（纯函数，便于单测：不碰 DB、不碰 os.Args）。
func parseCodeMetaFlags(args []string) (codeMetaOptions, error) {
	fs := flag.NewFlagSet(codeMetaSubcommand, flag.ContinueOnError)
	// 参数错误由本函数往 stderr 打一行说明；flag 包的 usage 噪声会混进摘要。
	fs.SetOutput(io.Discard)
	dryRun := fs.Bool("dry-run", true, "只规划不写库（缺省即此档）")
	apply := fs.Bool("apply", false, "真正写库（唯一能写库的开关）")
	batch := fs.Int("batch", codeMetaDefaultBatch, "落库/审计的批大小（1..1000）")
	dom := fs.String("dom", "", "只处理该中心（形如 dom:2）；空 = 全部")
	limit := fs.Int("limit", 0, "只取 id 最小的 N 行做试跑；0 = 不限")
	out := fs.String("out", "", "逐行 old→new 映射 CSV 路径（缺省 ./backfill-code-meta-<UTC>.csv）")
	rollback := fs.String("rollback", "", "按给定 CSV 反向回滚（与 --apply / --dry-run 互斥）")
	actor := fs.String("actor", "system", "写进 audit_logs.user_email / 字典版本 owner")
	timeout := fs.Duration("timeout", codeMetaDefaultTimeout, "整个跑批的 ctx 上限")
	if err := fs.Parse(args); err != nil {
		return codeMetaOptions{}, fmt.Errorf("%s: %w", codeMetaSubcommand, err)
	}
	if fs.NArg() > 0 {
		return codeMetaOptions{}, fmt.Errorf("%s: unexpected argument %q", codeMetaSubcommand, fs.Arg(0))
	}
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })

	// `--apply --dry-run` 同时给：报错而不是"apply 赢"。缺省就是 dry-run，
	// 同时给这两个说明操作者在猜哪个开关生效 —— 这种时候最安全的答案是停下来。
	if *apply && set["dry-run"] {
		return codeMetaOptions{}, fmt.Errorf("%s: --apply 与 --dry-run 不能同时给（默认即 dry-run，要写库请只给 --apply）",
			codeMetaSubcommand)
	}
	if *rollback != "" && (*apply || set["dry-run"]) {
		return codeMetaOptions{}, fmt.Errorf("%s: --rollback 与 --apply / --dry-run 互斥", codeMetaSubcommand)
	}
	if *batch < codeMetaMinBatch || *batch > codeMetaMaxBatch {
		return codeMetaOptions{}, fmt.Errorf("%s: --batch 必须在 %d..%d 之间（给了 %d）",
			codeMetaSubcommand, codeMetaMinBatch, codeMetaMaxBatch, *batch)
	}
	if *limit < 0 {
		return codeMetaOptions{}, fmt.Errorf("%s: --limit 不能为负（给了 %d）", codeMetaSubcommand, *limit)
	}
	if *timeout <= 0 {
		return codeMetaOptions{}, fmt.Errorf("%s: --timeout 必须为正", codeMetaSubcommand)
	}
	actorName := strings.TrimSpace(*actor)
	if actorName == "" {
		return codeMetaOptions{}, fmt.Errorf("%s: --actor 不能为空", codeMetaSubcommand)
	}
	outPath := strings.TrimSpace(*out)
	if outPath == "" {
		outPath = defaultCodeMetaOutPath(time.Now())
	}
	return codeMetaOptions{
		DryRun:   *dryRun && !*apply,
		Apply:    *apply,
		Batch:    *batch,
		Dom:      strings.TrimSpace(*dom),
		Limit:    *limit,
		Out:      outPath,
		Rollback: strings.TrimSpace(*rollback),
		Actor:    actorName,
		Timeout:  *timeout,
	}, nil
}

// defaultCodeMetaOutPath 是缺省的 --out：`./backfill-code-meta-<UTC 时间>.csv`。
func defaultCodeMetaOutPath(now time.Time) string {
	return "./" + codeMetaSubcommand + "-" + now.UTC().Format(codeMetaOutTimeLayout) + ".csv"
}

// ---------------------------------------------------------------------------
// 入口
// ---------------------------------------------------------------------------

// runBackfillCodeMeta 是子命令的入口，返回进程退出码。
func runBackfillCodeMeta(args []string) int {
	opts, err := parseCodeMetaFlags(args)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return codeMetaExitFatal
	}
	// 这个 logger 只交给 dbx.Open（它的 GORM logger 写 stdout 的 SQL 逐句日志）。
	// 摘要是我们自己的 stderr 文本，不经过 slog。
	log := logger.New(slog.LevelWarn)
	// 复用 recode 的 openRecodeDB：同一个 DB 端口解析（config.Load → dbx.Open，
	// open + ping）、同样**不**跑 migration。两份实现会在"要不要 ping / 要不要
	// 设连接池"上漂开。
	db, closeDB, err := openRecodeDB(log)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", codeMetaSubcommand, err)
		return codeMetaExitFatal
	}
	defer closeDB()

	ctx, cancel := context.WithTimeout(context.Background(), opts.Timeout)
	defer cancel()
	if opts.Rollback != "" {
		return runCodeMetaRollback(ctx, db, opts)
	}
	return runCodeMetaPlan(ctx, db, opts)
}

// ---------------------------------------------------------------------------
// 字典步骤
// ---------------------------------------------------------------------------

// codeMetaDictSpecs 组装 T-66c 要追加的两版字典。
//
// equ_name 的 11 条是 biz 的常量（业务口径，与规则表自检同源）；equ_position
// 的条目**从 mechops_sites 现读**（站点是运营数据：47 与将来的中心各自增减，
// 硬编码会立刻对不上）。
func codeMetaDictSpecs(ctx context.Context, repo *mechopsdata.Repo) ([]codeMetaDictSpec, error) {
	posEntries, err := repo.ListSitePositionEntries(ctx)
	if err != nil {
		return nil, err
	}
	return []codeMetaDictSpec{
		{
			DictType: bizmechops.DictTypeEquName,
			Remark:   bizmechops.CodeMetaDictRemarkEquName,
			Entries:  bizmechops.CodeMetaNewEquNameEntries,
		},
		{
			DictType: bizmechops.DictTypeEquPosition,
			Remark:   bizmechops.CodeMetaDictRemarkPosition,
			Entries:  posEntries,
		},
	}, nil
}

// applyCodeMetaDicts 算（dry-run）或写（apply）两版字典，返回摘要里的 `dict:` 行。
//
// dry-run 也走 PlanDictEntries：**`pending` 段必须打出来** —— 字典版本是追加式
// 的（没有删除路径；docs/22 之后可以停用，但停用只是把码从"可选集合"里拿掉、
// 不可逆，而 DictCodeExists 连停用的码也算"已存在" —— 一旦写入，这个码永久
// 属于该字典；回滚只能清资源列、撤不掉字典条目）。
func applyCodeMetaDicts(ctx context.Context, db *gorm.DB, repo *mechopsdata.Repo,
	specs []codeMetaDictSpec, o codeMetaOptions) ([]bizmechops.CodeMetaDictLine, error) {
	lines := make([]bizmechops.CodeMetaDictLine, 0, len(specs))
	for _, sp := range specs {
		versions, err := repo.ListDictVersions(ctx, sp.DictType)
		if err != nil {
			return nil, fmt.Errorf("list dict versions (%s): %w", sp.DictType, err)
		}
		from, err := repo.MaxDictVersion(ctx, sp.DictType)
		if err != nil {
			return nil, fmt.Errorf("max dict version (%s): %w", sp.DictType, err)
		}
		toAdd, skipped := bizmechops.PlanDictEntries(sp.DictType, sp.Entries, versions)
		line := bizmechops.CodeMetaDictLine{
			DictType:    sp.DictType,
			FromVersion: from,
			ToVersion:   from,
			Added:       len(toAdd),
			Skipped:     len(skipped),
			Pending:     toAdd,
		}
		if len(toAdd) == 0 {
			// 幂等：库里的码已经齐了，不写也不打 pending。
			lines = append(lines, line)
			continue
		}
		if !o.Apply {
			// dry-run：只算出"会变成哪一版"，不写库（也不写审计）。
			line.ToVersion = bizmechops.NextDictVersion(from)
			lines = append(lines, line)
			continue
		}
		res, eerr := repo.EnsureCodeDictEntries(ctx, sp.DictType, sp.Entries, 0, o.Actor, sp.Remark)
		if eerr != nil {
			return nil, fmt.Errorf("ensure code dict %s: %w", sp.DictType, eerr)
		}
		line.ToVersion = res.Version
		line.Added, line.Skipped = res.Added, res.Skipped
		line.Pending = res.Entries
		if res.Created {
			// 字典追加写 1 行审计（同一个 action，payload 带 phase=dict）。
			// 条目撤不掉 → 留痕比资源行还紧。
			payload := map[string]any{
				"phase": "dict", "dict_type": sp.DictType,
				"from": line.FromVersion, "to": line.ToVersion,
				"added": res.Added, "skipped": res.Skipped,
				"owner": o.Actor, "remark": sp.Remark, "out": o.Out,
			}
			name := fmt.Sprintf("编码字典追加 %s %s（T-66c 存量补码）", sp.DictType, res.Version)
			if aerr := writeCodeMetaAudit(ctx, db, o, payload, "mechops_code_dict_versions",
				sp.DictType, name); aerr != nil {
				return nil, fmt.Errorf("audit write failed (dict %s): %w", sp.DictType, aerr)
			}
		}
		lines = append(lines, line)
	}
	return lines, nil
}

// ---------------------------------------------------------------------------
// dry-run / apply
// ---------------------------------------------------------------------------

// runCodeMetaPlan 是"字典 → 取数 → 一次批量取站点名 → 规划 → dry-run 写 CSV 或
// apply 分批 CAS + 每批审计 → 摘要"。
func runCodeMetaPlan(ctx context.Context, db *gorm.DB, o codeMetaOptions) int {
	repo := mechopsdata.New(db)

	// ① 字典先走（补出来的码必须在字典里，否则后续提交/审批判 code_dict_missing）。
	specs, err := codeMetaDictSpecs(ctx, repo)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", codeMetaSubcommand, err)
		return codeMetaExitFatal
	}
	dictLines, err := applyCodeMetaDicts(ctx, db, repo, specs, o)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", codeMetaSubcommand, err)
		// 字典步骤里"审计写失败"是 conflict（数据已写入但无留痕 → exit 2），
		// 其余是致命错（exit 1）。用 errors.Is 分辨。
		if errors.Is(err, errs.ErrConflict) {
			return codeMetaExitConflict
		}
		return codeMetaExitFatal
	}

	// ② 取数（列白名单，不搬大列）。
	rows, err := repo.ListResourcesForCodeMeta(ctx, o.Dom, o.Limit)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", codeMetaSubcommand, err)
		return codeMetaExitFatal
	}
	// ③ 站点名一次批量取（**不是**逐行 N+1）。site_id 为 0 的行不进 IN 列表。
	siteIDs := make([]uint64, 0, len(rows))
	for _, r := range rows {
		if r != nil && r.SiteID != 0 {
			siteIDs = append(siteIDs, r.SiteID)
		}
	}
	siteNames, err := repo.CodeMetaSiteNames(ctx, siteIDs)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", codeMetaSubcommand, err)
		return codeMetaExitFatal
	}
	// ④ 规划（纯逻辑，本地可测）。
	plan, counts := bizmechops.PlanCodeMeta(codeMetaRowsOf(rows), siteNames)

	cw, err := newCodeMetaCSVWriter(o.Out)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", codeMetaSubcommand, err)
		return codeMetaExitFatal
	}
	defer cw.close()

	applied := 0
	conflicts := 0
	if !o.Apply {
		// dry-run：只写 CSV + 摘要。**不写库，也不写审计。**
		//
		// 跳过行在 dry-run 里也必须写 `status=skipped` + reason（QA-R4-03）：全写
		// `planned` 的话 47 上 dry-run 的 CSV 会是 150 行 planned / 0 skipped，与
		// 同一份摘要里的 `planned=133 skippedMissing=17` 直接对不上 —— 操作者按
		// CSV 复核时第一件事就是数行，对不上会以为工具算错了。
		for _, p := range plan {
			if err := cw.write(codeMetaDryRunRow(p)); err != nil {
				fmt.Fprintf(os.Stderr, "%s: %v\n", codeMetaSubcommand, err)
				return codeMetaExitFatal
			}
		}
		if err := cw.closeErr(); err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", codeMetaSubcommand, err)
			return codeMetaExitFatal
		}
		fmt.Fprint(os.Stderr, formatCodeMetaRunSummary("dry-run", o, counts, applied, 0,
			plan, dictLines))
		return codeMetaExitOK
	}

	// apply：先写跳过行（它们也要进 CSV：不然"150 只补了 133"要靠人猜），
	// 再分批 CAS 非跳过行。**跳过行不算批次、不写审计**（没改任何字节）。
	for _, p := range plan {
		if !p.Skip {
			continue
		}
		if err := cw.write(codeMetaCSVRowOf(p, codeMetaStatusSkipped, p.Reason)); err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", codeMetaSubcommand, err)
			return codeMetaExitFatal
		}
	}
	targets := make([]bizmechops.CodeMetaPlanRow, 0, counts.Planned)
	for _, p := range plan {
		if !p.Skip {
			targets = append(targets, p)
		}
	}
	batchNo := 0
	for start := 0; start < len(targets); start += o.Batch {
		end := start + o.Batch
		if end > len(targets) {
			end = len(targets)
		}
		batch := targets[start:end]
		batchNo++
		batchApplied, batchConflicts := 0, 0
		for _, p := range batch {
			if cerr := ctx.Err(); cerr != nil {
				fmt.Fprintf(os.Stderr, "%s: ctx: %v（已落库 %d 行，重跑即续跑）\n",
					codeMetaSubcommand, cerr, applied)
				return codeMetaExitFatal
			}
			row := codeMetaCSVRowOf(p, "", "")
			ok, uerr := repo.UpdateResourceCodeMeta(ctx, p.ID, p.NewNameCode, p.NewPosCode, p.PosName)
			switch {
			case uerr != nil && errors.Is(uerr, errs.ErrConflict):
				row.Status, row.Reason = codeMetaStatusConflict, bizmechops.CodeMetaReasonDuplicate
				batchConflicts++
				conflicts++
			case uerr != nil:
				// 非撞键的数据库错误：停下来（不能跳过，否则 CSV 与库对不上）。
				fmt.Fprintf(os.Stderr, "%s: apply id=%d: %v\n", codeMetaSubcommand, p.ID, uerr)
				return codeMetaExitFatal
			case !ok:
				// 0 行受影响 = 两列在这期间被别人填上了（幂等 / cas_miss）。
				row.Status, row.Reason = codeMetaStatusConflict, bizmechops.CodeMetaReasonCASMiss
				batchConflicts++
				conflicts++
			default:
				row.Status = codeMetaStatusApplied
				batchApplied++
				applied++
			}
			if err := cw.write(row); err != nil {
				fmt.Fprintf(os.Stderr, "%s: %v\n", codeMetaSubcommand, err)
				return codeMetaExitFatal
			}
		}
		// 每批 1 行审计。写失败立即 exit 2：补码而无留痕是这张表存在的理由。
		payload := map[string]any{
			"phase": "resource", "direction": "apply", "batch": batchNo, "dom": o.Dom,
			"planned": len(targets), "applied": batchApplied, "conflicts": batchConflicts,
			"attempted": len(batch), "out": o.Out, "actor": o.Actor,
		}
		if err := writeCodeMetaAudit(ctx, db, o, payload, "mechops_resource",
			codeMetaIDRange(batch[0].ID, batch[len(batch)-1].ID),
			fmt.Sprintf("存量设备补码 第 %d 批", batchNo)); err != nil {
			fmt.Fprintf(os.Stderr, "%s: audit write failed（第 %d 批）：%v\n", codeMetaSubcommand, batchNo, err)
			return codeMetaExitConflict
		}
	}
	if err := cw.closeErr(); err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", codeMetaSubcommand, err)
		return codeMetaExitFatal
	}
	fmt.Fprint(os.Stderr, formatCodeMetaRunSummary("apply", o, counts, applied, conflicts,
		plan, dictLines))
	if conflicts > 0 {
		return codeMetaExitConflict
	}
	return codeMetaExitOK
}

// codeMetaRowsOf 把 store 的资源行投影成 biz 的规划输入（纯数据搬移）。
func codeMetaRowsOf(rows []*mechopsmodel.Resource) []bizmechops.CodeMetaRow {
	out := make([]bizmechops.CodeMetaRow, 0, len(rows))
	for _, r := range rows {
		if r == nil {
			continue
		}
		out = append(out, bizmechops.CodeMetaRow{
			ID: r.ID, Dom: r.Dom, ResourceType: r.ResourceType, Name: r.Name,
			SiteID: r.SiteID, SiteCode: r.SiteCode,
			EquipNameCode: r.EquipNameCode, EquipPositionCode: r.EquipPositionCode,
		})
	}
	return out
}

// codeMetaCSVRowOf 把一行计划投影成 CSV 行。
func codeMetaCSVRowOf(p bizmechops.CodeMetaPlanRow, status, reason string) codeMetaCSVRow {
	return codeMetaCSVRow{
		ID: p.ID, Dom: p.Dom, ResourceType: p.ResourceType, Name: p.Name,
		SiteCode:    p.SiteCode,
		OldNameCode: p.OldNameCode, NewNameCode: p.NewNameCode,
		OldPosCode: p.OldPosCode, NewPosCode: p.NewPosCode,
		Rule: p.Rule, Status: status, Reason: reason,
	}
}

// codeMetaDryRunRow 是 dry-run 档对一行计划的 CSV 投影：非跳过行 `planned`，
// 跳过行 `skipped` + 原因（QA-R4-03）。
//
// 抽成函数是为了能在没有 DB 的单测里钉住这条口径 —— 之前的写法在循环里全写
// `planned`，47 上 dry-run 的 CSV 就成了"150 行 planned / 0 skipped"，与同一份
// 摘要里的 `planned=133 skippedMissing=17` 对不上（那份 CSV 是操作者复核的第一
// 手材料，数行数对不上会直接让人怀疑工具算错了）。
func codeMetaDryRunRow(p bizmechops.CodeMetaPlanRow) codeMetaCSVRow {
	row := codeMetaCSVRowOf(p, codeMetaStatusPlanned, "")
	if p.Skip {
		row.Status, row.Reason = codeMetaStatusSkipped, p.Reason
	}
	return row
}

// codeMetaIDRange 把一批的 id 区间渲染成审计的 resource_id（"ids:<first>-<last>"）。
func codeMetaIDRange(first, last uint64) string {
	return "ids:" + strconv.FormatUint(first, 10) + "-" + strconv.FormatUint(last, 10)
}

// formatCodeMetaRunSummary 把摘要交给 biz 的纯函数渲染（dry-run 与 apply 打同一份口径）。
func formatCodeMetaRunSummary(mode string, o codeMetaOptions, counts bizmechops.CodeMetaCounts,
	applied, conflicts int, plan []bizmechops.CodeMetaPlanRow,
	dictLines []bizmechops.CodeMetaDictLine) string {
	sample := bizmechops.CodeMetaPlanRowsFor(plan, codeMetaSampleRows)
	return bizmechops.FormatCodeMetaSummary(bizmechops.CodeMetaRunSummary{
		Mode: mode, Total: counts.Total, Planned: counts.Planned, Applied: applied,
		SkippedExisting: counts.SkippedExisting, SkippedNoSite: counts.SkippedNoSite,
		SkippedBadSite: counts.SkippedBadSite, SkippedMissing: counts.SkippedMissing,
		ByRule: bizmechops.CountCodeMetaByRule(plan), ByEquCode: bizmechops.CountCodeMetaByEquCode(plan),
		Dict: dictLines, Sample: sample, OutPath: o.Out,
	})
}

// ---------------------------------------------------------------------------
// rollback
// ---------------------------------------------------------------------------

// rollbackCodeMetaTargets 从 CSV 里挑出可回滚的行。
//
// 判据比 recode 严一层：`status=applied` **且** `old_equ_name_code` 与
// `old_equ_position_code` 都是空串。理由：RevertResourceCodeMeta 把两列清回空串，
// 而半填行（某一列本来就有值）落库后 new_* 等于那一列的旧值 —— 照 CSV 回滚会把
// **别人填的值**清掉。这类行只能人工处理（台账里逐行看）。
//
// 返回 (targets, skippedRows)：
//
//	targets      可回滚（原两列都是空串）
//	skippedRows  applied 但含非空 old_*（回滚不了，CSV 里记 skipped/reason=existing）
//
// 非 applied 的行（planned / skipped / conflict）本来就不在回滚范围里。
func rollbackCodeMetaTargets(rows []codeMetaCSVRow) (targets, skippedRows []codeMetaCSVRow) {
	for _, r := range rows {
		if r.Status != codeMetaStatusApplied {
			continue
		}
		if strings.TrimSpace(r.OldNameCode) != "" || strings.TrimSpace(r.OldPosCode) != "" {
			skippedRows = append(skippedRows, r)
			continue
		}
		if strings.TrimSpace(r.NewNameCode) == "" || strings.TrimSpace(r.NewPosCode) == "" {
			// 语义上不该出现（applied 行的 new_* 必须有值）。出现说明 CSV 被人
			// 手改过 —— 归到"回滚不了"，不拿空谓词去清一批行。
			skippedRows = append(skippedRows, r)
			continue
		}
		targets = append(targets, r)
	}
	return targets, skippedRows
}

// runCodeMetaRollback 按 CSV 里 `status=applied` 的行做反向 CAS（清两码 + 位置名）。
//
// 三条限制（与 T-66b 一致，另加一条）：
//
//	期间被改过码 / 被删的行 → cas_miss 跳过
//	**字典版本撤不掉**（追加式）：回滚只清资源列，v{n+1} 留在库里
//	期间新审批的单可能已填过同样的码 → 回滚后必须重跑 dry-run 复核
//	半填 / 已填行（old_* 非空）不在回滚范围（见 rollbackCodeMetaTargets）
func runCodeMetaRollback(ctx context.Context, db *gorm.DB, o codeMetaOptions) int {
	rows, err := readCodeMetaCSV(o.Rollback)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", codeMetaSubcommand, err)
		return codeMetaExitFatal
	}
	targets, skippedRows := rollbackCodeMetaTargets(rows)
	if len(targets) == 0 {
		fmt.Fprintf(os.Stderr, "%s: %s 里没有可回滚的行（status=%s 且 old_* 为空）\n",
			codeMetaSubcommand, o.Rollback, codeMetaStatusApplied)
		if len(skippedRows) > 0 {
			fmt.Fprintf(os.Stderr, "%s: 其中 %d 行含非空 old_*，需人工处理\n",
				codeMetaSubcommand, len(skippedRows))
			return codeMetaExitConflict
		}
		return codeMetaExitOK
	}
	repo := mechopsdata.New(db)
	cw, err := newCodeMetaCSVWriter(o.Out)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", codeMetaSubcommand, err)
		return codeMetaExitFatal
	}
	defer cw.close()

	// 回滚不了的 applied 行也写进 CSV（status=skipped reason=existing）：否则
	// 操作者对着一份"少了 3 行"的 CSV 不知道发生了什么。
	for _, s := range skippedRows {
		out := s
		out.Status, out.Reason = codeMetaStatusSkipped, bizmechops.CodeMetaReasonExisting
		if err := cw.write(out); err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", codeMetaSubcommand, err)
			return codeMetaExitFatal
		}
	}

	restored, casMiss := 0, 0
	batchNo := 0
	for start := 0; start < len(targets); start += o.Batch {
		end := start + o.Batch
		if end > len(targets) {
			end = len(targets)
		}
		batch := targets[start:end]
		batchNo++
		batchRestored, batchMiss := 0, 0
		for _, t := range batch {
			if cerr := ctx.Err(); cerr != nil {
				fmt.Fprintf(os.Stderr, "%s: ctx: %v\n", codeMetaSubcommand, cerr)
				return codeMetaExitFatal
			}
			out := t
			ok, rerr := repo.RevertResourceCodeMeta(ctx, t.ID, t.NewNameCode, t.NewPosCode)
			switch {
			case rerr != nil:
				fmt.Fprintf(os.Stderr, "%s: rollback id=%d: %v\n", codeMetaSubcommand, t.ID, rerr)
				return codeMetaExitFatal
			case !ok:
				// 谓词落空 = 这行现在挂的不是我补的那组值（期间被改过 / 被删）。
				out.Status, out.Reason = codeMetaStatusConflict, bizmechops.CodeMetaReasonCASMiss
				batchMiss++
				casMiss++
			default:
				// new_* 是"现在库里的值"，old_* 是"回滚后要回去的值"（空串）：
				// 与 recode 的反向写法一致，读 CSV 的人一眼看出方向。
				out.OldNameCode, out.OldPosCode = t.NewNameCode, t.NewPosCode
				out.NewNameCode, out.NewPosCode = "", ""
				// `reverted` 而不是 `applied`（docs/17 的口径，QA-R4-04）：
				// 这份 CSV 里 `applied` 的意思是"补码写进库了"，回滚写成同一个词
				// 会让两份文件混在一起时看不出哪份是正向、哪份是反向；而且
				// `--rollback` 只认 `status=applied` 的输入行，回滚产物若也叫
				// applied 就成了"可以被二次回滚"的假凭据。
				out.Status, out.Reason = codeMetaStatusReverted, ""
				batchRestored++
				restored++
			}
			if err := cw.write(out); err != nil {
				fmt.Fprintf(os.Stderr, "%s: %v\n", codeMetaSubcommand, err)
				return codeMetaExitFatal
			}
		}
		payload := map[string]any{
			"phase": "resource", "direction": "rollback", "batch": batchNo, "dom": o.Dom,
			"planned": len(targets), "applied": batchRestored, "conflicts": batchMiss,
			"attempted": len(batch), "out": o.Out, "source": o.Rollback, "actor": o.Actor,
		}
		if err := writeCodeMetaAudit(ctx, db, o, payload, "mechops_resource",
			codeMetaIDRange(batch[0].ID, batch[len(batch)-1].ID),
			fmt.Sprintf("存量设备补码回滚 第 %d 批", batchNo)); err != nil {
			fmt.Fprintf(os.Stderr, "%s: audit write failed（回滚第 %d 批）：%v\n",
				codeMetaSubcommand, batchNo, err)
			return codeMetaExitConflict
		}
	}
	if err := cw.closeErr(); err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", codeMetaSubcommand, err)
		return codeMetaExitFatal
	}
	fmt.Fprintf(os.Stderr,
		"backfill-code-meta: rollback source=%s targets=%d restored=%d cas_miss=%d skipped=%d out=%s\n",
		o.Rollback, len(targets), restored, casMiss, len(skippedRows), o.Out)
	if casMiss > 0 || len(skippedRows) > 0 {
		return codeMetaExitConflict
	}
	return codeMetaExitOK
}

// ---------------------------------------------------------------------------
// 审计
// ---------------------------------------------------------------------------

// writeCodeMetaAudit 写 1 行审计（走既有 Repo.Insert 才保住哈希链）。
//
// 字段填充：
//
//	action        mechops_code_meta_backfill（r4 新增，mechops action 9→10）
//	resource_type "mechops_resource"（补码）/ "mechops_code_dict_versions"（字典）
//	resource_id   "ids:<first>-<last>"（一批）或 dict_type（字典版）
//	resource_name "存量设备补码 第 N 批" / "…回滚 第 N 批" / "编码字典追加 <type> <vN>"
//	user_email    --actor（缺省 system）；role 固定 "system"；user_id 留 NULL
//	status        success
//	payload_json  {phase, direction, batch, dom, planned, applied, conflicts,
//	               attempted, out[, source][, dict_type/from/to/added/skipped/remark]}
//
// 失败**上抛**（调用方 exit 2）：审计写不进去还继续改库，等于那张表没存在过。
func writeCodeMetaAudit(ctx context.Context, db *gorm.DB, o codeMetaOptions,
	payload map[string]any, resourceType, resourceID, resourceName string) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal audit payload: %w", err)
	}
	entry := &auditmodel.Log{
		OccurredAt:   time.Now().UTC(),
		UserEmail:    o.Actor,
		Role:         "system",
		Action:       auditctx.ActionMechopsCodeMetaBackfill,
		ResourceType: resourceType,
		ResourceID:   resourceID,
		ResourceName: resourceName,
		Status:       auditctx.StatusSuccess,
		PayloadJSON:  string(raw),
	}
	if err := auditstore.New(db).Insert(ctx, entry); err != nil {
		// 包一层 errs.ErrConflict：调用方据此把"数据已写入但无留痕"判成 exit 2
		// 而不是 exit 1（前者是"要人来看"，后者是"参数/连接错了"）。
		return fmt.Errorf("%w: insert audit log: %v", errs.ErrConflict, err)
	}
	return nil
}

// ---------------------------------------------------------------------------
// CSV
// ---------------------------------------------------------------------------

// codeMetaCSVWriter 是"逐行 append + flush"的 CSV 写手。
//
// 为什么要逐行 flush：apply 是长跑，中断时 CSV 必须已经写到断点 —— 一个只在
// 结束时 flush 的 writer 在崩溃时会留下空文件，而那份文件是回滚依据。
type codeMetaCSVWriter struct {
	f      *os.File
	w      *csv.Writer
	closed bool
}

// newCodeMetaCSVWriter 建文件（父目录不存在则创建），写表头并 flush。
func newCodeMetaCSVWriter(path string) (*codeMetaCSVWriter, error) {
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("create out dir %s: %w", dir, err)
		}
	}
	f, err := os.Create(path)
	if err != nil {
		return nil, fmt.Errorf("create out file %s: %w", path, err)
	}
	w := csv.NewWriter(f)
	if err := w.Write(codeMetaCSVHeader); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("write csv header: %w", err)
	}
	w.Flush()
	if err := w.Error(); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("flush csv header: %w", err)
	}
	return &codeMetaCSVWriter{f: f, w: w}, nil
}

// write 追一行并立即 flush。
func (c *codeMetaCSVWriter) write(r codeMetaCSVRow) error {
	if err := c.w.Write([]string{
		strconv.FormatUint(r.ID, 10), r.Dom, r.ResourceType, r.Name, r.SiteCode,
		r.OldNameCode, r.NewNameCode, r.OldPosCode, r.NewPosCode,
		r.Rule, r.Status, r.Reason,
	}); err != nil {
		return fmt.Errorf("write csv row: %w", err)
	}
	c.w.Flush()
	if err := c.w.Error(); err != nil {
		return fmt.Errorf("flush csv row: %w", err)
	}
	return nil
}

// closeErr 收尾并回报写错误（close 幂等，defer 里那次关上不会二次报错）。
func (c *codeMetaCSVWriter) closeErr() error {
	if c == nil || c.f == nil || c.closed {
		return nil
	}
	c.closed = true
	c.w.Flush()
	if err := c.w.Error(); err != nil {
		_ = c.f.Close()
		return fmt.Errorf("flush csv: %w", err)
	}
	if err := c.f.Close(); err != nil {
		return fmt.Errorf("close csv: %w", err)
	}
	return nil
}

// close 只是"保证文件句柄被关掉"（defer 用），不覆盖已经回报过的错误。
func (c *codeMetaCSVWriter) close() { _ = c.closeErr() }

// readCodeMetaCSV 读一份 --out 文件（回滚的输入）。按**列名**取值，不按位置。
func readCodeMetaCSV(path string) ([]codeMetaCSVRow, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open rollback csv %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()
	r := csv.NewReader(f)
	r.FieldsPerRecord = -1 // 容忍尾列缺失：手工改过的 CSV 不该直接报解析错
	records, err := r.ReadAll()
	if err != nil {
		return nil, fmt.Errorf("read rollback csv %s: %w", path, err)
	}
	if len(records) == 0 {
		return nil, fmt.Errorf("rollback csv %s is empty", path)
	}
	idx := map[string]int{}
	for i, name := range records[0] {
		idx[strings.TrimSpace(strings.TrimPrefix(name, "\ufeff"))] = i
	}
	for _, need := range []string{
		"id", "old_equ_name_code", "new_equ_name_code",
		"old_equ_position_code", "new_equ_position_code", "status",
	} {
		if _, ok := idx[need]; !ok {
			return nil, fmt.Errorf("rollback csv %s is missing column %q", path, need)
		}
	}
	at := func(rec []string, name string) string {
		i, ok := idx[name]
		if !ok || i >= len(rec) {
			return ""
		}
		return strings.TrimSpace(rec[i])
	}
	out := make([]codeMetaCSVRow, 0, len(records)-1)
	for _, rec := range records[1:] {
		idRaw := at(rec, "id")
		if idRaw == "" {
			// 空行 / 残行：跳过而不是报错（手工编辑过的 CSV 常有尾空行）。
			continue
		}
		id, cerr := strconv.ParseUint(idRaw, 10, 64)
		if cerr != nil {
			return nil, fmt.Errorf("rollback csv %s: bad id %q: %w", path, idRaw, cerr)
		}
		out = append(out, codeMetaCSVRow{
			ID: id, Dom: at(rec, "dom"), ResourceType: at(rec, "resource_type"),
			Name: at(rec, "name"), SiteCode: at(rec, "site_code"),
			OldNameCode: at(rec, "old_equ_name_code"), NewNameCode: at(rec, "new_equ_name_code"),
			OldPosCode: at(rec, "old_equ_position_code"), NewPosCode: at(rec, "new_equ_position_code"),
			Rule: at(rec, "rule"), Status: at(rec, "status"), Reason: at(rec, "reason"),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}
