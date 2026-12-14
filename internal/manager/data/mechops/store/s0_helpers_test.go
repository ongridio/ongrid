package store

import (
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// isolatedDBCounter 给每个隔离库一个**进程内唯一**序号。
//
// 为什么不能只用 t.Name() 当库名：`go test -count=N` 的每一轮**同名**，所以
// 第二轮会连到第一轮那个同名内存库 —— 只要上一轮还有任何连接（连接池空闲连接、
// 驱动侧的清理延迟）没真正释放，库就没被销毁，下一轮看到的是残留数据。
// QA 的 `TestQAClosedCooldownWindow` 在 23 个完整迭代里偶发红 1 次，怀疑点就是
// 这个（未能证实）。序号让隔离性**不依赖 Close() 的时序**，从而不再有"偶发"。
var isolatedDBCounter atomic.Uint64

// newIsolatedDB opens a SQLite in-memory database that is private to one test
// **invocation**.
//
// testDB() used to share one cache ("file::memory:?cache=shared") across the
// whole package, which let a test that inserts rows be seen by the next one.
// Since the parallelisation round (dd368763) it is per-test as well, so both
// helpers are isolated now; this one differs only in that it is per CALL.
//
// 全包**没有任何一处**在同一测试函数里调用它两次，所以"每次调用一个新库"是
// 安全的（若有，那些句子会各自看到空库 —— 那是调用方的问题，不是这里的）。
func newIsolatedDB(t *testing.T) *gorm.DB {
	t.Helper()
	name := fmt.Sprintf("%s_%d",
		strings.NewReplacer("/", "_", " ", "_").Replace(t.Name()),
		isolatedDBCounter.Add(1))
	dsn := fmt.Sprintf("file:%s?mode=memory&cache=shared", name)
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	return db
}
