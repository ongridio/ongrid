package main

// ---------------------------------------------------------------------------
// T-66b：主码全量重赋 CLI —— `/ongrid recode-province-codes`
//
// 形态：**子命令**（复用现有二进制），不是第二个二进制、不加镜像步骤、不加
// Dockerfile 层（本轮硬约束）。拦截点在 main()（resultanalysis.WorkerArg 之后、
// run() 之前），与 WorkerArg 同形先例。
//
// 部署内跑法：
//
//	docker compose exec ongrid /ongrid recode-province-codes --dry-run --out=/tmp/recode.csv
//	docker cp <container>:/tmp/recode.csv .
//
// 七条纪律（改这个文件之前先读，每一条都对应一次踩过的坑）：
//
//  1. **默认 dry-run**，只有 `--apply` 能写库。误 apply 的后果是印在标签上的
//     码被改掉，而标签已经贴在设备上。
//  2. **不开 bootstrapStorage**：它跑 27 个 migration + 各 BC 的种子/修复/凭据仓。
//     维护命令不该在启动时改 schema。这里只 `config.Load() → dbx.Open()`。
//  3. **不按批规划**：`PlanProvinceCodeAssignments` 的 used[prefix] 只从传入的
//     rows 里算 —— 按批调用每批都会从 1 开始重号，跨批必撞。所以规划**一次性**
//     对全量行做，`--batch` 只决定落库/审计的批大小。
//  4. **只改 resource_code**（store 侧 CAS），`legacy_code` / `updated_at` /
//     `labels_json` 一律不动。逐行 CAS 不套事务。
//  5. **每批 1 行审计**（`mechops_code_reassign`）；审计写失败立即 exit 2 ——
//     换码而无留痕是这张审计表存在的理由。
//  6. **摘要写 stderr**：stdout 被 GORM 的 SQL logger 占着；机器可读的只有
//     `--out` 那个 CSV。
//  7. **退出码**：0 完成且无冲突；2 完成但有冲突 / 回滚有 cas_miss / 审计失败；
//     1 参数、DB 或取数失败。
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
	"github.com/ongridio/ongrid/internal/pkg/config"
	"github.com/ongridio/ongrid/internal/pkg/dbx"
	"github.com/ongridio/ongrid/internal/pkg/errs"
	"github.com/ongridio/ongrid/internal/pkg/logger"
)

// recodeSubcommand 是子命令名（main.go 里按它拦截）。
const recodeSubcommand = "recode-province-codes"

const (
	// recodeDefaultBatch 是落库/审计的默认批大小。200：一行的 CAS 是毫秒级，
	// 200 行一批锁的是很短的一段主键区间，同时把审计行数控制在"可读"的量级。
	recodeDefaultBatch = 200
	// recodeMaxBatch / recodeMinBatch 是 --batch 的合法区间（越界报错，不归一：
	// 把 0 悄悄改成 1 会让操作者以为"我给了 0 却跑了 1 行"，不如当场告诉他）。
	recodeMinBatch = 1
	recodeMaxBatch = 1000
	// recodeDefaultTimeout 是整个跑批的 ctx 上限。
	recodeDefaultTimeout = 10 * time.Minute
	// recodeSampleRows 是摘要里打多少行样例。
	recodeSampleRows = 20
	// recodeOutTimeLayout 是默认 --out 文件名里的 UTC 时间戳。
	recodeOutTimeLayout = "20060102T150405Z"
)

// 退出码（与设计 §6.2 一致）。
const (
	recodeExitOK       = 0
	recodeExitFatal    = 1 // 参数 / DB / 取数 / 规划失败
	recodeExitConflict = 2 // 跑完但有冲突（或回滚有 cas_miss / 审计写失败）
)

// CSV 的 status 取值（闭集：planned / applied / conflict / reverted）。
//
// 为什么 dry-run 的行是 `planned` 而不是 `applied`：`--rollback=<csv>` 只认
// `status=applied` 的行。dry-run 的 CSV 如果也写 applied，一次"看错文件"的
// 回滚就会对着一批从没改过的行做反向 CAS —— 全是 cas_miss（无害但全是噪声），
// 更糟的是操作者会以为自己回滚成功过。
//
// ⚠️ `reverted` 只出现在 `--rollback` 产出的那份 CSV 里；`--rollback` **只消费**
// `status=applied` 的输入行。所以拿一份回滚产物再喂 `--rollback`，targets 会是 0
// ——走"没有可回滚的内容"分支（rc=0、DB 不动）。这是刻意的：回滚产物若也叫
// applied，它就成了"可以被二次回滚"的假凭据（与 T-66c / QA-R4-04 的口径一致）。
const (
	recodeStatusPlanned  = "planned"
	recodeStatusApplied  = "applied"
	recodeStatusConflict = "conflict"
	recodeStatusReverted = "reverted"
)

// CSV 的 reason 取值（status=conflict 时才有意义）。
const (
	recodeReasonReserved  = "reserved_by_soft_deleted"
	recodeReasonCASMiss   = "cas_miss"
	recodeReasonDuplicate = "duplicate"
)

// recodeCSVHeader 是 --out 的列（顺序即列序，rollback 按列名读，不按位置）。
var recodeCSVHeader = []string{"id", "dom", "resource_type", "old_code", "new_code", "status", "reason"}

// recodeOptions 是解析后的 flags。
type recodeOptions struct {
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

// recodeCSVRow 是 --out 里的一行（也是 rollback 的输入行）。
type recodeCSVRow struct {
	ID           uint64
	Dom          string
	ResourceType string
	OldCode      string
	NewCode      string
	Status       string
	Reason       string
}

// ---------------------------------------------------------------------------
// flags
// ---------------------------------------------------------------------------

// parseRecodeFlags 解析并校验 flags（纯函数，便于单测：不碰 DB、不碰 os.Args）。
func parseRecodeFlags(args []string) (recodeOptions, error) {
	fs := flag.NewFlagSet(recodeSubcommand, flag.ContinueOnError)
	// 参数错误由本函数往 stderr 打一行说明；flag 包的 usage 噪声会混进摘要。
	fs.SetOutput(io.Discard)
	dryRun := fs.Bool("dry-run", true, "只规划不写库（缺省即此档）")
	apply := fs.Bool("apply", false, "真正写库（唯一能写库的开关）")
	batch := fs.Int("batch", recodeDefaultBatch, "落库/审计的批大小（1..1000）")
	dom := fs.String("dom", "", "只处理该中心（形如 dom:2）；空 = 全部")
	limit := fs.Int("limit", 0, "只取 id 最小的 N 行做试跑；0 = 不限")
	out := fs.String("out", "", "old→new 映射 CSV 路径（缺省 ./recode-province-codes-<UTC>.csv）")
	rollback := fs.String("rollback", "", "按给定 CSV 反向回滚（与 --apply / --dry-run 互斥）")
	actor := fs.String("actor", "system", "写进 audit_logs.user_email")
	timeout := fs.Duration("timeout", recodeDefaultTimeout, "整个跑批的 ctx 上限")
	if err := fs.Parse(args); err != nil {
		return recodeOptions{}, fmt.Errorf("%s: %w", recodeSubcommand, err)
	}
	if fs.NArg() > 0 {
		return recodeOptions{}, fmt.Errorf("%s: unexpected argument %q", recodeSubcommand, fs.Arg(0))
	}
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })

	// `--apply --dry-run` 同时给：报错而不是"apply 赢"。缺省就是 dry-run，
	// 同时给这两个说明操作者在猜哪个开关生效 —— 这种时候最安全的答案是停下来。
	if *apply && set["dry-run"] {
		return recodeOptions{}, fmt.Errorf("%s: --apply 与 --dry-run 不能同时给（默认即 dry-run，要写库请只给 --apply）",
			recodeSubcommand)
	}
	if *rollback != "" && (*apply || set["dry-run"]) {
		return recodeOptions{}, fmt.Errorf("%s: --rollback 与 --apply / --dry-run 互斥", recodeSubcommand)
	}
	if *batch < recodeMinBatch || *batch > recodeMaxBatch {
		return recodeOptions{}, fmt.Errorf("%s: --batch 必须在 %d..%d 之间（给了 %d）",
			recodeSubcommand, recodeMinBatch, recodeMaxBatch, *batch)
	}
	if *limit < 0 {
		return recodeOptions{}, fmt.Errorf("%s: --limit 不能为负（给了 %d）", recodeSubcommand, *limit)
	}
	if *timeout <= 0 {
		return recodeOptions{}, fmt.Errorf("%s: --timeout 必须为正", recodeSubcommand)
	}
	actorName := strings.TrimSpace(*actor)
	if actorName == "" {
		return recodeOptions{}, fmt.Errorf("%s: --actor 不能为空", recodeSubcommand)
	}
	outPath := strings.TrimSpace(*out)
	if outPath == "" {
		outPath = defaultRecodeOutPath(time.Now())
	}
	return recodeOptions{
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

// defaultRecodeOutPath 是缺省的 --out：`./recode-province-codes-<UTC 时间>.csv`。
func defaultRecodeOutPath(now time.Time) string {
	return "./" + recodeSubcommand + "-" + now.UTC().Format(recodeOutTimeLayout) + ".csv"
}

// ---------------------------------------------------------------------------
// 入口
// ---------------------------------------------------------------------------

// runRecodeProvinceCodes 是子命令的入口，返回进程退出码。
func runRecodeProvinceCodes(args []string) int {
	opts, err := parseRecodeFlags(args)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return recodeExitFatal
	}
	// 这个 logger 只交给 dbx.Open（它的 GORM logger 写 stdout 的 SQL 逐句日志）。
	// 摘要是我们自己的 stderr 文本，不经过 slog。
	log := logger.New(slog.LevelWarn)
	db, closeDB, err := openRecodeDB(log)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", recodeSubcommand, err)
		return recodeExitFatal
	}
	defer closeDB()

	ctx, cancel := context.WithTimeout(context.Background(), opts.Timeout)
	defer cancel()
	if opts.Rollback != "" {
		return runRecodeRollback(ctx, db, opts)
	}
	return runRecodePlan(ctx, db, opts)
}

// openRecodeDB 只做 config.Load → dbx.Open（open + ping），**不**跑 migration、
// 不装配业务（设计 §6.1）。
func openRecodeDB(log *slog.Logger) (*gorm.DB, func(), error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, nil, fmt.Errorf("config load: %w", err)
	}
	db, err := dbx.Open(cfg.DB, log)
	if err != nil {
		return nil, nil, fmt.Errorf("db open: %w", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		return nil, nil, fmt.Errorf("db handle: %w", err)
	}
	return db, func() { _ = sqlDB.Close() }, nil
}

// ---------------------------------------------------------------------------
// dry-run / apply
// ---------------------------------------------------------------------------

// runRecodePlan 是"取数 → 一次性规划 → 排除已占码 → (dry-run 写 CSV) 或
// (apply 分批 CAS + 每批审计) → 摘要"。
func runRecodePlan(ctx context.Context, db *gorm.DB, o recodeOptions) int {
	repo := mechopsdata.New(db)
	rows, err := repo.ListResourcesForRecode(ctx, o.Dom, o.Limit)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", recodeSubcommand, err)
		return recodeExitFatal
	}
	// 一次性规划（**不可分批**：见文件头第 3 条）。
	planAll, skippedExisting, skippedMissing := bizmechops.PlanProvinceCodeAssignments(
		rows, func(r *mechopsmodel.Resource) string {
			return bizmechops.SystemCodeOfResourceType(r.ResourceType)
		})
	reserved, err := repo.ListReservedCodes(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", recodeSubcommand, err)
		return recodeExitFatal
	}
	// 排除"目标码已被占"的行（含软删行占的号 —— 标签还贴在现场，一律不回收）。
	plan := make([]bizmechops.ProvinceCodePlanRow, 0, len(planAll))
	conflictsReserved := 0
	for _, p := range planAll {
		if _, taken := reserved[p.NewCode]; taken {
			conflictsReserved++
			continue
		}
		plan = append(plan, p)
	}
	byID := make(map[uint64]*mechopsmodel.Resource, len(rows))
	for _, r := range rows {
		if r != nil {
			byID[r.ID] = r
		}
	}

	cw, err := newRecodeCSVWriter(o.Out)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", recodeSubcommand, err)
		return recodeExitFatal
	}
	defer cw.close()

	applied := 0
	conflicts := conflictsReserved
	if !o.Apply {
		// dry-run：只写 CSV + 摘要。**不写库，也不写审计。**
		for _, p := range planAll {
			row := recodeCSVRow{
				ID: p.ResourceID, Dom: p.Dom, ResourceType: recodeTypeOf(byID, p.ResourceID),
				OldCode: p.OldCode, NewCode: p.NewCode, Status: recodeStatusPlanned,
			}
			if _, taken := reserved[p.NewCode]; taken {
				row.Status, row.Reason = recodeStatusConflict, recodeReasonReserved
			}
			if err := cw.write(row); err != nil {
				fmt.Fprintf(os.Stderr, "%s: %v\n", recodeSubcommand, err)
				return recodeExitFatal
			}
		}
		if err := cw.closeErr(); err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", recodeSubcommand, err)
			return recodeExitFatal
		}
		fmt.Fprint(os.Stderr, formatRecodeRunSummary("dry-run", o, rows, plan,
			applied, conflicts, skippedExisting, skippedMissing))
		if conflicts > 0 {
			return recodeExitConflict
		}
		return recodeExitOK
	}

	// apply：按 id 升序（plan 已排序）、每 --batch 一批逐行 CAS。
	batchNo := 0
	for start := 0; start < len(plan); start += o.Batch {
		end := start + o.Batch
		if end > len(plan) {
			end = len(plan)
		}
		batch := plan[start:end]
		batchNo++
		batchApplied, batchConflicts := 0, 0
		for _, p := range batch {
			if cerr := ctx.Err(); cerr != nil {
				fmt.Fprintf(os.Stderr, "%s: ctx: %v（已落库 %d 行，重跑即续跑）\n", recodeSubcommand, cerr, applied)
				return recodeExitFatal
			}
			row := recodeCSVRow{
				ID: p.ResourceID, Dom: p.Dom, ResourceType: recodeTypeOf(byID, p.ResourceID),
				OldCode: p.OldCode, NewCode: p.NewCode,
			}
			ok, aerr := repo.ApplyResourceRecode(ctx, p.ResourceID, p.OldCode, p.NewCode)
			switch {
			case aerr != nil && errors.Is(aerr, errs.ErrConflict):
				row.Status, row.Reason = recodeStatusConflict, recodeReasonDuplicate
				batchConflicts++
				conflicts++
			case aerr != nil:
				// 非撞键的数据库错误：停下来（不能跳过，否则 CSV 与库对不上）。
				fmt.Fprintf(os.Stderr, "%s: apply id=%d: %v\n", recodeSubcommand, p.ResourceID, aerr)
				return recodeExitFatal
			case !ok:
				row.Status, row.Reason = recodeStatusConflict, recodeReasonCASMiss
				batchConflicts++
				conflicts++
			default:
				row.Status = recodeStatusApplied
				batchApplied++
				applied++
			}
			if err := cw.write(row); err != nil {
				fmt.Fprintf(os.Stderr, "%s: %v\n", recodeSubcommand, err)
				return recodeExitFatal
			}
		}
		// 每批 1 行审计。写失败立即 exit 2：换码而无留痕是这张表存在的理由。
		payload := map[string]any{
			"batch": batchNo, "dom": o.Dom, "planned": len(plan), "applied": batchApplied,
			"conflicts": batchConflicts, "attempted": len(batch), "out": o.Out,
		}
		if err := writeRecodeAudit(ctx, db, o, payload, batch[0].ResourceID,
			batch[len(batch)-1].ResourceID, fmt.Sprintf("编码主码重赋 第 %d 批", batchNo)); err != nil {
			fmt.Fprintf(os.Stderr, "%s: audit write failed（第 %d 批）：%v\n", recodeSubcommand, batchNo, err)
			return recodeExitConflict
		}
	}
	if err := cw.closeErr(); err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", recodeSubcommand, err)
		return recodeExitFatal
	}
	fmt.Fprint(os.Stderr, formatRecodeRunSummary("apply", o, rows, plan,
		applied, conflicts, skippedExisting, skippedMissing))
	if conflicts > 0 {
		return recodeExitConflict
	}
	return recodeExitOK
}

// formatRecodeRunSummary 把一次运行的摘要拼成 stderr 文本（dry-run 与 apply
// 打的是同一份口径，只有 mode 不同）。
func formatRecodeRunSummary(mode string, o recodeOptions, rows []*mechopsmodel.Resource,
	plan []bizmechops.ProvinceCodePlanRow, applied, conflicts, skippedExisting, skippedMissing int) string {
	return bizmechops.FormatRecodeSummary(bizmechops.RecodePlanSummary{
		Mode: mode, Total: len(rows), Planned: len(plan), Applied: applied,
		SkippedExisting: skippedExisting, SkippedMissing: skippedMissing, Conflicts: conflicts,
		ByPrefix: bizmechops.CountPlanByPrefix(plan), ByResourceType: recodeTypeCounts(rows),
		UnmappedTypes: recodeUnmappedTypes(rows),
		Sample:        recodeSample(plan), OutPath: o.Out,
	})
}

// recodeTypeOf 取一行的 resource_type（摘要/CSV 要它；byID 里没有就是空串）。
func recodeTypeOf(byID map[uint64]*mechopsmodel.Resource, id uint64) string {
	if r, ok := byID[id]; ok && r != nil {
		return r.ResourceType
	}
	return ""
}

// recodeTypeCounts / recodeUnmappedTypes / recodeSample 是摘要的三块（薄包装，
// 让 runRecodePlan 的两条出口打的是同一份口径）。
func recodeTypeCounts(rows []*mechopsmodel.Resource) []bizmechops.RecodeCount {
	counts, _ := bizmechops.CountResourcesByType(rows)
	return counts
}

func recodeUnmappedTypes(rows []*mechopsmodel.Resource) []string {
	_, unmapped := bizmechops.CountResourcesByType(rows)
	return unmapped
}

func recodeSample(plan []bizmechops.ProvinceCodePlanRow) []bizmechops.ProvinceCodePlanRow {
	if len(plan) > recodeSampleRows {
		return plan[:recodeSampleRows]
	}
	return plan
}

// ---------------------------------------------------------------------------
// rollback
// ---------------------------------------------------------------------------

// rollbackRecodeTargets 从 CSV 里挑出可回滚的行：**只认 `status=applied`**。
//
// planned（dry-run 没写库）/ conflict（没改成）/ reverted（上一轮回滚的产物）
// 都不在回滚范围里。特别是 reverted：回滚产物再喂 `--rollback` 时 targets=0，
// 调用方走"没有可回滚的内容"分支 —— 这是防二次回滚的机制本身，别"顺手"把
// reverted 也当成可回滚行。
//
// 抽成纯函数是为了在本机单测（cmd/ongrid 含 onnxruntime cgo，本机编不了）。
func rollbackRecodeTargets(rows []recodeCSVRow) []recodeCSVRow {
	targets := make([]recodeCSVRow, 0, len(rows))
	for _, r := range rows {
		if r.Status == recodeStatusApplied {
			targets = append(targets, r)
		}
	}
	return targets
}

// runRecodeRollback 按 CSV 里 `status=applied` 的行做反向 CAS。
//
// 三条限制（设计 §6.4 回滚）：期间被改过码/被删的行 → cas_miss 跳过；
// `legacy_code` 不回滚（回滚后 legacy_code == resource_code，双码查询仍命中
// 主码）；期间新审批的单可能已占用新号段 → 回滚后必须重跑 dry-run 复核。
//
// 产物 CSV 里成功行的 status 写 `reverted`（不是 `applied`）：这份 CSV 的方向是
// 反向的（old_code / new_code 已互换），且 `--rollback` 只消费 `applied` 的行
// —— 写成 applied 就等于发了一张"可以被二次回滚"的凭据（O-R5-1 / T-66c）。
func runRecodeRollback(ctx context.Context, db *gorm.DB, o recodeOptions) int {
	rows, err := readRecodeCSV(o.Rollback)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", recodeSubcommand, err)
		return recodeExitFatal
	}
	targets := rollbackRecodeTargets(rows)
	if len(targets) == 0 {
		fmt.Fprintf(os.Stderr, "%s: %s 里没有 status=%s 的行，没有可回滚的内容\n",
			recodeSubcommand, o.Rollback, recodeStatusApplied)
		return recodeExitOK
	}
	repo := mechopsdata.New(db)
	cw, err := newRecodeCSVWriter(o.Out)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", recodeSubcommand, err)
		return recodeExitFatal
	}
	defer cw.close()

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
				fmt.Fprintf(os.Stderr, "%s: ctx: %v\n", recodeSubcommand, cerr)
				return recodeExitFatal
			}
			out := recodeCSVRow{
				ID: t.ID, Dom: t.Dom, ResourceType: t.ResourceType,
				OldCode: t.NewCode, NewCode: t.OldCode, // 反向：这一行的"旧码"是当前主码
			}
			ok, rerr := repo.RollbackResourceRecode(ctx, t.ID, t.NewCode, t.OldCode)
			switch {
			case rerr != nil && errors.Is(rerr, errs.ErrConflict):
				out.Status, out.Reason = recodeStatusConflict, recodeReasonDuplicate
				batchMiss++
				casMiss++
			case rerr != nil:
				fmt.Fprintf(os.Stderr, "%s: rollback id=%d: %v\n", recodeSubcommand, t.ID, rerr)
				return recodeExitFatal
			case !ok:
				out.Status, out.Reason = recodeStatusConflict, recodeReasonCASMiss
				batchMiss++
				casMiss++
			default:
				// `reverted` 而不是 `applied`（O-R5-1 / T-66c）：这份 CSV 是反向的
				// （上面 old/new 已互换），写成 applied 会让 `--rollback` 把它当成
				// 一批"正向已落库"的行 —— 再喂一次就把码换回去了。
				out.Status = recodeStatusReverted
				batchRestored++
				restored++
			}
			if err := cw.write(out); err != nil {
				fmt.Fprintf(os.Stderr, "%s: %v\n", recodeSubcommand, err)
				return recodeExitFatal
			}
		}
		payload := map[string]any{
			"direction": "rollback", "batch": batchNo, "dom": o.Dom, "planned": len(targets),
			"applied": batchRestored, "conflicts": batchMiss, "attempted": len(batch),
			"out": o.Out, "source": o.Rollback,
		}
		if err := writeRecodeAudit(ctx, db, o, payload, batch[0].ID,
			batch[len(batch)-1].ID, fmt.Sprintf("编码主码回滚 第 %d 批", batchNo)); err != nil {
			fmt.Fprintf(os.Stderr, "%s: audit write failed（回滚第 %d 批）：%v\n", recodeSubcommand, batchNo, err)
			return recodeExitConflict
		}
	}
	if err := cw.closeErr(); err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", recodeSubcommand, err)
		return recodeExitFatal
	}
	fmt.Fprintf(os.Stderr, "recode-province-codes: rollback source=%s targets=%d restored=%d cas_miss=%d out=%s\n",
		o.Rollback, len(targets), restored, casMiss, o.Out)
	if casMiss > 0 {
		return recodeExitConflict
	}
	return recodeExitOK
}

// ---------------------------------------------------------------------------
// 审计
// ---------------------------------------------------------------------------

// writeRecodeAudit 写**一批**的 1 行审计（走既有 Repo.Insert 才保住哈希链）。
//
// 字段填充：
//
//	action        mechops_code_reassign（新常量，本轮唯一有意的计数变化）
//	resource_type "mechops_resource"
//	resource_id   "ids:<first>-<last>"（一批行的 id 区间，逐行 old→new 在 CSV 里）
//	resource_name "编码主码重赋 第 N 批" / "编码主码回滚 第 N 批"
//	user_email    --actor（缺省 system）；role 固定 "system"；user_id 留 NULL
//	status        success
//	payload_json  {batch, dom, planned, applied, conflicts, attempted, out}
//
// 失败**上抛**（调用方 exit 2）：审计写不进去还继续换码，等于那张表没存在过。
func writeRecodeAudit(ctx context.Context, db *gorm.DB, o recodeOptions,
	payload map[string]any, firstID, lastID uint64, resourceName string) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal audit payload: %w", err)
	}
	resourceID := "ids:" + strconv.FormatUint(firstID, 10) + "-" + strconv.FormatUint(lastID, 10)
	entry := &auditmodel.Log{
		OccurredAt:   time.Now().UTC(),
		UserEmail:    o.Actor,
		Role:         "system",
		Action:       auditctx.ActionMechopsCodeReassign,
		ResourceType: "mechops_resource",
		ResourceID:   resourceID,
		ResourceName: resourceName,
		Status:       auditctx.StatusSuccess,
		PayloadJSON:  string(raw),
	}
	if err := auditstore.New(db).Insert(ctx, entry); err != nil {
		return fmt.Errorf("insert audit log: %w", err)
	}
	return nil
}

// ---------------------------------------------------------------------------
// CSV
// ---------------------------------------------------------------------------

// recodeCSVWriter 是"逐行 append + flush"的 CSV 写手。
//
// 为什么要逐行 flush：apply 是长跑（万级行），中断时 CSV 必须已经写到断点 ——
// 一个只在结束时 flush 的 writer 在崩溃时会留下空文件，而那份文件是回滚依据。
type recodeCSVWriter struct {
	f      *os.File
	w      *csv.Writer
	closed bool
}

// newRecodeCSVWriter 建文件（父目录不存在则创建 —— 允许 `--out=/tmp/x/y.csv`
// 这类路径，而不是要操作者先 mkdir），写表头并 flush。
func newRecodeCSVWriter(path string) (*recodeCSVWriter, error) {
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
	if err := w.Write(recodeCSVHeader); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("write csv header: %w", err)
	}
	w.Flush()
	if err := w.Error(); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("flush csv header: %w", err)
	}
	return &recodeCSVWriter{f: f, w: w}, nil
}

// write 追一行并立即 flush。
func (c *recodeCSVWriter) write(r recodeCSVRow) error {
	if err := c.w.Write([]string{
		strconv.FormatUint(r.ID, 10), r.Dom, r.ResourceType,
		r.OldCode, r.NewCode, r.Status, r.Reason,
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
func (c *recodeCSVWriter) closeErr() error {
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
func (c *recodeCSVWriter) close() { _ = c.closeErr() }

// readRecodeCSV 读一份 --out 文件（回滚的输入）。按**列名**取值，不按位置：
// 将来加一列不该让旧的 CSV 读错。
func readRecodeCSV(path string) ([]recodeCSVRow, error) {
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
		idx[strings.TrimSpace(name)] = i
	}
	for _, need := range []string{"id", "old_code", "new_code", "status"} {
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
	out := make([]recodeCSVRow, 0, len(records)-1)
	for _, rec := range records[1:] {
		id, cerr := strconv.ParseUint(at(rec, "id"), 10, 64)
		if cerr != nil {
			return nil, fmt.Errorf("rollback csv %s: bad id %q: %w", path, at(rec, "id"), cerr)
		}
		out = append(out, recodeCSVRow{
			ID: id, Dom: at(rec, "dom"), ResourceType: at(rec, "resource_type"),
			OldCode: at(rec, "old_code"), NewCode: at(rec, "new_code"),
			Status: at(rec, "status"), Reason: at(rec, "reason"),
		})
	}
	// BOM/空行保护：csv.Reader 已经跳过空行，这里只排掉 id=0 的残行（ParseUint
	// 会把整行的空 id 判错，所以走到这里的 id 都是真数字）。
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}
