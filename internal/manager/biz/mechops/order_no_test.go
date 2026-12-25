package mechops

// ---------------------------------------------------------------------------
// 工单号唯一性（uk_order_no）
//
// 这一组只有一个目的：**让"同一秒内撞号"成为可复现的失败，而不是偶发红。**
//
// 背景：order_no 上有唯一索引，而 CreateOrder / store 层都没有唯一冲突重试，
// 所以撞号 = 一次 500。旧实现是 `MO + 秒级时间戳 + rand.Intn(1000)`，同一秒内
// 碰撞概率 1/1000；测试包一轮建几百张单且集中在同一秒，按生日问题算每轮期望
// 碰撞接近 1 次 —— 症状就是 TestE2ECancelledOrderDoesNotBlock 这类用例"整包
// 偶发红、单跑永远绿"。
//
// 为什么这条用例对旧实现是**确定性**失败（不是偶尔红）：
// 5000 个号里只要有任意两个相同即失败，而旧实现的随机空间只有 1000 个取值
// —— 抽屉原理：5000 次抽取必然在 1000 个桶里重复，无需依赖运气。
// 生日近似下期望碰撞数 ≈ 5000²/(2×1000) = 12500 次。
// ---------------------------------------------------------------------------

import (
	"fmt"
	"sync"
	"testing"
)

// orderNoPattern 是"工单号格式"的白盒断言：MO + 14 位时间 + 4 位进程标识 + 4 位序号。
//
// 长度写成一个具名常量而不是散落的魔法数字：将来再改格式，这里是唯一要动的地方，
// 而"格式变了"这件事会在一个地方被看见（而不是等某个远端断言意外变红）。
//
// ⚠️ 24 而不是 22：`MO`(2) + 时间(14) + **4 位 hex 进程标识**(4) + 序号(4)。
// 进程标识从 `pid%100`（2 位数字）改成启动时随机 4 hex 后，长度必然 +2。
const orderNoLen = len("MO") + 14 + 4 + 4 // 24

// 各段在号里的切片位置（写一次，测试与阅读都用它，避免三处各写一遍数字）。
const (
	orderNoTimeStart = len("MO")             // 2
	orderNoTagStart  = orderNoTimeStart + 14 // 16
	orderNoSeqStart  = orderNoTagStart + 4   // 20
)

// TestNewOrderNoIsUniqueWithinOneSecond 同一秒内连续生成 5000 个号，必须全部唯一。
//
// **对旧实现（3 位随机）这条是确定性失败**：5000 > 1000 个取值，抽屉原理保证重复。
// 断言信息里给出"撞了哪两个号"（下标 + 值），否则失败信息只有"有重复"，定位不了
// 是随机空间不够、还是时间戳格式退化、还是序号溢出。
func TestNewOrderNoIsUniqueWithinOneSecond(t *testing.T) {
	const n = 5000
	seen := make(map[string]int, n) // 号 → 第一次出现的下标
	for i := 0; i < n; i++ {
		no := NewOrderNo()
		if prev, dup := seen[no]; dup {
			t.Fatalf("第 %d 个号与第 %d 个号相同：%q —— 同一秒内重复即会撞 uk_order_no（建单没有唯一冲突重试，撞上就是 500）",
				i, prev, no)
		}
		seen[no] = i
	}
	if len(seen) != n {
		t.Fatalf("生成 %d 个号却只有 %d 个唯一值", n, len(seen))
	}
}

// TestNewOrderNoFormat 号格式固定，且**序号是自增的、不是随机的**（可读、可粗排）。
//
// 这条同时是"别把序号改回随机"的守卫：随机数没法断言，而序号能。
func TestNewOrderNoFormat(t *testing.T) {
	first := NewOrderNo()
	if len(first) != orderNoLen {
		t.Fatalf("order_no = %q，长度 %d，want %d（MO + 14 位时间 + 4 位进程标识 + 4 位序号）",
			first, len(first), orderNoLen)
	}
	if first[:orderNoTimeStart] != "MO" {
		t.Fatalf("order_no = %q，want 以 MO 开头", first)
	}

	// 时间 14 位纯数字。
	for i := orderNoTimeStart; i < orderNoTagStart; i++ {
		if first[i] < '0' || first[i] > '9' {
			t.Fatalf("order_no = %q 的第 %d 个字符 %q 不是数字（时间戳段必须是 14 位数字）", first, i, first[i])
		}
	}
	// 序号 4 位纯数字（前端的 font-mono 列与按秒粗排都依赖它定长）。
	for i := orderNoSeqStart; i < orderNoLen; i++ {
		if first[i] < '0' || first[i] > '9' {
			t.Fatalf("order_no = %q 的第 %d 个字符 %q 不是数字（序号段必须是 4 位数字）", first, i, first[i])
		}
	}

	second := NewOrderNo()
	// 三个真实样号打进日志：review 时肉眼核对格式，比读一遍 fmt 串更快。
	if third := NewOrderNo(); first[:orderNoTagStart] == third[:orderNoTagStart] {
		t.Logf("样号（同一秒内）：%s / %s / %s", first, second, third)
	} else {
		t.Logf("样号：%s / %s / %s（跨秒，序号各自从 1 起）", first, second, third)
	}

	// 自增语义：紧邻两次调用的序号差必须是 1（除非跨秒 / 序号回绕）。
	if first[:orderNoTagStart] == second[:orderNoTagStart] { // 同一秒才可比
		var seqA, seqB int
		if _, err := fmt.Sscanf(first[orderNoSeqStart:], "%04d", &seqA); err != nil {
			t.Fatalf("解析序号失败：%q", first)
		}
		if _, err := fmt.Sscanf(second[orderNoSeqStart:], "%04d", &seqB); err != nil {
			t.Fatalf("解析序号失败：%q", second)
		}
		if seqB != (seqA+1)%10000 {
			t.Fatalf("同一秒内相邻两次调用的序号 = %d → %d，want 自增 1（序号是唯一性的来源，不能是随机数）",
				seqA, seqB)
		}
	}
}

// TestOrderProcTagShape 是**进程标识**的守卫（这是我们防跨实例撞号的唯一机制）。
//
// 三条断言，每一条都对着一个具体的退化方式：
//
//	① 长度 4 且是合法小写 hex —— 堵住"改回 pid%100"（那是 2 位数字，长度对不上）；
//	② 号里的标识 == 包级 orderProcTag —— 保证号用的是启动时抽的那一个，
//	   而不是每次调用重新抽（每次重抽会让"同进程内序号唯一"失去意义）；
//	③ 进程内恒定 —— 同进程生成 50 个号，标识全都一样。
//
// **它测不到的**：两个不同进程的标识是否真的不同。那需要真的起两个进程，
// 单测里做不到（同一次 `go test` 只有一个进程）。所以这条用外部证据补：
// 连跑两次 `go test -run TestOrderProcTagShape -v`，两次打印的标识必须不同。
// 之所以必须这样验证，是因为 docker 容器里 PID 恒为 1 —— 用 pid 做标识时
// "两个实例标识相同"在单机上**永远测不出来**，而它正是扩容当天开始 500 的原因。
func TestOrderProcTagShape(t *testing.T) {
	if len(orderProcTag) != 4 {
		t.Fatalf("进程标识 = %q（%d 位），want 4 位 —— 2 位说明有人改回了 pid%%100",
			orderProcTag, len(orderProcTag))
	}
	for i := 0; i < len(orderProcTag); i++ {
		c := orderProcTag[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			t.Fatalf("进程标识 = %q 的第 %d 个字符 %q 不是小写 hex（%s）",
				orderProcTag, i, c, "应该是 hex.EncodeToString 的产物")
		}
	}

	no := NewOrderNo()
	if got := no[orderNoTagStart:orderNoSeqStart]; got != orderProcTag {
		t.Fatalf("号里的标识 = %q，与包级 orderProcTag %q 不同 —— 说明每次调用都在重新抽标识，"+
			"那样同进程内的序号唯一性就没有意义了", got, orderProcTag)
	}

	// 进程内恒定：连生成 50 个号，标识段必须一字不差。
	for i := 0; i < 50; i++ {
		n := NewOrderNo()
		if got := n[orderNoTagStart:orderNoSeqStart]; got != orderProcTag {
			t.Fatalf("第 %d 个号的标识 = %q，与进程标识 %q 不同（进程内必须恒定）", i, got, orderProcTag)
		}
	}
	t.Logf("本进程标识 = %s（例号 %s）", orderProcTag, no)
}

// TestNewOrderNoIsConcurrencySafe 并发生成也必须唯一。
//
// 真实场景就是并发的：现场报修是多个手机同时提交，症状批量转单是多个调度
// 同时点。`atomic.Uint64` 是这里的**唯一**保证 —— 换成 `orderNoSeq++` 时这条
// 用例在 -race 下必红（本机无 gcc 跑不了 -race，所以至少用 -count=5 压）。
func TestNewOrderNoIsConcurrencySafe(t *testing.T) {
	const workers, perWorker = 8, 500
	var (
		mu  sync.Mutex
		all = make(map[string]int, workers*perWorker)
		wg  sync.WaitGroup
	)
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func(worker int) {
			defer wg.Done()
			local := make([]string, 0, perWorker)
			for i := 0; i < perWorker; i++ {
				local = append(local, NewOrderNo())
			}
			mu.Lock()
			defer mu.Unlock()
			for _, no := range local {
				if _, dup := all[no]; dup {
					t.Errorf("worker %d 产出的 %q 与其它 worker 重复 —— 并发下撞号（atomic 没生效）", worker, no)
					return
				}
				all[no] = worker
			}
		}(w)
	}
	wg.Wait()
	if len(all) != workers*perWorker {
		t.Fatalf("并发生成 %d 个号却只有 %d 个唯一值", workers*perWorker, len(all))
	}
}
