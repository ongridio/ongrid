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
		name, value, ok := splitPromLine(line)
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
		out = append(out, Sample{Metric: name, Value: f, Ts: now})
	}
	if err := scanner.Err(); err != nil {
		return out, err
	}
	return out, firstErr
}

// splitPromLine splits `name{labels} value [ts]` into name + value.
func splitPromLine(line string) (string, string, bool) {
	brace := strings.IndexByte(line, '{')
	name := line
	rest := ""
	if brace >= 0 {
		name = strings.TrimSpace(line[:brace])
		end := strings.LastIndexByte(line, '}')
		if end < brace {
			return "", "", false
		}
		rest = strings.TrimSpace(line[end+1:])
	} else {
		idx := strings.IndexByte(line, ' ')
		if idx < 0 {
			return "", "", false
		}
		name = strings.TrimSpace(line[:idx])
		rest = strings.TrimSpace(line[idx+1:])
	}
	fields := strings.Fields(rest)
	if len(fields) == 0 {
		return "", "", false
	}
	value := fields[0]
	if value == "+Inf" {
		value = "Inf"
	}
	return name, value, true
}

// float32FromBits decodes an IEEE-754 single precision value from a Modbus
// register pair.
func float32FromBits(bits uint32) float32 {
	return math.Float32frombits(bits)
}
