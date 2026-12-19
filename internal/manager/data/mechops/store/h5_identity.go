package store

// ---------------------------------------------------------------------------
// T-24 / DT-C-03：H5（现场端）登录的身份映射读侧。
//
// 一个关注点：**企微 userid → 平台用户**。它是 H5 登录链上唯一能把"企微里的人"
// 落到"平台用户"的地方，所以这里的三条判定写死如下：
//
//  1. **只认同 `mechops_technicians.wecom_user_id` 的精确匹配**。不猜、不回退格式、
//     不拿 userid 的数字当平台用户 ID（那是最容易利用的越权口子）。
//  2. **查不到 → (零值, false, nil)**。调用方据此返回 403 h5_identity_unmapped，
//     与"数据库挂了"（err != nil → 500）严格分开 —— 把基建故障说成"你没有账号"
//     会让人去申请权限，而真正该做的是看数据库。
//  3. **命中多行 → 拒绝**（errs.ErrConflict）。列上没有唯一索引（多行 `''`
//     会互相冲突），所以"重复绑定"必须在查询侧被挡住：谁能从 H5 登录这件事不允许
//     "随便挑一个" —— 静默挑一个等于把别人的身份发出去。
//
// 软删行不参与匹配（`delete_marker = 0`）：删掉/离聘的人不该还能登录。
// ---------------------------------------------------------------------------

import (
	"context"
	"fmt"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// 编译期保证 *Repo 实现 H5 的身份目录端口（bootstrap 把同一个 *Repo 交给
// 消费方，漏实现只会在打二进制时才暴露，而这台机器上 manager 二进制打不出来）。
var _ biz.H5IdentityDirectory = (*Repo)(nil)

// H5IdentityByWeComUserID 按企微 userid 查平台身份（H5 登录映射）。
//
// wecomUserID 的归一化（trim + 小写）在这里再做一次，而不是只依赖写入侧：
// 登录时传进来的是企微返回的原文，运维也可能用 SQL 直接改库 —— 读侧是自己
// 数据一致性的最后一道。
func (r *Repo) H5IdentityByWeComUserID(ctx context.Context, wecomUserID string) (biz.H5Identity, bool, error) {
	key := biz.NormalizeWeComUserID(wecomUserID)
	if key == "" {
		// 空 userid 永远不映射：否则一行 `wecom_user_id=''` 的档案会变成"谁都能登"。
		return biz.H5Identity{}, false, nil
	}
	var rows []mechops.Technician
	// Limit(2)：只需要区分 0 / 1 / 多行，把整表读出来没有意义（同 userid 重复
	// 绑定是运维错误，不是一个要"全量列出"的查询场景）。
	if err := r.ctx(ctx).Model(&mechops.Technician{}).
		Where("wecom_user_id = ? AND delete_marker = 0", key).
		Order("id asc").Limit(2).Find(&rows).Error; err != nil {
		return biz.H5Identity{}, false, err
	}
	switch len(rows) {
	case 0:
		return biz.H5Identity{}, false, nil
	case 1:
		row := rows[0]
		if row.UserID == 0 {
			// 档案挂在 user_id=0 上是脏数据（user_id 是必填的）：宁可拒登，
			// 也不能签发一枚 UserID=0 的 token（下游会把它当"未认证"）。
			return biz.H5Identity{}, false, nil
		}
		return biz.H5Identity{
			UserID: row.UserID,
			// UserName 取档案名（technician.name），不是 IAM 的 display_name：
			// 水印上的工号/姓名来自这一列（FieldUserLabel 空时回落到 user_id 十进制）。
			// 用档案名而不是 email，是因为"不拿 email 冒充姓名"是这张表定死过的口径。
			UserName: row.Name,
		}, true, nil
	default:
		return biz.H5Identity{}, false, fmt.Errorf(
			"%w: wecom_user_id %q 绑定了 %d 条技术员档案（ids %d,%d），H5 登录拒绝猜测，请先清理重复绑定",
			errs.ErrConflict, key, len(rows), rows[0].ID, rows[1].ID)
	}
}
