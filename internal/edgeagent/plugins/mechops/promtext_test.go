package mechops

// FR-206：agent_prom 适配器必须能读出 Prometheus 文本曝光格式里的**可选时间戳列**。
//
// 为什么这条解析值得一组专门的用例：它是"时钟偏差 / 毛刺注入"的注入手段。
// 没有它，mock exporter 只能输出"当前时刻"的样本，manager 侧的时钟偏差检测
// (IngestSamples → raiseClockSkewAlert) 在端到端链路上根本触发不了，只能靠
// 单元测试里的假 SampleEvent 证明 —— 而验收要的是端到端可注入。
//
// 三条边界：
//   1. 有第三列 → Sample.Ts 取它（毫秒）；
//   2. 没有第三列 → 回落抓取时刻（既有行为，不许变）；
//   3. 第三列是垃圾 → 回落抓取时刻（可选列坏了不能连样本一起丢）。

import (
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestSplitPromLineParsesOptionalTimestamp(t *testing.T) {
	const tsMs = int64(1700000000123)
	line := "mechops_camera_online{resource_id=\"7\",site_code=\"S1\"} 1 " + "1700000000123"

	name, value, ts, ok := splitPromLineTS(line)
	if !ok {
		t.Fatal("splitPromLineTS: ok = false, want true")
	}
	if name != "mechops_camera_online" {
		t.Fatalf("name = %q", name)
	}
	if value != "1" {
		t.Fatalf("value = %q, want 1", value)
	}
	if ts != tsMs {
		t.Fatalf("ts = %d, want %d", ts, tsMs)
	}

	// 无标签的行也必须解析出时间戳（name value ts）。
	name, value, ts, ok = splitPromLineTS("mechops_ups_battery 42.5 1700000000999")
	if !ok || name != "mechops_ups_battery" || value != "42.5" || ts != 1700000000999 {
		t.Fatalf("无标签行解析 = (%q,%q,%d,%v)", name, value, ts, ok)
	}
}

func TestSplitPromLineWithoutTimestamp(t *testing.T) {
	name, value, ts, ok := splitPromLineTS("mechops_ups_battery 42.5")
	if !ok || name != "mechops_ups_battery" || value != "42.5" {
		t.Fatalf("解析 = (%q,%q,%v)", name, value, ok)
	}
	if ts != 0 {
		t.Fatalf("ts = %d, want 0（没有第三列时交给调用方回落抓取时刻）", ts)
	}
}

func TestParsePromTimestampRejectsGarbage(t *testing.T) {
	cases := []string{
		"", "abc", "nan", "NaN", "-Inf", "Inf", "+Inf",
		"0", "-1", "-1700000000000", "1e400", "99999999999999999999999",
	}
	for _, raw := range cases {
		if got := parsePromTimestampMs(raw); got != 0 {
			t.Fatalf("parsePromTimestampMs(%q) = %d, want 0（非法值必须回落，不能当成时间戳）", raw, got)
		}
	}
	// 浮点形式（部分 exporter 会这么写）应当被接受。
	if got := parsePromTimestampMs("1.7e+12"); got != 1700000000000 {
		t.Fatalf("parsePromTimestampMs(1.7e+12) = %d, want 1700000000000", got)
	}
	if got := parsePromTimestampMs("1700000000123.0"); got != 1700000000123 {
		t.Fatalf("parsePromTimestampMs(1700000000123.0) = %d, want 1700000000123", got)
	}
}

func TestParsePromTextUsesTimestampColumn(t *testing.T) {
	old := time.Now().Add(-90 * time.Minute).UnixMilli()
	body := strings.Join([]string{
		"# HELP mechops_camera_online 1 = online",
		"mechops_camera_online{resource_id=\"7\",resource_type=\"camera\"} 1 1700000000123",
		"mechops_camera_online{resource_id=\"7\"} 1", // 无时间戳
		"mechops_camera_online{resource_id=\"7\"} 1 not-a-timestamp",
		"mechops_ups_battery{resource_id=\"7\"} 42.5 " + strconv.FormatInt(old, 10),
		"other_metric{resource_id=\"7\"} 1 1700000000123", // 非 mechops_* 一律丢
	}, "\n")

	before := time.Now()
	samples, err := parsePromText(strings.NewReader(body), Target{ResourceType: "camera"})
	if err != nil {
		t.Fatalf("parsePromText: %v", err)
	}
	if len(samples) != 4 {
		t.Fatalf("samples = %d, want 4（非 mechops_* 必须被跳过）", len(samples))
	}
	if got := samples[0].Ts.UnixMilli(); got != 1700000000123 {
		t.Fatalf("带时间戳的样本 Ts = %d, want 1700000000123", got)
	}
	// 无时间戳 / 垃圾时间戳：回落抓取时刻（落在本次调用的窗口里）。
	for _, i := range []int{1, 2} {
		ts := samples[i].Ts
		if ts.Before(before.Add(-time.Second)) || ts.After(time.Now().Add(time.Second)) {
			t.Fatalf("samples[%d].Ts = %v，应当回落为抓取时刻（before=%v）", i, ts, before)
		}
	}
	if got := samples[3].Ts.UnixMilli(); got != old {
		t.Fatalf("90 分钟前的样本 Ts = %d, want %d（时钟偏差注入就是靠这一条）", got, old)
	}
}
