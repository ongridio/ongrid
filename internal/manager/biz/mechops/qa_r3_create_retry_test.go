package mechops

// ---------------------------------------------------------------------------
// r3 / 建单取号重试的**独立**验收（QA，针对 65c8b7fa）
//
// 47 的 r50 压测 S2（8 并发建单）实测 1×201 + 7×409「duplicate key」：
// `CreateCodeRequest` 里 `NextCodeRequestSeq`（`MAX(request_no)+1`，事务外）→
// 插入撞 `uk_code_req_no`，没有重试。修法是 biz 侧有界重试（`createRequestNoAttempts`）。
//
// 本文件用**自己的**替身（qaR3CreateRepo）钉五件事 —— 它与审批取号重试是两条
// 独立的循环，不能因为"审批那条验过了"就默认这条也对：
//
//	① 撞键一次 → 重试成功，落库的是重取号后的单，且**只落 1 张单**
//	② 连续撞满 6 次 → 返回 ErrConflict（409 语义），库里 0 张单
//	③ 非撞键错误（库挂了 / 校验）→ **只调 1 次**，原样上抛
//	④ ctx 已取消 → 立刻 context.Canceled，只调 1 次
//	⑤ 并发建单（3 goroutine）→ 全部成功且单号两两不同、库里无同号单
// ---------------------------------------------------------------------------

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// qaR3CreateRepo 是建单路径的脚本化替身：`NextCodeRequestSeq` 复刻 store 的
// `MAX(request_no)+1`（读事务外的现状），`CreateCodeRequest` 复刻 `uk_code_req_no`。
type qaR3CreateRepo struct {
	CodeRequestRepo

	mu       sync.Mutex
	rows     []*mechops.CodeRequest
	nextID   uint64
	seqCalls int
	insCalls int
	// createScript 按调用序号（1 起）注入 CreateCodeRequest 的错误（nil = 放行）。
	createScript []error
	// onInsert 在 CreateCodeRequest 开头触发（call 从 1 起，持锁调用）。
	onInsert func(r *qaR3CreateRepo, call int)
	// foreign 是"竞争方已经落库的单号"：不进 rows（不是我们建的），但占着
	// `uk_code_req_no` 并且会被 NextCodeRequestSeq 的 MAX 看到。
	foreign []string
}

// occupy 让一个单号被"别人"占住（模拟并发方先落库）。
func (r *qaR3CreateRepo) occupy(requestNo string) {
	r.foreign = append(r.foreign, requestNo)
}

func qaR3NewCreateRepo() *qaR3CreateRepo {
	return &qaR3CreateRepo{nextID: 1}
}

func (r *qaR3CreateRepo) NextCodeRequestSeq(_ context.Context, dayPrefix string) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seqCalls++
	// 复刻 store：Unscoped 的 MAX(request_no)，同前缀内取最大序号 +1。
	maxNo := ""
	for _, row := range r.rows {
		if strings.HasPrefix(row.RequestNo, dayPrefix) && row.RequestNo > maxNo {
			maxNo = row.RequestNo
		}
	}
	for _, no := range r.foreign {
		if strings.HasPrefix(no, dayPrefix) && no > maxNo {
			maxNo = no
		}
	}
	seq := 1
	if strings.HasPrefix(maxNo, dayPrefix) {
		var n int
		if _, err := fmt.Sscanf(strings.TrimPrefix(maxNo, dayPrefix), "%d", &n); err == nil && n >= seq {
			seq = n + 1
		}
	}
	return seq, nil
}

func (r *qaR3CreateRepo) CreateCodeRequest(_ context.Context, req *mechops.CodeRequest) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.insCalls++
	call := r.insCalls
	if r.onInsert != nil {
		r.onInsert(r, call)
	}
	if n := len(r.createScript); n > call-1 {
		if err := r.createScript[call-1]; err != nil {
			return err
		}
	}
	// uk_code_req_no (request_no, delete_marker)：活行之间单号必须唯一。
	for _, row := range r.rows {
		if row.RequestNo == req.RequestNo {
			return fmt.Errorf("%w: duplicate key", errs.ErrConflict)
		}
	}
	for _, no := range r.foreign {
		if no == req.RequestNo {
			return fmt.Errorf("%w: duplicate key", errs.ErrConflict)
		}
	}
	cp := *req
	cp.ID = r.nextID
	r.nextID++
	r.rows = append(r.rows, &cp)
	req.ID = cp.ID
	return nil
}

func (r *qaR3CreateRepo) ListCodeDrafts(context.Context, uint64) ([]*mechops.Resource, error) {
	return nil, nil
}

func (r *qaR3CreateRepo) ListDictVersions(context.Context, string) ([]*mechops.CodeDictVersion, error) {
	return nil, nil
}

func (r *qaR3CreateRepo) rowCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.rows)
}

// qaR3CreateSvc 装配一个最小 Service（只接 CodeRequests）。
func qaR3CreateSvc(repo *qaR3CreateRepo) *Service {
	return New(Options{Config: Config{Enabled: true}, CodeRequests: repo})
}

// qaR3CreateScope 是建单人的形状（本中心 S，单中心 → dom 可派生）。
func qaR3CreateScope() Scope {
	return Scope{UserID: 930100, UserName: "QA 建单人", Role: "member",
		Domains: []string{qaR3DomA}, MechopsRoles: map[string]string{qaR3DomA: RoleSection}}
}

// ① 撞键一次 → 重试成功，且只落 1 张单。
func TestQAR3CreateRetriesOnRequestNoCollision(t *testing.T) {
	repo := qaR3NewCreateRepo()
	// 竞争方先落了当天的 -0001（模拟真撞键）：我们的第一次插入才会撞 uk_code_req_no。
	dayPrefix := "CR-" + time.Now().Format("20060102") + "-"
	repo.createScript = []error{fmt.Errorf("%w: duplicate key", errs.ErrConflict), nil}
	repo.onInsert = func(r *qaR3CreateRepo, call int) {
		if call == 1 {
			r.occupy(dayPrefix + "0001")
		}
	}
	svc := qaR3CreateSvc(repo)

	v, err := svc.CreateCodeRequest(context.Background(), qaR3CreateScope(), qaR3Input(""))
	if err != nil {
		t.Fatalf("撞键一次后就该重试成功：%v", err)
	}
	if repo.seqCalls != 2 || repo.insCalls != 2 {
		t.Errorf("取号 %d 次 / 插入 %d 次, want 2 / 2（每轮都要重取号再插）", repo.seqCalls, repo.insCalls)
	}
	if repo.rowCount() != 1 {
		t.Fatalf("库里有 %d 张单, want 1（撞键的那次没写进去，不能留半张）", repo.rowCount())
	}
	// 单号必须是**重取号之后**的那个（-0002），不是第一次的 -0001。
	if !strings.HasSuffix(v.RequestNo, "-0002") {
		t.Errorf("request_no = %q, want 以 -0002 结尾（重取了号）", v.RequestNo)
	}
	if got := repo.rows[0].RequestNo; got != v.RequestNo {
		t.Errorf("落库单号 %q != 返回单号 %q", got, v.RequestNo)
	}
	if v.Dom != qaR3DomA {
		t.Errorf("dom = %q, want %q（重试不该把中心/字段丢掉）", v.Dom, qaR3DomA)
	}
	// 再建一张拿 -0003：单号单调（MAX+1），不会与上一张撞。
	repo.createScript = nil
	v2, err := svc.CreateCodeRequest(context.Background(), qaR3CreateScope(), qaR3Input(""))
	if err != nil {
		t.Fatalf("第二张建单失败：%v", err)
	}
	if !strings.HasSuffix(v2.RequestNo, "-0003") {
		t.Errorf("第二张 request_no = %q, want -0003", v2.RequestNo)
	}
	if v2.RequestNo == v.RequestNo {
		t.Errorf("两张单撞了同一个单号 %q", v2.RequestNo)
	}
}

// ② 连续撞满 createRequestNoAttempts → 409（ErrConflict），库里 0 张单。
func TestQAR3CreateExhaustsRetriesAndReturnsConflict(t *testing.T) {
	repo := qaR3NewCreateRepo()
	repo.createScript = make([]error, createRequestNoAttempts)
	for i := range repo.createScript {
		repo.createScript[i] = fmt.Errorf("%w: duplicate key", errs.ErrConflict)
	}
	svc := qaR3CreateSvc(repo)

	start := time.Now()
	_, err := svc.CreateCodeRequest(context.Background(), qaR3CreateScope(), qaR3Input(""))
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("连续撞键不该成功")
	}
	if repo.insCalls != createRequestNoAttempts {
		t.Errorf("插入 %d 次, want %d（常量 createRequestNoAttempts）", repo.insCalls, createRequestNoAttempts)
	}
	if !errors.Is(err, errs.ErrConflict) {
		t.Errorf("err = %v, want errors.Is errs.ErrConflict（409 mechops.conflict，不新造错误码）", err)
	}
	if errors.Is(err, errs.ErrInvalid) || errors.Is(err, errs.ErrForbidden) || errors.Is(err, errs.ErrNotFound) {
		t.Errorf("err = %v 落到了 400/403/404（撞键是 409）", err)
	}
	if repo.rowCount() != 0 {
		t.Errorf("重试耗尽后库里仍有 %d 张单, want 0", repo.rowCount())
	}
	// 5 次退避，第一轮就有 10ms 下界 → 总耗时不会低于它。
	if elapsed < createRetryMinDelay {
		t.Errorf("耗时 %v < %v：退避没走就直接重试了", elapsed, createRetryMinDelay)
	}
}

// ③ 非撞键错误不重试（否则一次库故障会被放大成 6 次）。
func TestQAR3CreateDoesNotRetryOtherErrors(t *testing.T) {
	boom := fmt.Errorf("%w: connection reset", errs.ErrNotWiredYet)
	cases := map[string]error{
		"库挂了":  boom,
		"入参非法": fmt.Errorf("%w: bad field", errs.ErrInvalid),
	}
	for name, injected := range cases {
		t.Run(name, func(t *testing.T) {
			repo := qaR3NewCreateRepo()
			repo.createScript = []error{injected, nil}
			svc := qaR3CreateSvc(repo)

			_, err := svc.CreateCodeRequest(context.Background(), qaR3CreateScope(), qaR3Input(""))
			if err == nil {
				t.Fatal("注入的错误应上抛")
			}
			if repo.insCalls != 1 || repo.seqCalls != 1 {
				t.Errorf("插入 %d 次 / 取号 %d 次, want 1 / 1（非撞键不重试）", repo.insCalls, repo.seqCalls)
			}
			if !errors.Is(err, injected) {
				t.Errorf("err = %v, want 原样上抛 %v", err, injected)
			}
		})
	}
}

// ④ ctx 已取消 → 立刻返回，不再往库里插第二次。
func TestQAR3CreateRetryRespectsContext(t *testing.T) {
	repo := qaR3NewCreateRepo()
	repo.createScript = []error{fmt.Errorf("%w: duplicate key", errs.ErrConflict), nil}
	svc := qaR3CreateSvc(repo)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	start := time.Now()
	_, err := svc.CreateCodeRequest(ctx, qaR3CreateScope(), qaR3Input(""))
	elapsed := time.Since(start)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled（退避必须尊重 ctx）", err)
	}
	if repo.insCalls != 1 {
		t.Errorf("插入 %d 次, want 1（ctx 已取消就不再打库）", repo.insCalls)
	}
	// 时间上限只用来兜底「真的睡完退避」（最短 10ms + 抖动）；`-race` 检测器 +
	// 全包并行时调度开销可达十余毫秒（r5 全包 -race 实测 13.36ms），阈值放宽到
	// 10×。真正的判据是上面的 err / insCalls：实现若无视 ctx 睡完再重试，第二次
	// 插入会成功（insCalls=2、err=nil），照样红。
	if elapsed > createRetryMinDelay*10 {
		t.Errorf("耗时 %v：ctx 已取消时不该真的睡完退避", elapsed)
	}
}

// ⑤ 并发建单：3 个 goroutine 抢同一号段 → 全部成功、单号两两不同。
//
// 这正是 47 压测 S2 的形状（8 并发 1×201 + 7×409）：修完以后同一个号段上的
// 并发建单只该有一种结局 —— 全部成功且单号唯一（重取号是安全的，因为撞键的
// 那次 INSERT 根本没落库）。
func TestQAR3CreateConcurrentAllSucceedWithUniqueNumbers(t *testing.T) {
	repo := qaR3NewCreateRepo()
	svc := qaR3CreateSvc(repo)
	sc := qaR3CreateScope()

	const workers = 3
	start := make(chan struct{})
	numbers := make(chan string, workers)
	errsCh := make(chan error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			v, err := svc.CreateCodeRequest(context.Background(), sc, qaR3Input(""))
			if err != nil {
				errsCh <- err
				return
			}
			numbers <- v.RequestNo
		}()
	}
	close(start)
	wg.Wait()
	close(errsCh)
	close(numbers)

	for err := range errsCh {
		t.Errorf("并发建单出现失败（该路径应重取号后全部成功）：%v", err)
	}
	seen := map[string]int{}
	for no := range numbers {
		seen[no]++
	}
	if len(seen) != workers {
		t.Fatalf("并发建单只拿到 %d 个不同单号, want %d（%v）", len(seen), workers, seen)
	}
	for no, n := range seen {
		if n != 1 {
			t.Errorf("单号 %s 被用了 %d 次（重复号）", no, n)
		}
	}
	if repo.rowCount() != workers {
		t.Errorf("库里 %d 张单, want %d", repo.rowCount(), workers)
	}
	// 库里不能有同号单（唯一索引的语义，顺带把替身自己的挡板也算进来）。
	rows := map[string]int{}
	for _, r := range repo.rows {
		rows[r.RequestNo]++
	}
	for no, n := range rows {
		if n != 1 {
			t.Errorf("库里单号 %s 出现 %d 次", no, n)
		}
	}
}
