package main

// ---------------------------------------------------------------------------
// C2（docs/21 §4.2）：位置段二次重赋 CLI —— `/ongrid restage-province-codes`
//
// 为什么是**新子命令**而不是给 `recode-province-codes` 加 flag（docs/21 R-7）：
//
//	`recode` 的"已重赋"判据是并集正则（47 的 133 条全都过 → planned=0），
//	位置段取行上 `equip_position_code`（47 是 `ACC-*`），落库只改主码一列。
//	C2 这三件事全要换。给它加 flag 等于把 T-66b 的 7 条纪律变成 9 条，还要
//	让旧 CSV 的回滚方向和新语义混在一个子命令里 → 直接新开一个（回归面 0：
//	`recode_province_codes.go` 与它的单测**一行不改**）。
//
// 形态与 `recode` / `backfill-code-meta` 完全并列：子命令（复用现有二进制，
// 不加镜像步骤、不加 Dockerfile 层），拦截点在 main()（WorkerArg → recode →
// codeMeta → 本命令 → run()）。
//
// 部署内跑法：
//
//	docker compose exec ongrid /ongrid restage-province-codes \
//	    --site-az-map=/tmp/site-az.csv --dry-run --out=/tmp/restage.csv
//	docker cp <container>:/tmp/restage.csv .
//	docker compose exec ongrid /ongrid restage-province-codes \
//	    --site-az-map=/tmp/site-az.csv --apply --out=/tmp/restage-apply.csv
//	docker compose exec ongrid /ongrid restage-province-codes \
//	    --rollback=/tmp/restage-apply.csv --out=/tmp/restage-rollback.csv
//
// 九条纪律（改这个文件之前先读，前七条与 recode 同源）：
//
//  1. **默认 dry-run**，只有 `--apply` 能写库。误 apply 的后果是印在标签上的
//     码被改掉，而标签已经贴在设备上 —— C2 之后现场旧标签（`ACC-*` 形态）扫
//     出来直接 404（docs/21 §5.1），所以误 apply 不能"再改回去就好"。
//  2. **不开 bootstrapStorage**：维护命令只 `config.Load() → dbx.Open()`
//     （复用 recode 的 openRecodeDB），不跑 migration、不装配业务。
//  3. **不按批规划**：`PlanPositionRestage` 的 used[prefix] 只从传入的 rows 里
//     算 —— 按批调用每批都会从 1 重号。规划**一次性**对全量行做，`--batch` 只
//     决定落库/审计的批大小。
//  4. **只改两列**（主码 + 位置码，store 侧两列同谓词 CAS），`updated_at` /
//     `legacy_code` / `equip_position`（**位置名称**）/ `labels_json` /
//     `code_state` / `status` 一律不动，**不写 asset_changes**。逐行 CAS 不套事务。
//  5. **每批 1 行审计**（复用 `mechops_code_reassign`，payload 带
//     `stage="az_restage"` / `direction="restage"|"rollback"`）；审计写失败立即
//     exit 2 —— 换码而无留痕是这张审计表存在的理由。**不新增 action 常量（仍 10）**。
//  6. **摘要写 stderr**：stdout 被 GORM 的 SQL logger 占着；机器可读的只有
//     `--out` 那个 CSV（逐行 flush：中断时它必须已经写到断点）。
//  7. **退出码**：0 完成且无冲突；2 完成但有冲突 / 回滚有 cas_miss / 审计失败；
//     1 参数、映射表、DB 或取数失败。
//  8. **不猜值**：站点不在 `--site-az-map` 里 → `status=skipped reason=no_mapping`
//     （绝不回落成行上旧的 `ACC-*` 位置码 —— 那等于把旧形态又写回主码）。
//  9. **CSV 自己一套读写**（10 列），**不复用 `readRecodeCSV`**：那份只认
//     `id/old_code/new_code/status`，回滚时还原不了位置码 —— 而 C2 是两列同改，
//     还原不了位置码的回滚等于把台账写成自相矛盾的两列。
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

// restageSubcommand 是子命令名（main.go 里按它拦截）。
const restageSubcommand = "restage-province-codes"

const (
	// restageDefaultBatch 是落库/审计的默认批大小。200：一行的两列 CAS 是毫秒级，
	// 200 行一批锁的是很短的一段主键区间，同时把审计行数控制在"可读"的量级
	// （47 的 133 行 = 1 批 = 1 条审计，docs/21 §4.3 的"3 → 4"就是这个前提）。
	restageDefaultBatch = 200
	// restageMinBatch / restageMaxBatch 是 --batch 的合法区间（越界报错，不归一）。
	restageMinBatch = 1
	restageMaxBatch = 1000
	// restageDefaultTimeout 是整个跑批的 ctx 上限。
	restageDefaultTimeout = 10 * time.Minute
	// restageSampleRows 是摘要里打多少条样例。
	restageSampleRows = 20
	// restageOutTimeLayout 是默认 --out 文件名里的 UTC 时间戳。
	restageOutTimeLayout = "20060102T150405Z"
	// restageAuditStage 是审计 payload 的 stage 取值（复用 mechops_code_reassign
	// 这个 action，用 payload 里的 stage 把 C2 与 T-66b 的行分开筛）。
	restageAuditStage = "az_restage"
	// restageAuditDirectionRestage / Rollback 是审计 payload 的 direction 取值。
	restageAuditDirectionRestage  = "restage"
	restageAuditDirectionRollback = "rollback"
)

// 退出码（与 recode / backfill-code-meta 一致）。
const (
	restageExitOK       = 0
	restageExitFatal    = 1 // 参数 / 映射表 / DB / 取数 / 规划失败
	restageExitConflict = 2 // 跑完但有冲突（或回滚有 cas_miss / 审计写失败）
)

// CSV 的 status 取值（闭集：planned / applied / skipped / conflict / reverted）。
//
// 与 recode 的差别：多一档 `skipped`（47 的 17 行：缺 equ_name 段 / 站点无映射 /
// 已达标）—— 跳过行**不落库**，但要进 CSV，不然"150 行只重赋了 133 行"要靠人猜
// （T-66c 的 QA-R4-03 就是这个坑）。
//
// ⚠️ `reverted` 只出现在 `--rollback` 产出的那份 CSV 里；`--rollback` **只消费**
// `status=applied` 的输入行。所以拿一份回滚产物再喂 `--rollback`，targets 会是 0
// ——走"没有可回滚的内容"分支（rc=0、DB 不动）。这是刻意的（O-R5-1 / T-66c 同）。
const (
	restageStatusPlanned  = "planned"
	restageStatusApplied  = "applied"
	restageStatusSkipped  = "skipped"
	restageStatusConflict = "conflict"
	restageStatusReverted = "reverted"
)

// restageCSVHeader 是 --out 的列（顺序即列序，rollback 按列名读，不按位置）。
//
// 比 recode 多 3 列（site_code + 新旧位置码）：C2 是两列同改，回滚要靠
// `new_position_code → old_position_code` 把位置码一起换回去；没有这两列，
// 回滚就只能换回主码 —— 那正是 docs/21 §4.1 第 4 行说的"自相矛盾的两列"。
var restageCSVHeader = []string{
	"id", "dom", "resource_type", "site_code",
	"old_position_code", "new_position_code", "old_code", "new_code",
	"status", "reason",
}

// restageOptions 是解析后的 flags。
type restageOptions struct {
	DryRun    bool
	Apply     bool
	SiteAZMap string
	Batch     int
	Dom       string
	Limit     int
	Out       string
	Rollback  string
	Actor     string
	Timeout   time.Duration
}

// restageCSVRow 是 --out 里的一行（也是 rollback 的输入行）。
type restageCSVRow struct {
	ID              uint64
	Dom             string
	ResourceType    string
	SiteCode        string
	OldPositionCode string
	NewPositionCode string
	OldCode         string
	NewCode         string
	Status          string
	Reason          string
}

// ---------------------------------------------------------------------------
// flags
// ---------------------------------------------------------------------------

// parseRestageFlags 解析并校验 flags（纯函数，便于单测：不碰 DB、不碰 os.Args、
// 不读映射表文件 —— 映射表的内容校验在 loadSiteAZMap，那一步失败也是退 1）。
func parseRestageFlags(args []string) (restageOptions, error) {
	fs := flag.NewFlagSet(restageSubcommand, flag.ContinueOnError)
	// 参数错误由本函数往 stderr 打一行说明；flag 包的 usage 噪声会混进摘要。
	fs.SetOutput(io.Discard)
	dryRun := fs.Bool("dry-run", true, "只规划不写库（缺省即此档）")
	apply := fs.Bool("apply", false, "真正写库（唯一能写库的开关）")
	siteAZMap := fs.String("site-az-map", "",
		"站点→AZ 位置码映射 CSV（site_code,az_code 两列；dry-run / apply 必需）")
	batch := fs.Int("batch", restageDefaultBatch, "落库/审计的批大小（1..1000）")
	dom := fs.String("dom", "", "只处理该中心（形如 dom:2）；空 = 全部")
	limit := fs.Int("limit", 0, "只取 id 最小的 N 行做试跑；0 = 不限")
	out := fs.String("out", "", "逐行 old→new 映射 CSV 路径（缺省 ./restage-province-codes-<UTC>.csv）")
	rollback := fs.String("rollback", "", "按给定 CSV 反向回滚（与 --apply / --dry-run 互斥）")
	actor := fs.String("actor", "system", "写进 audit_logs.user_email")
	timeout := fs.Duration("timeout", restageDefaultTimeout, "整个跑批的 ctx 上限")
	if err := fs.Parse(args); err != nil {
		return restageOptions{}, fmt.Errorf("%s: %w", restageSubcommand, err)
	}
	if fs.NArg() > 0 {
		return restageOptions{}, fmt.Errorf("%s: unexpected argument %q", restageSubcommand, fs.Arg(0))
	}
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })

	// `--apply --dry-run` 同时给：报错而不是"apply 赢"。缺省就是 dry-run，
	// 同时给这两个说明操作者在猜哪个开关生效 —— 这种时候最安全的答案是停下来。
	if *apply && set["dry-run"] {
		return restageOptions{}, fmt.Errorf("%s: --apply 与 --dry-run 不能同时给（默认即 dry-run，要写库请只给 --apply）",
			restageSubcommand)
	}
	if *rollback != "" && (*apply || set["dry-run"]) {
		return restageOptions{}, fmt.Errorf("%s: --rollback 与 --apply / --dry-run 互斥", restageSubcommand)
	}
	if *batch < restageMinBatch || *batch > restageMaxBatch {
		return restageOptions{}, fmt.Errorf("%s: --batch 必须在 %d..%d 之间（给了 %d）",
			restageSubcommand, restageMinBatch, restageMaxBatch, *batch)
	}
	if *limit < 0 {
		return restageOptions{}, fmt.Errorf("%s: --limit 不能为负（给了 %d）", restageSubcommand, *limit)
	}
	if *timeout <= 0 {
		return restageOptions{}, fmt.Errorf("%s: --timeout 必须为正", restageSubcommand)
	}
	actorName := strings.TrimSpace(*actor)
	if actorName == "" {
		return restageOptions{}, fmt.Errorf("%s: --actor 不能为空", restageSubcommand)
	}
	mapPath := strings.TrimSpace(*siteAZMap)
	rollbackPath := strings.TrimSpace(*rollback)
	// 映射表是**规划的必需输入**（位置段只从它来）。回滚档不需要它（回滚要换回
	// 什么写在 CSV 里），所以这里只在"非回滚"时强制 —— 回滚不必再传一次映射表。
	if rollbackPath == "" && mapPath == "" {
		return restageOptions{}, fmt.Errorf("%s: --site-az-map 必需（dry-run / apply 都要靠它查站点→AZ 位置码）",
			restageSubcommand)
	}
	outPath := strings.TrimSpace(*out)
	if outPath == "" {
		outPath = defaultRestageOutPath(time.Now())
	}
	return restageOptions{
		DryRun:    *dryRun && !*apply,
		Apply:     *apply,
		SiteAZMap: mapPath,
		Batch:     *batch,
		Dom:       strings.TrimSpace(*dom),
		Limit:     *limit,
		Out:       outPath,
		Rollback:  rollbackPath,
		Actor:     actorName,
		Timeout:   *timeout,
	}, nil
}

// defaultRestageOutPath 是缺省的 --out：`./restage-province-codes-<UTC 时间>.csv`。
func defaultRestageOutPath(now time.Time) string {
	return "./" + restageSubcommand + "-" + now.UTC().Format(restageOutTimeLayout) + ".csv"
}

// ---------------------------------------------------------------------------
// 站点 → AZ 位置码映射表
// ---------------------------------------------------------------------------

// parseSiteAZMapRecords 把 CSV 记录解析成 `site_code → az_code` 映射（纯函数）。
//
// 取值口径（docs/21 §4.2「位置段来源」）：
//
//	表头   首行可以是 `site_code,az_code`（大小写不敏感）—— 有人带有人不带，两种都收
//	每行   恰好 2 列（多列/少列 = 报错，不猜哪列是哪个）
//	site   trim + **大写归一**（`acc-a-site-cab01` → `ACC-A-SITE-CAB01`）
//	az     必须命中 `^AZ\d{4}$`（Q-01）。**不做大小写归一**：`az0599` 是要报错的
//	       输入，不是要"顺手修好"的输入
//	重复   同一 `site_code` 出现两次 → 报错（哪怕 az 一样：让人去改文件，别替
//	       他决定留哪一条）
//	共码   同一 `az_code` 被多个站点共用是**预期**（4 个隧道站共 `AZ0599`，
//	       docs/21 Q-02 已答）—— 不算重复
//	空行   全空行跳过（手写的文件常留空行）；整表为空 → 报错
//
// 为什么会报错而不是"跳过坏行"：映射表错了，133 行的位置段就是错的，而位置段
// 印在标签上（docs/17 §A-3「绝不猜值」）。坏一行就退 1，让操作者改完再跑。
func parseSiteAZMapRecords(records [][]string) (map[string]string, error) {
	out := map[string]string{}
	lineOf := map[string]int{}
	seenData := false
	for i, rec := range records {
		line := i + 1
		fields := make([]string, 0, len(rec))
		for _, f := range rec {
			// BOM 只可能出现在文件首字段（Excel 导出的 CSV 常带）。
			fields = append(fields, strings.TrimSpace(strings.TrimPrefix(f, "\ufeff")))
		}
		if restageAllEmpty(fields) {
			continue
		}
		// 表头只认**第一条有内容的记录**，免得把数据行里的 "site_code" 当表头吃掉。
		if !seenData && restageIsSiteAZHeader(fields) {
			seenData = true
			continue
		}
		seenData = true
		if len(fields) != 2 {
			return nil, fmt.Errorf("第 %d 行列数 = %d, want 2（site_code,az_code）", line, len(fields))
		}
		site := strings.ToUpper(fields[0])
		az := fields[1]
		if site == "" {
			return nil, fmt.Errorf("第 %d 行 site_code 为空", line)
		}
		if !bizmechops.IsAzigPositionCode(az) {
			return nil, fmt.Errorf("第 %d 行 az_code %q 非法（必须形如 AZ0599）", line, az)
		}
		if prev, dup := lineOf[site]; dup {
			return nil, fmt.Errorf("第 %d 行 site_code %q 重复（第 %d 行已给过）", line, site, prev)
		}
		lineOf[site] = line
		out[site] = az
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("映射表为空（至少要有一条 site_code,az_code）")
	}
	return out, nil
}

// restageAllEmpty 判断一条记录是不是全空（csv.Reader 不跳空白行，手写的文件常留）。
func restageAllEmpty(fields []string) bool {
	for _, f := range fields {
		if f != "" {
			return false
		}
	}
	return true
}

// restageIsSiteAZHeader 判断这条记录是不是表头 `site_code,az_code`。
func restageIsSiteAZHeader(fields []string) bool {
	if len(fields) != 2 {
		return false
	}
	return strings.EqualFold(fields[0], "site_code") && strings.EqualFold(fields[1], "az_code")
}

// loadSiteAZMap 读并校验 `--site-az-map` 文件（读不到 = 退 1，不是"当成空表"）。
func loadSiteAZMap(path string) (map[string]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open site-az map %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()
	r := csv.NewReader(f)
	// 容忍列数不一致：列数由 parseSiteAZMapRecords 给出带行号的报错（更可读）。
	r.FieldsPerRecord = -1
	records, err := r.ReadAll()
	if err != nil {
		return nil, fmt.Errorf("read site-az map %s: %w", path, err)
	}
	m, err := parseSiteAZMapRecords(records)
	if err != nil {
		return nil, fmt.Errorf("site-az map %s: %w", path, err)
	}
	return m, nil
}

// restagePositionOf 造"行 → 目标位置码"的查表函数（闭包只读映射表）。
//
// **绝不回落成行上的 `equip_position_code`**：47 的 133 行那一列现在是 `ACC-*`
// 站点码，回落就等于把旧形态又写回主码（那样 isTarget 永远为假、重跑永远不
// 幂等）。站点码缺失 / 不在表里 → 空串 = `skippedNoMapping`。
func restagePositionOf(siteMap map[string]string) func(*mechopsmodel.Resource) (string, string) {
	return func(r *mechopsmodel.Resource) (string, string) {
		if r == nil {
			return "", bizmechops.RestageReasonNoMapping
		}
		key := strings.ToUpper(strings.TrimSpace(r.SiteCode))
		if key == "" {
			return "", bizmechops.RestageReasonNoMapping
		}
		az, ok := siteMap[key]
		if !ok || az == "" {
			return "", bizmechops.RestageReasonNoMapping
		}
		return az, ""
	}
}

// ---------------------------------------------------------------------------
// 入口
// ---------------------------------------------------------------------------

// runRestageProvinceCodes 是子命令的入口，返回进程退出码。
func runRestageProvinceCodes(args []string) int {
	opts, err := parseRestageFlags(args)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return restageExitFatal
	}
	// 映射表在**碰库之前**读并校验完：一个坏映射（非法 AZ 码 / 重复站点）必须
	// 在 dry-run 之前就退 1，不能"跑到一半才发现映射读不进来"。
	siteMap := map[string]string{}
	if opts.SiteAZMap != "" {
		siteMap, err = loadSiteAZMap(opts.SiteAZMap)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", restageSubcommand, err)
			return restageExitFatal
		}
	}
	// 这个 logger 只交给 dbx.Open（它的 GORM logger 写 stdout 的 SQL 逐句日志）。
	// 摘要是我们自己的 stderr 文本，不经过 slog。
	log := logger.New(slog.LevelWarn)
	// 复用 recode 的 openRecodeDB：同一个 DB 端口解析（config.Load → dbx.Open，
	// open + ping）、同样**不**跑 migration。
	db, closeDB, err := openRecodeDB(log)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", restageSubcommand, err)
		return restageExitFatal
	}
	defer closeDB()

	ctx, cancel := context.WithTimeout(context.Background(), opts.Timeout)
	defer cancel()
	if opts.Rollback != "" {
		return runRestageRollback(ctx, db, opts)
	}
	return runRestagePlan(ctx, db, opts, siteMap)
}

// ---------------------------------------------------------------------------
// dry-run / apply
// ---------------------------------------------------------------------------

// runRestagePlan 是"取数 → 一次性规划（含跳过/已达标）→ 排除已占码 →
// (dry-run 写 CSV) 或 (apply 分批两列 CAS + 每批审计) → 摘要"。
func runRestagePlan(ctx context.Context, db *gorm.DB, o restageOptions, siteMap map[string]string) int {
	if len(siteMap) == 0 {
		// parseRestageFlags 已经强制了 --site-az-map；走到这里说明调用方绕过了它
		// （或文件里 0 条有效映射）。空映射会让 150 行全落 skippedNoMapping 并
		// 静默"看起来正常"，所以这里硬退。
		fmt.Fprintf(os.Stderr, "%s: 映射表为空，拒绝规划\n", restageSubcommand)
		return restageExitFatal
	}
	repo := mechopsdata.New(db)
	rows, err := repo.ListResourcesForRestage(ctx, o.Dom, o.Limit)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", restageSubcommand, err)
		return restageExitFatal
	}
	// 一次性规划（**不可分批**：见文件头第 3 条）。isTarget 传 nil = 用 biz 的
	// 默认判据（并集合法 && 位置段 `AZ\d{4}`）。
	plan, skippedExisting, skippedMissing, skippedNoMapping := bizmechops.PlanPositionRestage(
		rows,
		func(r *mechopsmodel.Resource) string {
			return bizmechops.SystemCodeOfResourceType(r.ResourceType)
		},
		restagePositionOf(siteMap),
		nil,
	)
	reserved, err := repo.ListReservedCodes(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", restageSubcommand, err)
		return restageExitFatal
	}
	// 要改的行（不进 skipped 的那些）；摘要里的 `planned` 就是这个数（47 预期 133）。
	cw, err := newRestageCSVWriter(o.Out)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", restageSubcommand, err)
		return restageExitFatal
	}
	defer cw.close()

	if !o.Apply {
		// dry-run：只写 CSV + 摘要。**不写库，也不写审计。**
		applied := 0
		conflicts := 0
		for _, p := range plan {
			row := restageDryRunRow(p, reserved)
			if row.Status == restageStatusConflict {
				conflicts++
			}
			if err := cw.write(row); err != nil {
				fmt.Fprintf(os.Stderr, "%s: %v\n", restageSubcommand, err)
				return restageExitFatal
			}
		}
		if err := cw.closeErr(); err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", restageSubcommand, err)
			return restageExitFatal
		}
		fmt.Fprint(os.Stderr, formatRestageRunSummary("dry-run", o, rows, plan,
			applied, conflicts, skippedExisting, skippedMissing, skippedNoMapping))
		if conflicts > 0 {
			return restageExitConflict
		}
		return restageExitOK
	}

	// apply：先把"不会改库"的行写进 CSV（跳过行 + 目标码已被占的行 —— 跳过行
	// 必须进 CSV，不然"150 只改了 133"要靠人猜），再对剩下的分批两列 CAS。
	applied := 0
	conflicts := 0
	applyTargets := make([]bizmechops.PositionRestagePlanRow, 0, len(plan))
	for _, p := range plan {
		row, noop := restageNoopRow(p, reserved)
		if !noop {
			applyTargets = append(applyTargets, p)
			continue
		}
		if row.Status == restageStatusConflict {
			conflicts++
		}
		if err := cw.write(row); err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", restageSubcommand, err)
			return restageExitFatal
		}
	}
	batchNo := 0
	for start := 0; start < len(applyTargets); start += o.Batch {
		end := start + o.Batch
		if end > len(applyTargets) {
			end = len(applyTargets)
		}
		batch := applyTargets[start:end]
		batchNo++
		batchApplied, batchConflicts := 0, 0
		for _, p := range batch {
			if cerr := ctx.Err(); cerr != nil {
				fmt.Fprintf(os.Stderr, "%s: ctx: %v（已落库 %d 行，重跑即续跑）\n",
					restageSubcommand, cerr, applied)
				return restageExitFatal
			}
			row := restageCSVRowOf(p)
			// 两列同谓词 CAS：`WHERE resource_code = old_code AND
			// equip_position_code = old_position_code`。别人动过任一列 → 0 行
			// 受影响（cas_miss），绝不覆盖。
			ok, aerr := repo.ReassignResourceCodeAndPosition(ctx, p.ResourceID,
				p.OldCode, p.OldPositionCode, p.NewCode, p.NewPositionCode)
			switch {
			case aerr != nil && errors.Is(aerr, errs.ErrConflict):
				row.Status, row.Reason = restageStatusConflict, recodeReasonDuplicate
				batchConflicts++
				conflicts++
			case aerr != nil:
				// 非撞键的数据库错误：停下来（不能跳过，否则 CSV 与库对不上）。
				fmt.Fprintf(os.Stderr, "%s: apply id=%d: %v\n", restageSubcommand, p.ResourceID, aerr)
				return restageExitFatal
			case !ok:
				row.Status, row.Reason = restageStatusConflict, recodeReasonCASMiss
				batchConflicts++
				conflicts++
			default:
				row.Status = restageStatusApplied
				batchApplied++
				applied++
			}
			if err := cw.write(row); err != nil {
				fmt.Fprintf(os.Stderr, "%s: %v\n", restageSubcommand, err)
				return restageExitFatal
			}
		}
		// 每批 1 行审计。写失败立即 exit 2：换码而无留痕是这张表存在的理由。
		payload := map[string]any{
			"stage": restageAuditStage, "direction": restageAuditDirectionRestage,
			"batch": batchNo, "dom": o.Dom, "planned": len(applyTargets),
			"applied": batchApplied, "conflicts": batchConflicts,
			"attempted": len(batch), "map": o.SiteAZMap, "out": o.Out,
		}
		if err := writeRestageAudit(ctx, db, o, payload, batch[0].ResourceID,
			batch[len(batch)-1].ResourceID,
			fmt.Sprintf("AZ 位置码重赋 第 %d 批", batchNo)); err != nil {
			fmt.Fprintf(os.Stderr, "%s: audit write failed（第 %d 批）：%v\n",
				restageSubcommand, batchNo, err)
			return restageExitConflict
		}
	}
	if err := cw.closeErr(); err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", restageSubcommand, err)
		return restageExitFatal
	}
	fmt.Fprint(os.Stderr, formatRestageRunSummary("apply", o, rows, plan,
		applied, conflicts, skippedExisting, skippedMissing, skippedNoMapping))
	if conflicts > 0 {
		return restageExitConflict
	}
	return restageExitOK
}

// restageCSVRowOf 把一行计划投影成 CSV 行（status/reason 由调用方填）。
func restageCSVRowOf(p bizmechops.PositionRestagePlanRow) restageCSVRow {
	return restageCSVRow{
		ID: p.ResourceID, Dom: p.Dom, ResourceType: p.ResourceType, SiteCode: p.SiteCode,
		OldPositionCode: p.OldPositionCode, NewPositionCode: p.NewPositionCode,
		OldCode: p.OldCode, NewCode: p.NewCode,
	}
}

// restageNoopRow 处理"这一行不会写库"的两类情况，返回 (CSV 行, 是否要跳过写库)：
//
//	计划里的跳过行   → skipped + reason（already_target / no_mapping / missing_meta /
//	                   seq_exhausted）
//	目标码已被占     → conflict + reserved_by_soft_deleted（含软删行占的号 ——
//	                   标签还贴在现场，一律不回收，与 T-66b 同纪律）
//
// 返回 noop=false 表示这一行要走 CAS（status 由 CAS 结果决定）。
func restageNoopRow(p bizmechops.PositionRestagePlanRow,
	reserved map[string]struct{}) (restageCSVRow, bool) {
	row := restageCSVRowOf(p)
	if p.Skip {
		row.Status, row.Reason = restageStatusSkipped, p.Reason
		return row, true
	}
	if _, taken := reserved[p.NewCode]; taken {
		row.Status, row.Reason = restageStatusConflict, recodeReasonReserved
		return row, true
	}
	return row, false
}

// restageDryRunRow 是 dry-run 档的一行：跳过 / 被占沿用 restageNoopRow 的口径，
// 其余写 `planned`。
//
// 抽成纯函数是为了在没有 DB 的单测里钉住这条口径 —— 全写 planned 的话 47 上
// dry-run 的 CSV 会是 150 行 planned / 0 skipped，与同一份摘要里的
// `planned=133 skippedMissing=17` 对不上（T-66c 的 QA-R4-03 就是这个坑）。
func restageDryRunRow(p bizmechops.PositionRestagePlanRow, reserved map[string]struct{}) restageCSVRow {
	row, noop := restageNoopRow(p, reserved)
	if !noop {
		row.Status = restageStatusPlanned
	}
	return row
}

// formatRestageRunSummary 把摘要交给 biz 的纯函数渲染（dry-run 与 apply 打同一份口径）。
func formatRestageRunSummary(mode string, o restageOptions, rows []*mechopsmodel.Resource,
	plan []bizmechops.PositionRestagePlanRow, applied, conflicts,
	skippedExisting, skippedMissing, skippedNoMapping int) string {
	planned := 0
	for _, p := range plan {
		if !p.Skip {
			planned++
		}
	}
	counts, unmapped := bizmechops.CountResourcesByType(rows)
	return bizmechops.FormatRestageSummary(bizmechops.RestagePlanSummary{
		Mode: mode, Total: len(rows), Planned: planned, Applied: applied,
		SkippedExisting: skippedExisting, SkippedMissing: skippedMissing,
		SkippedNoMapping: skippedNoMapping, Conflicts: conflicts,
		ByPrefix:       bizmechops.CountRestageByPrefix(plan),
		ByResourceType: counts, UnmappedTypes: unmapped,
		Sample:  bizmechops.RestageSamples(plan, restageSampleRows),
		OutPath: o.Out,
	})
}

// ---------------------------------------------------------------------------
// rollback
// ---------------------------------------------------------------------------

// restageRollbackTargets 从 CSV 里挑出可回滚的行：**只认 `status=applied`**。
//
// planned（dry-run 没写库）/ skipped（没改成）/ conflict（没改成）/ reverted
// （上一轮回滚的产物）都不在回滚范围里。特别是 reverted：回滚产物再喂
// `--rollback` 时 targets=0，调用方走"没有可回滚的内容"分支 —— 这是防二次
// 回滚的机制本身（与 T-66c / O-R5-1 同口径）。
//
// 另加一条（C2 特有）：`new_code` 与 `new_position_code` 必须非空 —— 它们是
// 反向 CAS 的**谓词**。空串谓词不是"匹配不到"，而是"把一批空位置码的行一起
// 换掉"的隐患（ReassignResourceCodeAndPosition 也会 ErrInvalid，这里先挡一道）。
//
// 抽成纯函数是为了在本机单测（cmd/ongrid 含 onnxruntime cgo，本机编不了）。
func restageRollbackTargets(rows []restageCSVRow) []restageCSVRow {
	targets := make([]restageCSVRow, 0, len(rows))
	for _, r := range rows {
		if r.Status != restageStatusApplied {
			continue
		}
		if strings.TrimSpace(r.NewCode) == "" || strings.TrimSpace(r.NewPositionCode) == "" {
			continue
		}
		targets = append(targets, r)
	}
	return targets
}

// runRestageRollback 按 CSV 里 `status=applied` 的行做**反向两列 CAS**（新→旧）。
//
// 三条限制（与 T-66b/backfill 一致）：
//
//	期间被改过码/位置码/被删的行 → cas_miss 跳过（不覆盖别人的改动）
//	`legacy_code` **不回滚**（它不是"上一版省标码"，docs/21 §5.3）
//	所以回滚之后 `std_azig` 回到 0、`std_union` 仍 133；期间新审批的单可能已占
//	新号段 → 回滚后**必须重跑 dry-run 复核**（docs/21 R-5）
//
// 产物 CSV 里成功行的 status 写 `reverted`（不是 `applied`）：这份 CSV 的方向
// 是反向的（old/new 已互换），写成 applied 就等于发了一张"可以被二次回滚"的凭据。
//
// 字典与 `equip_position`（位置名称列）一个字都不碰：C1 落的 `equ_position v3`
// **撤不掉**（docs/21 R-6），回滚只动资源行上的两列。
func runRestageRollback(ctx context.Context, db *gorm.DB, o restageOptions) int {
	rows, err := readRestageCSV(o.Rollback)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", restageSubcommand, err)
		return restageExitFatal
	}
	targets := restageRollbackTargets(rows)
	if len(targets) == 0 {
		fmt.Fprintf(os.Stderr, "%s: %s 里没有 status=%s 的行，没有可回滚的内容\n",
			restageSubcommand, o.Rollback, restageStatusApplied)
		return restageExitOK
	}
	repo := mechopsdata.New(db)
	cw, err := newRestageCSVWriter(o.Out)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", restageSubcommand, err)
		return restageExitFatal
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
				fmt.Fprintf(os.Stderr, "%s: ctx: %v\n", restageSubcommand, cerr)
				return restageExitFatal
			}
			// 反向：这一行的"旧码/旧位置码"是**当前**挂在库里的那组（CSV 的 new_*），
			// "新码/新位置码"是要换回去的那组（CSV 的 old_*）。
			out := restageCSVRow{
				ID: t.ID, Dom: t.Dom, ResourceType: t.ResourceType, SiteCode: t.SiteCode,
				OldPositionCode: t.NewPositionCode, NewPositionCode: t.OldPositionCode,
				OldCode: t.NewCode, NewCode: t.OldCode,
			}
			ok, rerr := repo.ReassignResourceCodeAndPosition(ctx, t.ID,
				t.NewCode, t.NewPositionCode, t.OldCode, t.OldPositionCode)
			switch {
			case rerr != nil && errors.Is(rerr, errs.ErrConflict):
				out.Status, out.Reason = restageStatusConflict, recodeReasonDuplicate
				batchMiss++
				casMiss++
			case rerr != nil:
				fmt.Fprintf(os.Stderr, "%s: rollback id=%d: %v\n", restageSubcommand, t.ID, rerr)
				return restageExitFatal
			case !ok:
				out.Status, out.Reason = restageStatusConflict, recodeReasonCASMiss
				batchMiss++
				casMiss++
			default:
				// `reverted` 而不是 `applied`（O-R5-1 / T-66c）：这份 CSV 是反向的。
				out.Status = restageStatusReverted
				batchRestored++
				restored++
			}
			if err := cw.write(out); err != nil {
				fmt.Fprintf(os.Stderr, "%s: %v\n", restageSubcommand, err)
				return restageExitFatal
			}
		}
		payload := map[string]any{
			"stage": restageAuditStage, "direction": restageAuditDirectionRollback,
			"batch": batchNo, "dom": o.Dom, "planned": len(targets),
			"applied": batchRestored, "conflicts": batchMiss, "attempted": len(batch),
			"map": o.SiteAZMap, "out": o.Out, "source": o.Rollback,
		}
		if err := writeRestageAudit(ctx, db, o, payload, batch[0].ID,
			batch[len(batch)-1].ID,
			fmt.Sprintf("AZ 位置码回滚 第 %d 批", batchNo)); err != nil {
			fmt.Fprintf(os.Stderr, "%s: audit write failed（回滚第 %d 批）：%v\n",
				restageSubcommand, batchNo, err)
			return restageExitConflict
		}
	}
	if err := cw.closeErr(); err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", restageSubcommand, err)
		return restageExitFatal
	}
	fmt.Fprintf(os.Stderr,
		"restage-province-codes: rollback source=%s targets=%d restored=%d cas_miss=%d out=%s\n",
		o.Rollback, len(targets), restored, casMiss, o.Out)
	if casMiss > 0 {
		return restageExitConflict
	}
	return restageExitOK
}

// ---------------------------------------------------------------------------
// 审计
// ---------------------------------------------------------------------------

// writeRestageAudit 写**一批**的 1 行审计（走既有 Repo.Insert 才保住哈希链）。
//
// 字段填充（与 writeRecodeAudit 逐字段同形 —— C2 复用同一个 action，只是
// payload 里多了 `stage` / `direction` / `map`）：
//
//	action        mechops_code_reassign（**复用**，不新增常量 → action 仍是 10）
//	resource_type "mechops_resource"
//	resource_id   "ids:<first>-<last>"（一批行的 id 区间，逐行 old→new 在 CSV 里）
//	resource_name "AZ 位置码重赋 第 N 批" / "AZ 位置码回滚 第 N 批"
//	user_email    --actor（缺省 system）；role 固定 "system"；user_id 留 NULL
//	status        success
//	payload_json  {stage, direction, batch, dom, planned, applied, conflicts,
//	               attempted, map, out[, source]}
//
// ⚠️ 这份实现是**故意重写**而不是把 writeRecodeAudit 抽出来共用：抽的那一下
// 要改 recode_province_codes.go，而 T-66b 与它的单测是本次改动的回归面
// （docs/21 R-7）—— 二十行字段赋值换"recode 文件一行不改"是划算的。
// 两边字段**必须逐字对齐**（action / resource_type / role / status / resource_id
// 形状），C2 的审计筛查 SQL 与 T-66b 共用同一套 where。
//
// 失败**上抛**（调用方 exit 2）：审计写不进去还继续换码，等于那张表没存在过。
func writeRestageAudit(ctx context.Context, db *gorm.DB, o restageOptions,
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
// CSV（10 列，自己一套读写；**不复用 readRecodeCSV**）
// ---------------------------------------------------------------------------

// restageCSVWriter 是"逐行 append + flush"的 CSV 写手（同 recode：apply 是长跑，
// 中断时 CSV 必须已经写到断点 —— 那份文件是回滚依据）。
type restageCSVWriter struct {
	f      *os.File
	w      *csv.Writer
	closed bool
}

// newRestageCSVWriter 建文件（父目录不存在则创建 —— 允许 `--out=/tmp/x/y.csv`
// 这类路径，而不是要操作者先 mkdir），写表头并 flush。
func newRestageCSVWriter(path string) (*restageCSVWriter, error) {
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
	if err := w.Write(restageCSVHeader); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("write csv header: %w", err)
	}
	w.Flush()
	if err := w.Error(); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("flush csv header: %w", err)
	}
	return &restageCSVWriter{f: f, w: w}, nil
}

// write 追一行并立即 flush。
func (c *restageCSVWriter) write(r restageCSVRow) error {
	if err := c.w.Write([]string{
		strconv.FormatUint(r.ID, 10), r.Dom, r.ResourceType, r.SiteCode,
		r.OldPositionCode, r.NewPositionCode, r.OldCode, r.NewCode,
		r.Status, r.Reason,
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
func (c *restageCSVWriter) closeErr() error {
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
func (c *restageCSVWriter) close() { _ = c.closeErr() }

// restageCSVRequiredColumns 是回滚读 CSV 必需的列。
//
// 为什么比 recode 多两列：回滚要做**两列**反向 CAS（新位置段 → 旧位置段），
// 没有 `old_position_code` / `new_position_code` 就还原不了位置码。
var restageCSVRequiredColumns = []string{
	"id", "old_position_code", "new_position_code", "old_code", "new_code", "status",
}

// readRestageCSV 读一份 restage 的 --out 文件（回滚的输入）。按**列名**取值，
// 不按位置：将来加一列不该让旧的 CSV 读错。
func readRestageCSV(path string) ([]restageCSVRow, error) {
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
	for _, need := range restageCSVRequiredColumns {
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
	out := make([]restageCSVRow, 0, len(records)-1)
	for _, rec := range records[1:] {
		idRaw := at(rec, "id")
		if idRaw == "" {
			// 尾随空行（手改过的文件）：跳过而不是整份报错。
			continue
		}
		id, cerr := strconv.ParseUint(idRaw, 10, 64)
		if cerr != nil {
			return nil, fmt.Errorf("rollback csv %s: bad id %q: %w", path, idRaw, cerr)
		}
		out = append(out, restageCSVRow{
			ID: id, Dom: at(rec, "dom"), ResourceType: at(rec, "resource_type"),
			SiteCode:        at(rec, "site_code"),
			OldPositionCode: at(rec, "old_position_code"), NewPositionCode: at(rec, "new_position_code"),
			OldCode: at(rec, "old_code"), NewCode: at(rec, "new_code"),
			Status: at(rec, "status"), Reason: at(rec, "reason"),
		})
	}
	// 按 id 升序：回滚的批边界与审计的 id 区间要能对得上。
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}
