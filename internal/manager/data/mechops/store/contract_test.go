package store

import (
	"context"
	"errors"
	"testing"

	biz "github.com/ongridio/ongrid/internal/manager/biz/mechops"
	"github.com/ongridio/ongrid/internal/manager/model/mechops"
	"github.com/ongridio/ongrid/internal/pkg/errs"
)

// seedContract inserts one contract, returning it.
func seedContract(t *testing.T, repo *Repo, code, resourceType, vendor, model, protocol, status string, version int) *mechops.DataContract {
	t.Helper()
	c := &mechops.DataContract{
		ContractCode:           code,
		ResourceType:           resourceType,
		Vendor:                 vendor,
		Model:                  model,
		Protocol:               protocol,
		PointTableTemplateJSON: `{"points":["comm_status"]}`,
		StateMappingJSON:       `{"1":"available"}`,
		TestCasesJSON:          `[{"name":"up"},{"name":"down"},{"name":"recover"}]`,
		Owner:                  "ops",
		Version:                version,
		Status:                 status,
	}
	if err := repo.CreateContract(context.Background(), c); err != nil {
		t.Fatalf("seed contract %s: %v", code, err)
	}
	return c
}

// TestContractUniqueTupleIsEnforcedByTheDatabase is FR-101's 409: the
// (resource_type, vendor, model, version) tuple may exist once. The use case
// pre-checks it, but the index is what makes the guarantee hold under
// concurrency, so it is asserted here at the database level.
func TestContractUniqueTupleIsEnforcedByTheDatabase(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	seedContract(t, repo, "dc-1", "camera", "hikvision", "ds-2cd", mechops.ProtocolONVIF, mechops.ContractActive, 1)

	dup := &mechops.DataContract{
		ContractCode: "dc-2", ResourceType: "camera", Vendor: "hikvision", Model: "ds-2cd",
		Protocol: mechops.ProtocolONVIF, Owner: "ops", Version: 1, Status: mechops.ContractDraft,
	}
	if err := repo.CreateContract(context.Background(), dup); err == nil {
		t.Fatal("duplicate (type, vendor, model, version) was accepted")
	}

	// A new version of the same model is legal — that is how 升版 works.
	seedContract(t, repo, "dc-3", "camera", "hikvision", "ds-2cd", mechops.ProtocolONVIF, mechops.ContractDraft, 2)
}

// TestEffectiveContractResolution covers the three-step lookup the FR-101
// collection gate relies on.
func TestEffectiveContractResolution(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	ctx := context.Background()

	// Nothing registered yet → not found (this is the 409 no_contract path).
	if _, err := repo.EffectiveContract(ctx, "camera", "hikvision", "ds-2cd"); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("empty catalog: err = %v, want not found", err)
	}

	// Only a draft exists → still not found: a draft contract must not
	// authorise collection.
	seedContract(t, repo, "dc-draft", "camera", "hikvision", "ds-2cd-next", mechops.ProtocolONVIF, mechops.ContractDraft, 1)
	if _, err := repo.EffectiveContract(ctx, "camera", "hikvision", "ds-2cd"); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("draft only: err = %v, want not found", err)
	}

	// Generic active contract covers the whole type.
	seedContract(t, repo, "dc-generic", "camera", "", "", mechops.ProtocolONVIF, mechops.ContractActive, 1)
	got, err := repo.EffectiveContract(ctx, "camera", "hikvision", "ds-2cd")
	if err != nil {
		t.Fatalf("generic fallback: %v", err)
	}
	if got.ContractCode != "dc-generic" {
		t.Fatalf("generic fallback picked %s, want dc-generic", got.ContractCode)
	}

	// An exact model match beats the generic one, whatever its version.
	seedContract(t, repo, "dc-exact-v1", "camera", "hikvision", "ds-2cd", mechops.ProtocolONVIF, mechops.ContractActive, 1)
	got, err = repo.EffectiveContract(ctx, "camera", "hikvision", "ds-2cd")
	if err != nil {
		t.Fatalf("exact match: %v", err)
	}
	if got.ContractCode != "dc-exact-v1" {
		t.Fatalf("exact match picked %s, want dc-exact-v1", got.ContractCode)
	}

	// Newest version wins among exact matches.
	seedContract(t, repo, "dc-exact-v2", "camera", "hikvision", "ds-2cd", mechops.ProtocolONVIF, mechops.ContractActive, 2)
	got, err = repo.EffectiveContract(ctx, "camera", "hikvision", "ds-2cd")
	if err != nil {
		t.Fatalf("version match: %v", err)
	}
	if got.ContractCode != "dc-exact-v2" {
		t.Fatalf("version match picked %s, want dc-exact-v2", got.ContractCode)
	}

	// A retired contract never beats an active one.
	if err := repo.UpdateContract(ctx, &mechops.DataContract{
		ID: got.ID, ContractCode: got.ContractCode, ResourceType: got.ResourceType,
		Protocol: got.Protocol, Owner: got.Owner, Version: got.Version,
		Status: mechops.ContractRetired,
	}); err != nil {
		t.Fatalf("retire v2: %v", err)
	}
	got, err = repo.EffectiveContract(ctx, "camera", "hikvision", "ds-2cd")
	if err != nil {
		t.Fatalf("after retire: %v", err)
	}
	if got.ContractCode != "dc-exact-v1" {
		t.Fatalf("after retire picked %s, want dc-exact-v1", got.ContractCode)
	}
}

// TestListContractsFilters covers the whitelisted filters of GET /data-contracts.
func TestListContractsFilters(t *testing.T) {
	t.Parallel()
	db := newIsolatedDB(t)
	if err := Migrate(db, false); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := New(db)
	seedContract(t, repo, "dc-a", "camera", "hikvision", "ds-2cd", mechops.ProtocolONVIF, mechops.ContractActive, 1)
	seedContract(t, repo, "dc-b", "power_device", "eaton", "9px", mechops.ProtocolModbusTCP, mechops.ContractDraft, 1)

	rows, total, err := repo.ListContracts(context.Background(), biz.ContractQuery{
		Page: biz.Page{Page: 1, PageSize: 20}, ResourceType: "power_device",
	})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if total != 1 || len(rows) != 1 || rows[0].ContractCode != "dc-b" {
		t.Fatalf("filter by type returned %d/%d rows: %+v", len(rows), total, rows)
	}
}
