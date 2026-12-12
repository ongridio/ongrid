package mechops

import (
	cryptorand "crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// fmtErrorf wraps a sentinel with a stable slug, e.g.
// fmtErrorf(errs.ErrForbidden, "mechops.forbidden").
func fmtErrorf(sentinel error, format string, args ...any) error {
	return fmt.Errorf("%w: %s", sentinel, fmt.Sprintf(format, args...))
}

// validateAgainstSchema is a deliberately small JSON-Schema subset used to
// validate props_json against a type catalog's spec_schema_json. Supported
// keywords: type, required, properties.<key>.type, enum. Everything else is
// ignored so vendor-specific schemas never cause false rejections.
func validateAgainstSchema(schemaJSON, sampleJSON string) []string {
	var schema map[string]any
	if err := json.Unmarshal([]byte(schemaJSON), &schema); err != nil {
		return nil // unparseable schema: do not block writes
	}
	var sample map[string]any
	if err := json.Unmarshal([]byte(orEmpty(sampleJSON)), &sample); err != nil {
		return []string{"props_json must be a JSON object"}
	}
	out := []string{}
	if req, ok := schema["required"].([]any); ok {
		for _, r := range req {
			key, _ := r.(string)
			if key == "" {
				continue
			}
			if _, present := sample[key]; !present {
				out = append(out, "missing required field: "+key)
			}
		}
	}
	props, _ := schema["properties"].(map[string]any)
	for key, raw := range props {
		def, _ := raw.(map[string]any)
		if def == nil {
			continue
		}
		val, present := sample[key]
		if !present {
			continue
		}
		want, _ := def["type"].(string)
		if want != "" && !jsonTypeMatches(want, val) {
			out = append(out, fmt.Sprintf("field %s must be %s", key, want))
		}
		if enum, ok := def["enum"].([]any); ok && len(enum) > 0 {
			hit := false
			for _, e := range enum {
				if fmt.Sprint(e) == fmt.Sprint(val) {
					hit = true
					break
				}
			}
			if !hit {
				out = append(out, fmt.Sprintf("field %s must be one of the enum values", key))
			}
		}
	}
	return out
}

func orEmpty(s string) string {
	if strings.TrimSpace(s) == "" {
		return "{}"
	}
	return s
}

// jsonUnmarshalStrings decodes a JSON string array; a malformed value is
// reported so callers can decide to ignore the constraint.
func jsonUnmarshalStrings(raw string, out *[]string) error {
	return json.Unmarshal([]byte(raw), out)
}

// actionParam reads one operator-supplied action-spec key (expectation /
// rollback) out of the params map, tolerating a missing or non-string value.
func actionParam(params map[string]any, key string) string {
	if params == nil {
		return ""
	}
	if v, ok := params[key].(string); ok {
		return strings.TrimSpace(v)
	}
	return ""
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func jsonUnmarshalMaps(raw string, out *[]map[string]any) error {
	return json.Unmarshal([]byte(raw), out)
}

// orderNoSeq 是工单号的**进程内自增序号**（见 NewOrderNo）。
var orderNoSeq atomic.Uint64

// orderProcTag 是**进程级标识**，跨实例区分用（4 位小写十六进制）。
//
// ⚠️ **不要改回 `os.Getpid()%100`**：本项目是 docker compose 部署，容器里的主
// 进程 **PID 恒为 1**，所以 `pid%100` 在每个容器里都是 1。单实例无所谓，但一旦
// 起两个副本，所有实例的进程标识会**全部相同**，跨实例撞号就只剩"同一秒 + 序号
// 相同"两道，而两个副本的序号都从 1 开始、处理速率相近 —— 序号对齐是常态不是
// 巧合。于是窗口不是 1/100，而是**接近 1**，只是要等到扩容那天才暴露。这是最糟
// 的一类缺陷：单机测试永远绿，扩容当天开始偶发 500，没人会想到是工单号。
//
// 启动时用 crypto/rand 随机一次，则每个实例（不管 pid 是不是 1）天然不同：
// 65536 个取值，跨实例碰撞要"同一秒 + 标识相同 + 序号相同"三者同时成立。
//
// 注意这里是 **crypto/rand**（不是 math/rand）：本 Go 版本（1.24+）的
// `crypto/rand.Read` 不会返回错误，失败时 panic，所以不存在"读到全零标识"的
// 静默降级路径。
var orderProcTag = func() string {
	var b [2]byte
	cryptorand.Read(b[:]) //nolint:errcheck // crypto/rand.Read 不返回错误（失败即 panic）
	return hex.EncodeToString(b[:])
}()

// NewOrderNo 生成工单号，**所有建单路径共用**（告警 / 症状转单 / 现场报修 /
// 台账整改）。
//
// # 编号唯一性有两条路，按用途选一条，不要自己另发明
//
//  1. **时间戳 + 进程标识 + 进程内原子序号**（本函数）：编号大体有序、可读，
//     代价是要处理"容器里 PID 恒为 1"这类退化（见 orderProcTag）。
//  2. **时间戳 + 足够宽的随机**（见 inspection_uc.go 的 newInspectionRunCode）：
//     只需要唯一、不在乎顺序时更省心，且与时钟精度无关、不依赖进程状态。
//
// **两条路的共同点：时间戳只负责"什么时候"，唯一性必须另外给。**
// 这个坑已经踩过两次 —— 秒级时间戳在同一秒内撞（工单号），纳秒时间戳撞在墙钟
// 量化台阶上（Windows 约 512µs，巡检 run_code，QA 采样 20 万次里 199998 次
// 相邻结果相同）。**看起来精度够，不代表熵够。**
//
// 选型判据：需要按字典序粗排 / 需要"单调感"→ 走第 1 条；纯粹要唯一 → 走第 2 条。
// 两条都**不要**退化成"只拼时间戳"。
//
// ⚠️ **不要改回"时间戳 + 小随机数"**：order_no 上有唯一索引（uk_order_no），
// 而 CreateOrder / store 层都**没有唯一冲突重试** —— 撞上就是一次 500。
// 旧实现是 `MO + 秒级时间戳 + rand.Intn(1000)`，同一秒内建两张单的碰撞概率是
// 1/1000；测试包一轮建几百张单且大量落在同一秒，按生日问题算**每轮期望碰撞
// 接近 1 次**，表现是 `TestE2ECancelledOrderDoesNotBlock` 一类用例偶发红
// （整包 4 次红 1 次、单跑永远绿）。生产上两个人同一秒建单同样会撞，只是概率低。
//
// 编号 = 秒级时间戳 + 进程标识 + 进程内自增序号：
//
//		MO 20261212210000 7f3a 0013
//		   └─ 14 位时间   └4 hex └序号%10000
//		                 └ 启动时随机一次，见 orderProcTag
//
//	  - **同进程内**：序号保证唯一（同一秒最多 10000 张单，远超实际量级）；
//	  - **跨进程**：需要"同一秒 + 进程标识相同（1/65536）+ 序号相同"三者同时成立，
//	    再叠上实例数，实际可忽略。
//
// 刻意**不用随机数做序号**：随机会让"撞不撞"取决于运气，而唯一性不该是概率
// 问题 —— 这个缺陷的教训正是"把唯一性交给概率"。进程标识用随机是另一回事：
// 它只需要**每个实例不同**，一次抽取即可，不影响同进程内的确定性。
//
// 已知边界（什么时候该换成另一个方案）：**多副本 + 高并发建单**。若同一秒内
// 单个实例建单量逼近 10000（序号回绕），或副本数多到 1/65536 不再可忽略，
// 就应该升级成"数据库唯一冲突重试"——那需要跨方言识别唯一键冲突（SQLite
// `SQLITE_CONSTRAINT` / MySQL 1062），属于本补丁之外的独立改动。当前体量
// （一个路段几十号人、峰值每实例每秒钟级个位数建单）远未触及。
//
// 格式仍以 `MO` 开头、仍可读、仍可按字典序按秒粗排（排序权威仍是 id）。
// T-29 把它从 report_uc.go 的 fieldOrderNo 抽出来：症状转单是**第二条**会在
// 同一秒内批量建单的路径，把它留在现场报修那边等于给转单留下同一个坑。
func NewOrderNo() string {
	seq := orderNoSeq.Add(1) % 10000
	return fmt.Sprintf("MO%s%s%04d", time.Now().Format("20060102150405"), orderProcTag, seq)
}

// withPropsDefaults 把一批"服务端已知事实"补进 props_json（缺键才补），
// **不覆盖调用方已经给的值**：来源是写入方的事实，不是服务端可以改写的东西。
//
// 坏 JSON 原样保留：不因为补两个标记就把调用方的数据洗成 `{}`。
func withPropsDefaults(raw string, defaults map[string]any) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return marshalJSON(defaults)
	}
	var props map[string]any
	if err := json.Unmarshal([]byte(trimmed), &props); err != nil || props == nil {
		return raw
	}
	for k, v := range defaults {
		if _, ok := props[k]; !ok {
			props[k] = v
		}
	}
	return marshalJSON(props)
}

// cloneUint64 复制一个可空 id。
//
// 建单时从 incident / 症状**继承** fa_id，继承的是值而不是同一个指针：
// 两份实体共用指针会让"后来有人对工单的 FaID 赋值"悄悄改掉告警行的归属，
// 而那正是 T-29 拒绝的"第二个真相源"。
func cloneUint64(v *uint64) *uint64 {
	if v == nil {
		return nil
	}
	out := *v
	return &out
}

// derefUint64 把可空 id 摊平成"0 = 没有"的形式（判重键的入参形状）。
func derefUint64(v *uint64) uint64 {
	if v == nil {
		return 0
	}
	return *v
}

// timePtrNonZero 返回一个指向 t 的指针；零值时间返回 nil。
//
// 用途：症状转单的 fault_started_at。零值时间写进库会变成 0001-01-01，
// 那比 NULL 更糟 —— MTTR 会被算成上千万分钟，而且没有任何一处报警。
func timePtrNonZero(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

// orderBypassPayload 把 force 的留痕字段拼进事件 payload（没有 force 时返回
// 空 map，调用方直接合并）。
//
// duplicateOf 为 0 表示"这次 force 其实没命中任何单"——仍然记 force 与理由：
// 用户按了绕过键，半年后要能看到他按过。
func orderBypassPayload(bypass DedupeBypass, duplicateOf uint64) map[string]any {
	out := map[string]any{}
	if !bypass.Force {
		return out
	}
	out["force"] = true
	out["bypass_reason"] = strings.TrimSpace(bypass.Reason)
	if duplicateOf > 0 {
		out["duplicate_of"] = duplicateOf
	}
	return out
}

// ErrStaleVersion is returned when an optimistic version check fails.
var ErrStaleVersion = errors.New("mechops: stale version")

func fmtErrNotImplemented() error {
	// Slug style is snake_case across the whole HLD 6.5 table (see
	// mapError in the server package).
	return fmtErrorf(errs.ErrNotWiredYet, "mechops.not_wired")
}

func jsonTypeMatches(want string, v any) bool {
	switch want {
	case "string":
		_, ok := v.(string)
		return ok
	case "integer":
		f, ok := v.(float64)
		return ok && f == float64(int64(f))
	case "number":
		_, ok := v.(float64)
		return ok
	case "boolean":
		_, ok := v.(bool)
		return ok
	case "array":
		_, ok := v.([]any)
		return ok
	case "object":
		_, ok := v.(map[string]any)
		return ok
	}
	return true
}
