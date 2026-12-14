package audit

import "time"

type ListFilters struct {
	UserEmail    string
	Action       string
	ResourceType string
	Status       string
	// Center / DenyCode 是 T-51 §4.4 的两个新筛选项（只增字段，零值 = 不过滤）。
	//
	// 为什么必须能过滤：P2-1「按中心查越界」「按原因码数越界」是这两列存在的
	// 全部理由；加列不加筛选参数等于把数据存进去却没人能问它问题。
	Center   string
	DenyCode string
	From     time.Time
	To       time.Time
	Limit    int // capped at 500 by the repo to bound payload size
	Offset   int
}
