package store

// ---------------------------------------------------------------------------
// T-66c：编码字典的**幂等追加**（`EnsureCodeDictEntries`）
//
// 为什么需要它：T-66c 给 150 行存量补两码，补出来的码必须**在字典里**，否则
// 后续提交/审批路径的 `code_dict_missing` 会把它们判成"字典不认的码"。而字典
// 变更在这个仓库只有一条合法通道 —— 追加版本（R-109-6：字典变更走版本，未
// 生效版本不可用）。CLI 手工走 HTTP `POST /code-dict/versions` 要先起服务、
// 要 A 角色的令牌，而 `backfill-code-meta` 是维护子命令（不启 HTTP）；所以
// 这里给一个 store 层的幂等入口，走的是**同一张表、同一个唯一键、同一套版本
// 语义**，审计里看得见来路（owner = --actor、remark 写明 docs/18）。
//
// 五条口径（docs/17 §A-4，逐条对着写）：
//
//  1. **判定"已有"复用 biz.DictCodeExists**（基础字典 ∪ 全部版本，含未生效与
//     历史），不在这里另写一份判重 —— 两份判重迟早在"未生效版本算不算已有"
//     上漂开，而那个漂开的症状是同一个码被录进两版。
//  2. **幂等**：toAdd 为空 → no-op（Created=false），返回当前最新版本号，
//     重复执行零写入。
//  3. **版本号**：NextDictVersion(MaxDictVersion(dictType))（MaxDictVersion 是
//     Unscoped 的 —— 软删的版本也不复用号）。
//  4. **effective_at = now（立即生效）**：不排期。DictHasCode 用
//     EffectiveAt.After(now) 判断可用，立即生效的新版本自然并入。
//  5. **并发靠 uk_code_dict_ver (dict_type, version, delete_marker) 兜底**：
//     撞键 → 重新 ListDictVersions 重算，最多 3 轮。三轮够了：并发方必然已
//     写入一个包含同批码的新版本，第二轮就会算出 toAdd 为空 → no-op。
//
// ⚠️ **不可撤销性**：`mechops_code_dict_versions` 是追加式的，没有删除路径；
// docs/22 之后**可以停用**（新版本的 `deprecated_codes_json`），但停用只是把它
// 从"可选集合"里拿掉、**不删行也不可逆**，而 `DictCodeExists` 连停用的码也算
// "已存在" → **一旦写入，这个码永久属于该字典**。所以这里的条目必须是定稿值；
// CLI 的 dry-run 必须先核 `dict:` 段（回滚只能清资源列，撤不掉字典条目）。
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

const (
	// codeDictMaxEntriesPerVersion 是单版条目上限（与用例层
	// AddCodeDictVersion 的 `len(AddedCodes) > 200` 一致 —— 超了自动切版，
	// 而不是让一整批 300 条条目撞 400）。
	codeDictMaxEntriesPerVersion = 200
	// codeDictExtendMaxRounds 是撞 uk_code_dict_ver 后的总轮数上限。
	codeDictExtendMaxRounds = 3
	// codeDictEntryNameMaxLen 是条目名长度上限（与 AddCodeDictVersion 的
	// `len(name) > 128` 一致；列宽 size:128 超了 MySQL 会报 1406）。
	codeDictEntryNameMaxLen = 128
)

// codeDictEmptyDeprecatedJSON 是"这一版没有停用条目"的确定值（`"[]"`）。
//
// 为什么写 "[]" 而不是留 NULL（docs/22 §4.1 的写侧纪律）：`deprecated_codes_json`
// 是**加列**，NULL 的含义只有一个 —— "这一行是在加列之前写进去的"。新行再写
// NULL 就把那个含义冲掉了，排查时会当成漏迁移。读侧两种都当空集
// （biz.DictVersionDeprecatedEntries），所以这里是"纪律"不是"正确性"。
func codeDictEmptyDeprecatedJSON() *string {
	empty := biz.DictEntriesJSON(nil) // "[]"
	return &empty
}

// EnsureCodeDictEntries 把 entries 里"库里还没有的码"追加成 v{n+1}（幂等）。
//
// 返回：Created(是否真新增了一版) / Version(结果版本号) / Added(新增条数) /
// Skipped(已有条数) / Entries(实际写入新版的条目)。
//
// 条目校验（逐条 biz.ValidDictCode + name 非空 + name ≤128）**整批失败**：
// 宁可停下来（errs.ErrInvalid，CLI exit 1），也不要把半个字典写进去。
//
// ownerID/owner/remark 由调用方给（CLI：owner = --actor、owner_id = 0；
// remark 写明「T-66c 存量补码（docs/18）」）—— 与 ensureCodeDictV1 的 system
// 行同形，审计里看得见来路。
func (r *Repo) EnsureCodeDictEntries(ctx context.Context, dictType string,
	entries []biz.DictEntry, ownerID uint64, owner, remark string) (biz.DictExtendResult, error) {
	dictType = strings.TrimSpace(dictType)
	if !biz.IsValidDictType(dictType) {
		return biz.DictExtendResult{}, fmt.Errorf("%w: dict_type must be one of %v",
			errs.ErrInvalid, biz.AllDictTypes())
	}
	// ① 整批校验（在碰库之前）。空 entries 也算 no-op 而不是错误：调用方可能
	//    查出来"这个中心一个站点都没有"，那不是参数错。
	batch, err := validateCodeDictEntries(dictType, entries)
	if err != nil {
		return biz.DictExtendResult{}, err
	}
	if len(batch) == 0 {
		// 没有可写的条目（调用方给了空清单）：返回当前版本号，零写入。
		cur, lerr := r.MaxDictVersion(ctx, dictType)
		if lerr != nil {
			return biz.DictExtendResult{}, fmt.Errorf("mechops: max dict version: %w", lerr)
		}
		return biz.DictExtendResult{Version: cur}, nil
	}
	now := time.Now()
	remark = strings.TrimSpace(remark)
	if len(remark) > biz.MaxRemarkLen {
		remark = remark[:biz.MaxRemarkLen]
	}
	owner = strings.TrimSpace(owner)

	// ② 最多 3 轮：撞 uk_code_dict_ver 就重读重算（并发方已写入同批码 →
	//    第二轮 toAdd 为空 → no-op）。
	rounds := 0
	for {
		rounds++
		versions, lerr := r.ListDictVersions(ctx, dictType)
		if lerr != nil {
			return biz.DictExtendResult{}, fmt.Errorf("mechops: list dict versions: %w", lerr)
		}
		maxVersion, merr := r.MaxDictVersion(ctx, dictType)
		if merr != nil {
			return biz.DictExtendResult{}, fmt.Errorf("mechops: max dict version: %w", merr)
		}
		toAdd, skipped := biz.PlanDictEntries(dictType, batch, versions)
		if len(toAdd) == 0 {
			// 幂等出口：库里的码已经齐了（或者并发方刚刚把它们写进去了）。
			return biz.DictExtendResult{
				Created: false, Version: maxVersion,
				Added: 0, Skipped: len(batch),
			}, nil
		}
		collided := false
		created := 0
		version := maxVersion
		written := make([]biz.DictEntry, 0, len(toAdd))
		for start := 0; start < len(toAdd); start += codeDictMaxEntriesPerVersion {
			end := start + codeDictMaxEntriesPerVersion
			if end > len(toAdd) {
				end = len(toAdd)
			}
			chunk := toAdd[start:end]
			next := biz.NextDictVersion(version)
			ver := &mechops.CodeDictVersion{
				DictType:       dictType,
				Version:        next,
				AddedCodesJSON: biz.DictEntriesJSON(chunk),
				// CLI 补码只**新增**条目，停用列是确定的空集（docs/22 §4.1 的
				// 写侧纪律：新行不写 NULL）。
				DeprecatedCodesJSON: codeDictEmptyDeprecatedJSON(),
				EffectiveAt:         now,
				OwnerID:             ownerID,
				Owner:               owner,
				Remark:              remark,
			}
			if cerr := r.CreateDictVersion(ctx, ver); cerr != nil {
				if errors.Is(cerr, errs.ErrConflict) {
					// 撞 uk_code_dict_ver：另一个写入方先占了 v{n+1}。
					// **已经写进去的前几片不回滚**（版本是追加式的、不可撤销），
					// 下一轮会基于新的 MaxDictVersion 继续，剩下的码不丢。
					collided = true
					break
				}
				return biz.DictExtendResult{}, fmt.Errorf("mechops: create dict version %s: %w", next, cerr)
			}
			version = next
			created += len(chunk)
			written = append(written, chunk...)
		}
		if collided {
			if rounds >= codeDictExtendMaxRounds {
				return biz.DictExtendResult{}, fmt.Errorf(
					"%w: code dict %s version collision persisted after %d rounds", errs.ErrConflict, dictType, rounds)
			}
			continue
		}
		return biz.DictExtendResult{
			Created: true, Version: version,
			// Added 是真正写进新版的条数；Skipped 是"库里已有 / 批内重复"而
			// 没写进去的条数（两个数加起来 = 入参条数）。
			Added: created, Skipped: len(skipped),
			Entries: written,
		}, nil
	}
}

// validateCodeDictEntries 逐条校验并归一条目（去首尾空白 + 保持入参顺序）。
//
// 一条不合法 → 整批失败（errs.ErrInvalid）：半个字典比没有字典更难查
// （"为什么 11 条里只有 6 条生效"）。
func validateCodeDictEntries(dictType string, entries []biz.DictEntry) ([]biz.DictEntry, error) {
	out := make([]biz.DictEntry, 0, len(entries))
	for _, e := range entries {
		code := strings.TrimSpace(e.Code)
		name := strings.TrimSpace(e.Name)
		if !biz.ValidDictCode(dictType, code) {
			return nil, fmt.Errorf("%w: code %q is not a valid %s code", errs.ErrInvalid, code, dictType)
		}
		if name == "" {
			return nil, fmt.Errorf("%w: name is required for code %q", errs.ErrInvalid, code)
		}
		if len(name) > codeDictEntryNameMaxLen {
			return nil, fmt.Errorf("%w: name is too long for code %q (max %d)",
				errs.ErrInvalid, code, codeDictEntryNameMaxLen)
		}
		out = append(out, biz.DictEntry{Code: code, Name: name})
	}
	return out, nil
}
