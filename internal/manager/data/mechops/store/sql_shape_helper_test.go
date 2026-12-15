package store

// SQL 形状断言用的底座（D-01 / D-02 / D-07 / DT-C-01 共用）。
//
// 为什么本包需要这种断言：本轮四个 P0 里有三个是**MySQL 方言**缺陷，而本包的
// 单测**全部跑在 SQLite 上**（47 验收记录 §"这些测试全部运行在 SQLite/内存库"）：
//
//	`COUNT(*) AS lines`          MySQL 8 保留字，SQLite 不认这个词 → 测不出来；
//	GROUP BY 里的标量子查询        MySQL only_full_group_by 1055，SQLite 不管 → 测不出来；
//	`CAST(res.id AS CHAR)` 比较    MySQL collation 1267，SQLite 只有一个 collation → 测不出来。
//
// 本机没有 MySQL（47 是别人的环境，不能碰），所以"同一个 SQL 在另一种方言上
// 是否合法"这件事只能拆成两层来钉：
//   1. **行为层**：SQLite 上跑通、结果正确（各缺陷自己的功能测试）；
//   2. **形状层**：把下发的 SQL 原文抓下来，断言它不再是那种"只在 SQLite 上能
//      过"的写法（本文件）。第 2 层挡的是"有人把修复改回去"——改回去 SQLite 依旧
//      全绿，只有这一层会红。
//
// 注意这**不是**等价于 MySQL 的执行验证：它钉住的是"我们打算避开的写法不在
// 语句里"。真正的 MySQL 回归仍要在有 MySQL 的环境跑一遍（见交付报告的风险项）。

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// sqlCapture 收集 GORM 实际下发的 SQL 原文（Trace 回调里的 fc()）。
type sqlCapture struct {
	mu   sync.Mutex
	sqls []string
}

// sqlCaptureLogger 是一个只记录 SQL 的 gorm logger.Interface。
type sqlCaptureLogger struct {
	buf *sqlCapture
}

func (l *sqlCaptureLogger) LogMode(logger.LogLevel) logger.Interface      { return l }
func (l *sqlCaptureLogger) Info(context.Context, string, ...interface{})  {}
func (l *sqlCaptureLogger) Warn(context.Context, string, ...interface{})  {}
func (l *sqlCaptureLogger) Error(context.Context, string, ...interface{}) {}
func (l *sqlCaptureLogger) Trace(_ context.Context, _ time.Time, fc func() (string, int64), _ error) {
	sql, _ := fc()
	if sql == "" {
		return
	}
	l.buf.mu.Lock()
	l.buf.sqls = append(l.buf.sqls, sql)
	l.buf.mu.Unlock()
}

// captureDB 打开一个本测试专属的 SQLite 内存库，并把每条下发的 SQL 记下来。
func captureDB(t *testing.T) (*gorm.DB, *sqlCapture) {
	t.Helper()
	buf := &sqlCapture{}
	db, err := gorm.Open(sqlite.Open("file:"+testDBName(t)+"?mode=memory&cache=shared"), &gorm.Config{
		Logger: &sqlCaptureLogger{buf: buf},
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
		testDBMu.Lock()
		delete(testDBNames, t)
		testDBMu.Unlock()
	})
	return db, buf
}

// reset 清空已捕获的 SQL（每个断言段落前调一次，避免上一段的语句串进来）。
func (c *sqlCapture) reset() {
	c.mu.Lock()
	c.sqls = nil
	c.mu.Unlock()
}

// find 返回**包含**所有 needles 的第一条 SQL；找不到则返回 ("", false)。
func (c *sqlCapture) find(needles ...string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, sql := range c.sqls {
		matched := true
		for _, n := range needles {
			if !strings.Contains(sql, n) {
				matched = false
				break
			}
		}
		if matched {
			return sql, true
		}
	}
	return "", false
}

// mustFind 让断言读起来是"必须有一条 SQL 含这些片段"，失败时把抓到的全部
// SQL 打出来（否则只能看到一句"没找到"，排查还得重跑）。
func (c *sqlCapture) mustFind(t *testing.T, needles ...string) string {
	t.Helper()
	sql, ok := c.find(needles...)
	if !ok {
		t.Fatalf("没有任何一条 SQL 同时包含 %v\n--- 抓到的 SQL ---\n%s", needles, c.dump())
	}
	return sql
}

// dump 把抓到的 SQL 拼成多行，供失败信息使用。
func (c *sqlCapture) dump() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.sqls) == 0 {
		return "(空：没有抓到任何 SQL —— logger 没接上？)"
	}
	var b strings.Builder
	for i, sql := range c.sqls {
		fmt.Fprintf(&b, "[%d] %s\n", i, sql)
	}
	return b.String()
}
