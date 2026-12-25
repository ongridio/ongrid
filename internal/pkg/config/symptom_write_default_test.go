package config

import "testing"

// FR-303 / P2: symptom aggregation Pass A must write by default; the env
// switch is kept so an operator can still disable it (rollback/grey).
func TestSymptomWriteDefaultsToTrue(t *testing.T) {
	t.Setenv("ONGRID_MECHOPS_SYMPTOM_WRITE", "")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !cfg.MechOps.SymptomWrite {
		t.Fatal("SymptomWrite default = false, want true (FR-303 症状默认落库)")
	}
	t.Setenv("ONGRID_MECHOPS_SYMPTOM_WRITE", "false")
	cfg, err = Load()
	if err != nil {
		t.Fatalf("Load(false): %v", err)
	}
	if cfg.MechOps.SymptomWrite {
		t.Fatal("SymptomWrite=false override ignored")
	}
}
