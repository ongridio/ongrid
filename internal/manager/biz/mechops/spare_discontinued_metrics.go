package mechops

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// ---------------------------------------------------------------------------
// FR-506：备件停产预警指标生产者
//
// 规则模板 `spare_discontinued`（metric `mechops_spare_part_discontinued`）早就
// 种在 seed_rules.go 里，但在本文件之前没有任何地方产生这条序列 —— 规则永远
// 查不到数据，等于一条永不触发的模板。这里把「在役设备绑定的备件已停产」这
// 件事从库里的关系表（parts × bindings × resources）投影成 Prometheus 序列。
//
// 采集器是一个自定义 prometheus.Collector：Prometheus 每次抓取
// `ongrid:9100/metrics`（manager 进程级 registry）时同步调用 Collect，从 store
// 读当前快照。因此不需要额外 ticker / 缓存，也不会出现"指标写不进去"的第二
// 套状态。最大输出条数与查询超时写死在下面：抓取路径上绝不能因为库慢/基数
// 膨胀把 scrape 拖死，也绝不能 panic。
// ---------------------------------------------------------------------------

// SpareDiscontinuedSeries 是一条待暴露的「停产备件 × 受影响在役资源」记录。
// 字段集合即指标 label 集合（part_status 恒为 discontinued，故不在结构里）。
type SpareDiscontinuedSeries struct {
	ResourceID   uint64
	ResourceType string
	SiteCode     string
	SectionCode  string
	PartID       uint64
	PartCode     string
}

// SpareDiscontinuedSource 是生产者依赖的窄端口（由 store.Repo 实现）。
type SpareDiscontinuedSource interface {
	SpareDiscontinuedSeries(ctx context.Context) ([]SpareDiscontinuedSeries, error)
}

const (
	spareDiscontinuedMetricName = "mechops_spare_part_discontinued"
	spareDiscontinuedMetricHelp = "In-service resources bound to a discontinued spare part (1 = affected)."
	// 单次抓取最多输出的序列数，超出截断并告警（与 store 侧上限一致）。
	spareDiscontinuedMaxSeries = 5000
	// 抓取时给 store 查询的硬超时：Prometheus scrape 默认 15s，库慢时宁愿这
	// 一轮输出 0 条，也不能把整个 /metrics 拖超时。
	spareDiscontinuedTimeout = 2 * time.Second
)

type spareDiscontinuedCollector struct {
	src  SpareDiscontinuedSource
	desc *prometheus.Desc
	log  *slog.Logger
}

func newSpareDiscontinuedCollector(src SpareDiscontinuedSource, log *slog.Logger) *spareDiscontinuedCollector {
	if log == nil {
		log = slog.Default()
	}
	return &spareDiscontinuedCollector{
		src: src,
		log: log,
		desc: prometheus.NewDesc(
			spareDiscontinuedMetricName,
			spareDiscontinuedMetricHelp,
			[]string{
				"resource_id", "resource_type", "site_code", "section_code",
				"part_id", "part_code", "part_status",
			},
			nil,
		),
	}
}

// Describe implements prometheus.Collector.
func (c *spareDiscontinuedCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.desc
}

// Collect implements prometheus.Collector.
//
// 失败/超时只记日志并输出 0 条（不阻塞、不 panic）；超过上限截断并告警。
func (c *spareDiscontinuedCollector) Collect(ch chan<- prometheus.Metric) {
	if c == nil || c.src == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil && c.log != nil {
			c.log.Error("mechops: spare discontinued collector panicked", slog.Any("panic", r))
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), spareDiscontinuedTimeout)
	defer cancel()
	series, err := c.src.SpareDiscontinuedSeries(ctx)
	if err != nil {
		c.log.Warn("mechops: spare discontinued source failed; emitting no series", slog.Any("err", err))
		return
	}
	if len(series) > spareDiscontinuedMaxSeries {
		c.log.Warn("mechops: spare discontinued series truncated",
			slog.Int("total", len(series)), slog.Int("limit", spareDiscontinuedMaxSeries))
		series = series[:spareDiscontinuedMaxSeries]
	}
	for _, s := range series {
		m, merr := prometheus.NewConstMetric(c.desc, prometheus.GaugeValue, 1,
			strconv.FormatUint(s.ResourceID, 10),
			s.ResourceType,
			s.SiteCode,
			s.SectionCode,
			strconv.FormatUint(s.PartID, 10),
			s.PartCode,
			"discontinued",
		)
		if merr != nil {
			c.log.Warn("mechops: spare discontinued metric build failed", slog.Any("err", merr))
			continue
		}
		ch <- m
	}
}

// RegisterSpareDiscontinuedCollector wires the FR-506 collector into reg.
//
// 幂等：重复注册（测试复用 registry / 启动顺序意外）不会 panic —— 同名 collector
// 已存在时视为已装配并直接返回，其它注册错误只记日志。reg 或 src 为 nil 时
// no-op（单测 / 未装配 store 的轻量进程）。同名同标签的既有 collector 若占位
// 不同（例如旧实现），AlreadyRegisteredError 同样被忽略，不覆盖、不 panic。
func RegisterSpareDiscontinuedCollector(reg prometheus.Registerer, src SpareDiscontinuedSource, log *slog.Logger) {
	if reg == nil || src == nil {
		return
	}
	if log == nil {
		log = slog.Default()
	}
	defer func() {
		if r := recover(); r != nil {
			log.Warn("mechops: spare discontinued collector registration panicked", slog.Any("panic", r))
		}
	}()
	c := newSpareDiscontinuedCollector(src, log)
	if err := reg.Register(c); err != nil {
		var already prometheus.AlreadyRegisteredError
		if errors.As(err, &already) {
			log.Debug("mechops: spare discontinued collector already registered")
			return
		}
		log.Warn("mechops: register spare discontinued collector failed", slog.Any("err", err))
	}
}
