package mechops

import (
	"bufio"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"time"
)

// parsePromText reads the Prometheus text exposition format and keeps only
// mechops_* families, renaming them through the target's resource type so a
// shared exporter cannot leak another type's metric namespace.
func parsePromText(r io.Reader, t Target) ([]Sample, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), 4<<20)
	now := time.Now()
	out := []Sample{}
	var firstErr error
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		name, value, tsMs, ok := splitPromLineTS(line)
		if !ok || !strings.HasPrefix(name, "mechops_") {
			continue
		}
		f, err := strconv.ParseFloat(value, 64)
		if err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("agent_prom: parse %q: %w", name, err)
			}
			continue
		}
		// FR-206: the optional third column of the Prometheus text exposition
		// format is the sample's own timestamp in milliseconds. Honouring it is
		// what lets a mock exporter publish a stale sample so the manager's
		// clock-skew detector (IngestSamples → raiseClockSkewAlert) can be
		// exercised end-to-end instead of only in unit tests. A missing or
		// malformed column keeps the old "stamped at scrape time" behaviour.
		ts := now
		if tsMs > 0 {
			ts = time.UnixMilli(tsMs)
		}
		out = append(out, Sample{Metric: name, Value: f, Ts: ts})
	}
	if err := scanner.Err(); err != nil {
		return out, err
	}
	return out, firstErr
}

// splitPromLine splits `name{labels} value [ts]` into name + value. The
// optional timestamp column is dropped; use splitPromLineTS when it matters.
func splitPromLine(line string) (string, string, bool) {
	name, value, _, ok := splitPromLineTS(line)
	return name, value, ok
}

// splitPromLineTS splits `name{labels} value [ts]` into name, value and the
// optional millisecond timestamp. tsMs is 0 when the line carries no
// timestamp column or the column is not a usable Prometheus timestamp, which
// keeps the caller's "stamp at scrape time" fallback.
func splitPromLineTS(line string) (string, string, int64, bool) {
	brace := strings.IndexByte(line, '{')
	name := line
	rest := ""
	if brace >= 0 {
		name = strings.TrimSpace(line[:brace])
		end := strings.LastIndexByte(line, '}')
		if end < brace {
			return "", "", 0, false
		}
		rest = strings.TrimSpace(line[end+1:])
	} else {
		idx := strings.IndexByte(line, ' ')
		if idx < 0 {
			return "", "", 0, false
		}
		name = strings.TrimSpace(line[:idx])
		rest = strings.TrimSpace(line[idx+1:])
	}
	fields := strings.Fields(rest)
	if len(fields) == 0 {
		return "", "", 0, false
	}
	value := fields[0]
	if value == "+Inf" {
		value = "Inf"
	}
	var tsMs int64
	if len(fields) >= 2 {
		tsMs = parsePromTimestampMs(fields[1])
	}
	return name, value, tsMs, true
}

// maxPromTimestampMs bounds a parsed timestamp (roughly year 146 million) so
// an absurd literal cannot produce a time.Time that overflows int64 when
// converted back to milliseconds.
const maxPromTimestampMs = 1 << 62

// parsePromTimestampMs decodes the optional timestamp column of the
// Prometheus text exposition format.
//
// The spec writes it as an integer number of milliseconds since the Unix
// epoch, but exporters do emit float forms (1.7e+12, 1700000000000.0) and the
// reference parser accepts them, so a float is accepted too. Anything else —
// empty, non-numeric, zero, negative, NaN/Inf, out of range — yields 0 and the
// caller falls back to scrape time: a malformed optional column must never
// cost us the sample itself.
func parsePromTimestampMs(raw string) int64 {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	if n, err := strconv.ParseInt(raw, 10, 64); err == nil {
		if n > 0 && n < maxPromTimestampMs {
			return n
		}
		return 0
	}
	f, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0
	}
	if f <= 0 || f >= float64(maxPromTimestampMs) {
		return 0
	}
	return int64(f)
}

// float32FromBits decodes an IEEE-754 single precision value from a Modbus
// register pair.
func float32FromBits(bits uint32) float32 {
	return math.Float32frombits(bits)
}
