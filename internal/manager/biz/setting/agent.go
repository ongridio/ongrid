package setting

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	model "github.com/ongridio/ongrid/internal/manager/model/setting"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

const (
	defaultAgentLLMTimeout = 120 * time.Second
	minAgentLLMTimeout     = 30 * time.Second
	maxAgentLLMTimeout     = 15 * time.Minute
)

// agent.go — typed accessor for CategoryAgent behaviour toggles. Mirrors the
// telemetry/websearch readers: a thin wrapper over the generic key/value
// Service that bakes in the default so callers don't repeat the policy.

// AgentWriteEnabled reports whether the chat agent may use write/mutating tools.
// Default is DISABLED (fail-safe): an absent row or a read error resolves to
// false, so out-of-the-box the agent is read-only and an admin must explicitly
// opt into writes. This matters because the gate now also unlocks host_bash's
// unrestricted (cmdpolicy-bypass) mode — a permissive default would ship a full
// root command channel by default. Only the literal "true" enables.
func (s *Service) AgentWriteEnabled(ctx context.Context) bool {
	v, found, err := s.Get(ctx, model.CategoryAgent, model.KeyAgentWriteEnabled)
	if err != nil || !found {
		return false
	}
	return v == "true"
}

// AgentCommandPolicyApprovalEnabled opts policy-denied host commands into the
// existing human approval flow. Missing settings and read errors fail closed.
func (s *Service) AgentCommandPolicyApprovalEnabled(ctx context.Context) bool {
	// Bypass the process cache so disabling applies to new calls on every manager.
	row, err := s.repo.Get(ctx, model.CategoryAgent, model.KeyAgentCommandPolicyApprovalEnabled)
	return err == nil && row != nil && row.Value == "true"
}

// AgentToolResultStorageEnabled reads the Labs opt-in for each new run.
func (s *Service) AgentToolResultStorageEnabled(ctx context.Context) bool {
	row, err := s.repo.Get(ctx, model.CategoryAgent, model.KeyAgentToolResultStorageEnabled)
	return err == nil && row != nil && row.Value == "true"
}

// AgentLLMTimeout returns the live assistant LLM timeout. Missing, malformed,
// or out-of-range values fall back to the stable 120 second default so a bad
// setting cannot make assistant work unbounded or immediately fail.
func (s *Service) AgentLLMTimeout(ctx context.Context) time.Duration {
	v, found, err := s.Get(ctx, model.CategoryAgent, model.KeyAgentLLMTimeoutSeconds)
	if err != nil || !found {
		return defaultAgentLLMTimeout
	}
	d, err := parseAgentLLMTimeout(v)
	if err != nil {
		s.log.Warn("invalid agent LLM timeout; using default", slog.String("value", v), slog.Any("err", err))
		return defaultAgentLLMTimeout
	}
	return d
}

// AgentOutputLocale returns the live system-wide Agent output language for
// headless work (no browser context), such as automatic RCA investigations.
// Missing/empty means the caller should keep its contextual fallback: a
// manual RCA follows the operator's Accept-Language, while an automatic RCA
// uses the deployment default. Values are validated on write.
func (s *Service) AgentOutputLocale(ctx context.Context) (string, bool, error) {
	v, found, err := s.Get(ctx, model.CategoryAgent, model.KeyAgentOutputLocale)
	if err != nil || !found {
		return "", false, err
	}
	v = strings.ToLower(strings.TrimSpace(v))
	if v == "" {
		return "", false, nil
	}
	return v, true, nil
}

// AgentRuntimeVersion reads new-session policy without a cache: selection is
// infrequent and must observe the latest persisted administrator choice.
// Empty means follow the release default. Errors must not silently reroute work.
func (s *Service) AgentRuntimeVersion(ctx context.Context) (string, error) {
	row, err := s.repo.Get(ctx, model.CategoryAgent, model.KeyAgentRuntimeVersion)
	if errors.Is(err, errs.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read agent runtime version: %w", err)
	}
	if err := validateAgentSetting(model.KeyAgentRuntimeVersion, row.Value); err != nil {
		return "", err
	}
	if row.Value == "release" {
		return "", nil
	}
	return row.Value, nil
}

// validateAgentSetting validates typed settings before persistence. Other
// agent keys remain backwards-compatible with the generic setting store.
func validateAgentSetting(key, value string) error {
	switch key {
	case model.KeyAgentCommandPolicyApprovalEnabled, model.KeyAgentToolResultStorageEnabled:
		if value != "true" && value != "false" {
			return fmt.Errorf("%w: %s must be true or false", errs.ErrInvalid, key)
		}
		return nil
	case model.KeyAgentRuntimeVersion:
		if value != "release" && value != "v3" && value != "v2" {
			return fmt.Errorf("%w: runtime_version must be release, v3 or v2; v1 is no longer supported", errs.ErrInvalid)
		}
		return nil
	case model.KeyAgentOutputLocale:
		locale := strings.ToLower(strings.TrimSpace(value))
		if locale != "" && locale != "zh" && locale != "en" {
			return fmt.Errorf("%w: Agent output locale must be empty, zh, or en", errs.ErrInvalid)
		}
		return nil
	case model.KeyAgentLLMTimeoutSeconds:
		if _, err := parseAgentLLMTimeout(value); err != nil {
			return fmt.Errorf("%w: %v", errs.ErrInvalid, err)
		}
		return nil
	default:
		return nil
	}
}

func parseAgentLLMTimeout(raw string) (time.Duration, error) {
	seconds, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil {
		return 0, fmt.Errorf("LLM timeout must be an integer number of seconds")
	}
	d := time.Duration(seconds) * time.Second
	if d < minAgentLLMTimeout || d > maxAgentLLMTimeout {
		return 0, fmt.Errorf("LLM timeout must be between %d and %d seconds", int(minAgentLLMTimeout.Seconds()), int(maxAgentLLMTimeout.Seconds()))
	}
	return d, nil
}
