package config

// ---------------------------------------------------------------------------
// QA（严过关）独立复核：PRD-001 T-A7 的三个阈值默认值
//
// 除了 Load() 的默认值，这里还校验 `.env.example` 与代码默认值**一致** ——
// 示例文件的三个数如果还是旧的，运维照抄就把默认值改回去了（本轮的全部意义
// 就丢在那一步）。
// ---------------------------------------------------------------------------

import (
	"bufio"
	"os"
	"strconv"
	"strings"
	"testing"
)

func TestQAPRD001ThresholdDefaults(t *testing.T) {
	for _, k := range []string{
		"ONGRID_MECHOPS_OFFLINE_TIMEOUT_SECONDS",
		"ONGRID_MECHOPS_STATE_DEBOUNCE_SECONDS",
		"ONGRID_MECHOPS_DEGRADED_CONSECUTIVE_FAILURES",
	} {
		t.Setenv(k, "")
	}
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.MechOps.OfflineTimeoutSeconds != 120 ||
		cfg.MechOps.StateDebounceSeconds != 120 ||
		cfg.MechOps.DegradedConsecutiveFailures != 1 {
		t.Fatalf("默认阈值 = %d/%d/%d，want 120/120/1",
			cfg.MechOps.OfflineTimeoutSeconds, cfg.MechOps.StateDebounceSeconds,
			cfg.MechOps.DegradedConsecutiveFailures)
	}
}

// TestQAPRD001ThresholdEnvOverride：显式 env 覆盖必须仍然生效，且三个键各自独立。
func TestQAPRD001ThresholdEnvOverride(t *testing.T) {
	t.Setenv("ONGRID_MECHOPS_OFFLINE_TIMEOUT_SECONDS", "150")
	t.Setenv("ONGRID_MECHOPS_STATE_DEBOUNCE_SECONDS", "30")
	t.Setenv("ONGRID_MECHOPS_DEGRADED_CONSECUTIVE_FAILURES", "2")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.MechOps.OfflineTimeoutSeconds != 150 {
		t.Errorf("offline timeout 覆盖失效 = %d", cfg.MechOps.OfflineTimeoutSeconds)
	}
	if cfg.MechOps.StateDebounceSeconds != 30 {
		t.Errorf("state debounce 覆盖失效 = %d", cfg.MechOps.StateDebounceSeconds)
	}
	if cfg.MechOps.DegradedConsecutiveFailures != 2 {
		t.Errorf("degraded failures 覆盖失效 = %d", cfg.MechOps.DegradedConsecutiveFailures)
	}
}

// TestQAPRD001EnvExampleMatchesCodeDefaults：`.env.example` 里的三个值必须与
// 代码默认值逐字相同（它是运维唯一会照抄的那份文件）。
func TestQAPRD001EnvExampleMatchesCodeDefaults(t *testing.T) {
	f, err := os.Open("../../../.env.example")
	if err != nil {
		t.Fatalf("open .env.example: %v", err)
	}
	defer f.Close()

	want := map[string]int{
		"ONGRID_MECHOPS_OFFLINE_TIMEOUT_SECONDS":        120,
		"ONGRID_MECHOPS_STATE_DEBOUNCE_SECONDS":         120,
		"ONGRID_MECHOPS_DEGRADED_CONSECUTIVE_FAILURES":  1,
	}
	got := map[string]int{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		if _, wanted := want[k]; !wanted {
			continue
		}
		n, err := strconv.Atoi(strings.Trim(strings.TrimSpace(v), `"'`))
		if err != nil {
			t.Fatalf(".env.example 的 %s 不是整数：%q", k, v)
		}
		got[k] = n
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("scan .env.example: %v", err)
	}
	for k, w := range want {
		if got[k] != w {
			t.Errorf(".env.example 的 %s = %d，want %d（与代码默认值不一致，运维照抄会改回去）",
				k, got[k], w)
		}
	}
}
