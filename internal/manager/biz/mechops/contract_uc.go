package mechops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// ---------------------------------------------------------------------------
// 数据契约用例（FR-101）
//
// 契约是「一类设备 + 一个厂商型号 + 一个协议」的接入说明：点表模板、状态映射、
// 3 条冒烟用例、owner、版本、适用固件。它同时是采集的准入条件 —— 除 icmp 以外
// 的协议没有在用契约就不得启用采集（409 mechops.no_contract）。
// ---------------------------------------------------------------------------

// ErrNoContract is the FR-101 sentinel: the asset has no contract that
// authorises a non-icmp collection channel. Mapped to 409 mechops.no_contract.
var ErrNoContract = errors.New("mechops.no_contract")

// ErrContractConflict is the FR-101 uniqueness sentinel:
// (resource_type, vendor, model, version) already exists.
// Mapped to 409 mechops.contract_conflict.
var ErrContractConflict = errors.New("mechops.contract_conflict")

// noContractError wraps ErrNoContract with a human-readable reason. It also
// wraps errs.ErrConflict so any generic status mapping still yields 409.
func noContractError(format string, args ...any) error {
	return fmt.Errorf("%w: %w: %s", errs.ErrConflict, ErrNoContract, fmt.Sprintf(format, args...))
}

// contractConflictError wraps ErrContractConflict the same way.
func contractConflictError(format string, args ...any) error {
	return fmt.Errorf("%w: %w: %s", errs.ErrConflict, ErrContractConflict, fmt.Sprintf(format, args...))
}

// ListDataContracts returns the contract page.
//
// The not-wired guard is the same one GetDataContract / CreateDataContract
// use: a nil repository must degrade to mechops.not_wired (501) on every path,
// never to a nil-pointer panic that the HTTP layer reports as 500 (QA S0-R2).
func (s *Service) ListDataContracts(ctx context.Context, p Page, q ContractQuery) ([]*mechops.DataContract, int64, error) {
	if s.dep.Contracts == nil {
		return nil, 0, fmt.Errorf("%w: contracts are not wired", errs.ErrNotWiredYet)
	}
	p.Normalize()
	q.Page = p
	if q.Protocol != "" && !mechops.IsValidProtocol(q.Protocol) {
		return nil, 0, invalid("invalid protocol")
	}
	if q.Status != "" && !mechops.IsValidContractStatus(q.Status) {
		return nil, 0, invalid("invalid status")
	}
	return s.dep.Contracts.ListContracts(ctx, q)
}

// GetDataContract loads one contract.
func (s *Service) GetDataContract(ctx context.Context, id uint64) (*mechops.DataContract, error) {
	if s.dep.Contracts == nil {
		return nil, fmt.Errorf("%w: contracts are not wired", errs.ErrNotWiredYet)
	}
	return s.dep.Contracts.GetContract(ctx, id)
}

// CreateDataContract registers a contract. Registering the same definition
// twice is 409 mechops.contract_conflict — that is what makes "契约升版" a
// deliberate act instead of an accidental overwrite.
//
// A new version is created by POSTing the same (resource_type, vendor, model)
// with the previous `version` left at 0: the use case bumps it to max+1, so the
// devices already bound to v1 keep a stable reference (FR-101 升版需回归).
func (s *Service) CreateDataContract(ctx context.Context, in *mechops.DataContract) (*mechops.DataContract, error) {
	if s.dep.Contracts == nil {
		return nil, fmt.Errorf("%w: contracts are not wired", errs.ErrNotWiredYet)
	}
	if strings.TrimSpace(in.ContractCode) == "" {
		return nil, invalid("contract_code is required")
	}
	if strings.TrimSpace(in.ResourceType) == "" {
		return nil, invalid("resource_type is required")
	}
	if strings.TrimSpace(in.Owner) == "" {
		return nil, invalid("owner is required")
	}
	if !mechops.IsValidProtocol(in.Protocol) {
		return nil, invalid("protocol must be one of the 8 benchmark protocols")
	}
	if !mechops.ProtocolAllowed(in.ResourceType, in.Protocol) {
		return nil, invalid("protocol %q is not allowed for type %q", in.Protocol, in.ResourceType)
	}
	// The type must exist in the catalog: a contract for a type nobody can
	// create assets of is dead weight, and it hides a typo.
	if s.dep.Types != nil {
		typ, err := s.dep.Types.GetType(ctx, in.ResourceType)
		if err != nil {
			return nil, err
		}
		if !typ.Enabled {
			return nil, invalid("resource type %q is disabled", in.ResourceType)
		}
	}
	if problems := validateContractJSON(in); len(problems) > 0 {
		return nil, invalid("contract invalid: %s", strings.Join(problems, "; "))
	}
	// contract_code is its own unique key (uk_dc_code). Check it before the
	// tuple so reusing a naming convention across types reports the field that
	// actually collided instead of a misleading tuple message (QA S0-R2).
	if existing, err := s.dep.Contracts.GetContractByCode(ctx, in.ContractCode); err == nil && existing != nil {
		return nil, contractConflictError("contract_code %q already exists (contract for %s)",
			in.ContractCode, existing.ResourceType)
	} else if err != nil && !errors.Is(err, errs.ErrNotFound) {
		return nil, err
	}
	applyContractDefaults(in)
	if in.Version <= 0 {
		// Auto-bump: this is how a 升版 is expressed without the caller having
		// to know the current max version.
		next, err := s.nextContractVersion(ctx, in.ResourceType, in.Vendor, in.Model)
		if err != nil {
			return nil, err
		}
		in.Version = next
	} else if existing, _, err := s.dep.Contracts.ListContracts(ctx, ContractQuery{
		Page:         Page{Page: 1, PageSize: 200},
		ResourceType: in.ResourceType,
	}); err == nil {
		for _, c := range existing {
			if c.Vendor == in.Vendor && c.Model == in.Model && c.Version == in.Version {
				return nil, contractConflictError(
					"contract for (%s, %s, %s, v%d) already exists as %s",
					in.ResourceType, in.Vendor, in.Model, in.Version, c.ContractCode)
			}
		}
	}
	// The activation floor is checked after the version is resolved: "version
	// must be >= 1" is a consequence of registering, not of the caller's input.
	if in.Status == mechops.ContractActive {
		if problems := validateContractActivation(in); len(problems) > 0 {
			return nil, invalid("contract cannot be active: %s", strings.Join(problems, "; "))
		}
	}
	in.ID = 0
	if err := s.dep.Contracts.CreateContract(ctx, in); err != nil {
		if isDuplicate(err) {
			return nil, contractConflictError(
				"contract for (%s, %s, %s, v%d) already exists",
				in.ResourceType, in.Vendor, in.Model, in.Version)
		}
		return nil, err
	}
	return in, nil
}

// UpdateDataContract patches a contract in place. Definitional fields
// (resource_type / vendor / model / version) are immutable here by design.
func (s *Service) UpdateDataContract(ctx context.Context, id uint64, patch *mechops.DataContract) (*mechops.DataContract, error) {
	if s.dep.Contracts == nil {
		return nil, fmt.Errorf("%w: contracts are not wired", errs.ErrNotWiredYet)
	}
	cur, err := s.dep.Contracts.GetContract(ctx, id)
	if err != nil {
		return nil, err
	}
	if patch.Protocol != "" && patch.Protocol != cur.Protocol {
		if !mechops.IsValidProtocol(patch.Protocol) {
			return nil, invalid("protocol must be one of the 8 benchmark protocols")
		}
		if !mechops.ProtocolAllowed(cur.ResourceType, patch.Protocol) {
			return nil, invalid("protocol %q is not allowed for type %q", patch.Protocol, cur.ResourceType)
		}
		if cur.Status == mechops.ContractActive {
			return nil, conflict("the protocol of an active contract cannot change; register a new version")
		}
		cur.Protocol = patch.Protocol
	}
	if patch.PointTableTemplateJSON != "" {
		cur.PointTableTemplateJSON = patch.PointTableTemplateJSON
	}
	if patch.StateMappingJSON != "" {
		cur.StateMappingJSON = patch.StateMappingJSON
	}
	if patch.TestCasesJSON != "" {
		cur.TestCasesJSON = patch.TestCasesJSON
	}
	if patch.FirmwareRange != "" {
		cur.FirmwareRange = patch.FirmwareRange
	}
	if patch.Owner != "" {
		cur.Owner = patch.Owner
	}
	if patch.Status != "" {
		if !mechops.IsValidContractStatus(patch.Status) {
			return nil, invalid("invalid status")
		}
		cur.Status = patch.Status
	}
	applyContractDefaults(cur)
	if problems := validateContractJSON(cur); len(problems) > 0 {
		return nil, invalid("contract invalid: %s", strings.Join(problems, "; "))
	}
	if cur.Status == mechops.ContractActive {
		if problems := validateContractActivation(cur); len(problems) > 0 {
			return nil, invalid("contract cannot be active: %s", strings.Join(problems, "; "))
		}
	}
	if err := s.dep.Contracts.UpdateContract(ctx, cur); err != nil {
		return nil, err
	}
	return cur, nil
}

// ContractTestCaseResult is one observed smoke case of POST /data-contracts/{id}/test.
type ContractTestCaseResult struct {
	Name   string `json:"name"`
	Passed bool   `json:"passed"`
	Detail string `json:"detail"`
}

// ContractTestInput is the body of POST /data-contracts/{id}/test. Both fields
// are optional: without cases the endpoint only re-validates the definition.
type ContractTestInput struct {
	Cases []ContractTestCaseResult `json:"cases"`
	// Activate promotes a valid draft to active. It is explicit rather than
	// implicit so a smoke run can never publish a contract by accident.
	Activate bool `json:"activate"`
}

// ContractTestResult is the verdict of POST /data-contracts/{id}/test.
type ContractTestResult struct {
	Valid     bool                     `json:"valid"`
	Problems  []string                 `json:"problems"`
	Cases     []ContractTestCaseResult `json:"cases"`
	Activated bool                     `json:"activated"`
	Contract  *mechops.DataContract    `json:"contract,omitempty"`
}

// TestDataContract validates one contract and, when cases are supplied, checks
// that all of them passed. Activation is allowed only on a clean run: this is
// the closest thing FR-101 has to "契约与设备绑定，升版需回归".
func (s *Service) TestDataContract(ctx context.Context, id uint64, in *ContractTestInput) (*ContractTestResult, error) {
	if s.dep.Contracts == nil {
		return nil, fmt.Errorf("%w: contracts are not wired", errs.ErrNotWiredYet)
	}
	c, err := s.dep.Contracts.GetContract(ctx, id)
	if err != nil {
		return nil, err
	}
	out := &ContractTestResult{Problems: []string{}, Cases: in.Cases, Contract: c}
	out.Problems = append(out.Problems, validateContractJSON(c)...)
	out.Problems = append(out.Problems, validateContractActivation(c)...)
	if len(in.Cases) > 0 {
		if len(in.Cases) < mechops.MinContractTestCases {
			out.Problems = append(out.Problems, fmt.Sprintf(
				"at least %d smoke cases must be reported, got %d", mechops.MinContractTestCases, len(in.Cases)))
		}
		for _, cs := range in.Cases {
			if !cs.Passed {
				detail := cs.Detail
				if detail == "" {
					detail = "case did not pass"
				}
				out.Problems = append(out.Problems, fmt.Sprintf("case %q failed: %s", cs.Name, detail))
			}
		}
	}
	out.Valid = len(out.Problems) == 0
	if out.Valid && in.Activate && c.Status != mechops.ContractActive {
		c.Status = mechops.ContractActive
		if err := s.dep.Contracts.UpdateContract(ctx, c); err != nil {
			return nil, err
		}
		out.Activated = true
		out.Contract = c
	}
	return out, nil
}

// RequireActiveContract reports the contract that authorises non-icmp
// collection of one resource, or ErrNoContract.
//
// Resolution order mirrors FR-101's binding rule: an explicitly bound
// resources.data_contract_id wins; otherwise the effective contract of
// (type, vendor, model).
//
// A missing Contracts repository is fail-CLOSED: an unwired gateway must not
// silently authorise every non-icmp channel (QA S0-R2). The caller maps
// errs.ErrNotWiredYet onto 501 mechops.not_wired (mapError:
// http.StatusNotImplemented), which is the honest answer —
// "I cannot check" is not "no contract needed". Production wires it in
// cmd/ongrid/bootstrap_mechops.go; the acceptance harness does too.
func (s *Service) RequireActiveContract(ctx context.Context, res *mechops.Resource) (*mechops.DataContract, error) {
	if res == nil {
		return nil, nil
	}
	if s.dep.Contracts == nil {
		return nil, fmt.Errorf(
			"%w: the data-contract repository is not wired; a non-icmp collection channel cannot be authorised",
			errs.ErrNotWiredYet)
	}
	if res.DataContractID != nil {
		c, err := s.dep.Contracts.GetContract(ctx, *res.DataContractID)
		if err != nil {
			if errors.Is(err, errs.ErrNotFound) {
				return nil, noContractError("resource %s is bound to contract %d which no longer exists",
					res.ResourceCode, *res.DataContractID)
			}
			return nil, err
		}
		if c.Status != mechops.ContractActive {
			return nil, noContractError("resource %s is bound to contract %s which is %s, not active",
				res.ResourceCode, c.ContractCode, c.Status)
		}
		return c, nil
	}
	c, err := s.dep.Contracts.EffectiveContract(ctx, res.ResourceType, res.Vendor, res.Model)
	if err != nil {
		if errors.Is(err, errs.ErrNotFound) {
			return nil, noContractError(
				"no active data contract for (%s, vendor=%q, model=%q); register one with POST /data-contracts",
				res.ResourceType, res.Vendor, res.Model)
		}
		return nil, err
	}
	return c, nil
}

// nextContractVersion returns max(version)+1 for one (type, vendor, model).
func (s *Service) nextContractVersion(ctx context.Context, resourceType, vendor, model string) (int, error) {
	rows, _, err := s.dep.Contracts.ListContracts(ctx, ContractQuery{
		Page: Page{Page: 1, PageSize: 200}, ResourceType: resourceType,
	})
	if err != nil {
		return 0, err
	}
	max := 0
	for _, c := range rows {
		if c.Vendor == vendor && c.Model == model && c.Version > max {
			max = c.Version
		}
	}
	return max + 1, nil
}

// applyContractDefaults fills the columns whose zero value is not a meaningful
// value (empty status / empty JSON document). Version is deliberately NOT
// defaulted here: 0 means "bump to the next version", which CreateDataContract
// resolves against the existing rows.
func applyContractDefaults(c *mechops.DataContract) {
	if c.Status == "" {
		c.Status = mechops.ContractDraft
	}
	c.Status = strings.ToLower(strings.TrimSpace(c.Status))
	if strings.TrimSpace(c.PointTableTemplateJSON) == "" {
		c.PointTableTemplateJSON = "{}"
	}
	if strings.TrimSpace(c.StateMappingJSON) == "" {
		c.StateMappingJSON = "{}"
	}
	if strings.TrimSpace(c.TestCasesJSON) == "" {
		c.TestCasesJSON = "[]"
	}
}

// validateContractJSON reports structural problems that make a contract
// unusable regardless of its status. Anything stored as *JSON must at least
// parse: a broken template would fail on the Edge, far from the operator who
// typed it.
func validateContractJSON(c *mechops.DataContract) []string {
	out := []string{}
	if !mechops.IsValidProtocol(c.Protocol) {
		out = append(out, "protocol must be one of the 8 benchmark protocols")
	}
	if c.Protocol != "" && !mechops.ProtocolAllowed(c.ResourceType, c.Protocol) {
		out = append(out, fmt.Sprintf("protocol %q is not allowed for type %q", c.Protocol, c.ResourceType))
	}
	if strings.TrimSpace(c.Owner) == "" {
		out = append(out, "owner is required")
	}
	for _, f := range []struct {
		name, raw string
	}{
		{"point_table_template_json", c.PointTableTemplateJSON},
		{"state_mapping_json", c.StateMappingJSON},
		{"test_cases_json", c.TestCasesJSON},
	} {
		if strings.TrimSpace(f.raw) == "" {
			continue
		}
		if !json.Valid([]byte(f.raw)) {
			out = append(out, f.name+" must be valid JSON")
		}
	}
	if _, err := mechops.ParseContractTestCases(c.TestCasesJSON); err != nil {
		out = append(out, "test_cases_json must be a JSON array of {name,input,expected}")
	}
	return out
}

// validateContractActivation reports the extra conditions FR-101 puts on a
// contract that is actually used: 3 smoke cases and a version >= 1.
func validateContractActivation(c *mechops.DataContract) []string {
	out := []string{}
	cases, err := mechops.ParseContractTestCases(c.TestCasesJSON)
	if err != nil {
		return append(out, "test_cases_json must be a JSON array of {name,input,expected}")
	}
	if len(cases) < mechops.MinContractTestCases {
		out = append(out, fmt.Sprintf("at least %d test cases are required to activate, got %d",
			mechops.MinContractTestCases, len(cases)))
	}
	for i, cs := range cases {
		if strings.TrimSpace(cs.Name) == "" {
			out = append(out, fmt.Sprintf("test case #%d has no name", i+1))
		}
	}
	if c.Version < 1 {
		out = append(out, "version must be >= 1")
	}
	return out
}
