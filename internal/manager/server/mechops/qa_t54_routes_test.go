package mechops

// ---------------------------------------------------------------------------
// T-54 独立验证（QA）：报表**按周期触发**走的是哪三条真端点
//
// 派单里写的是 `POST /reports/trigger` —— 那个端点不存在，routes.go 里也从来
// 没有过。这条断言把"真端点"钉死，免得下一个人照着文档去接一个 404：
//
//	POST /reports/runs                     手动触发（type 只收 ad_hoc）
//	POST /reports/schedules/{id}/run-now   按排期立刻跑一次
//	GET  /reports/runs                     跑批列表（失败状态与 error_msg 的落点）
//
// 顺带把「13 条绩效/报表路由一条不少」也钉住 —— 少一条不会让任何单点用例变红
// （页面只是少一个按钮），但前端的 Reports.tsx 会在点下去时 404。
// ---------------------------------------------------------------------------

import (
	"net/http"
	"sort"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
)

// qaT54Routes 把整个 PC 路由表走一遍（不含 H5：现场端那两条 /h5/reports 是
// 另一个入口，不在这 13 条里）。
func qaT54Routes(t *testing.T) map[string]bool {
	t.Helper()
	h := New(nil) // 注册期不碰 svc：guard 只做闭包包装
	r := chi.NewRouter()
	h.Register(r)

	out := map[string]bool{}
	err := chi.Walk(r, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		out[method+" "+route] = true
		return nil
	})
	if err != nil {
		t.Fatalf("chi.Walk: %v", err)
	}
	if len(out) == 0 {
		t.Fatal("路由表是空的：这条断言会空转")
	}
	return out
}

func TestQAT54ReportEndpointsAreTheRealOnes(t *testing.T) {
	routes := qaT54Routes(t)

	// ① /reports/trigger 不存在 —— 谁再照派单写一遍，这里会先红。
	for route := range routes {
		if strings.Contains(route, "/reports/trigger") {
			t.Errorf("路由表里出现了 %q —— /reports/trigger 不是一个存在的端点"+
				"（手动触发是 POST /reports/runs，type=ad_hoc）", route)
		}
	}

	// ② 真实存在的三条（手工触发 / 排期即刻跑 / 跑批列表）。
	for _, want := range []string{
		"POST " + basePath + "/reports/runs",
		"POST " + basePath + "/reports/schedules/{id}/run-now",
		"GET " + basePath + "/reports/runs",
	} {
		if !routes[want] {
			t.Errorf("缺了 %q —— 报表'按周期触发'的其中一条路走不通", want)
		}
	}

	// ③ 13 条绩效/报表路由一条不少（4 条绩效 + 9 条报表）。
	var perf []string
	for route := range routes {
		if strings.Contains(route, basePath+"/performance") || strings.Contains(route, basePath+"/reports") {
			perf = append(perf, route)
		}
	}
	sort.Strings(perf)
	if len(perf) != 13 {
		t.Fatalf("绩效/报表路由 = %d 条，want 13：\n%s", len(perf), strings.Join(perf, "\n"))
	}
}
