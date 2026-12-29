package l2config

import (
	"testing"

	"teda/internal/runmodel"
)

func TestConfigTreeBudgetUsesCopyMaxKeys(t *testing.T) {
	raised := (&Config{CopyMaxFiles: 2500, CopyMaxFileBytes: 8 << 20, CopyMaxTotalBytes: 128 << 20}).treeBudget()
	if raised != (runmodel.TreeBudget{MaxFiles: 2500, MaxFileBytes: 8 << 20, MaxTotalBytes: 128 << 20}) {
		t.Fatalf("tree budget = %+v, want configured copy_max_* values", raised)
	}
	small := (&Config{CopyMaxFiles: 5, CopyMaxFileBytes: 1024, CopyMaxTotalBytes: 2048}).treeBudget()
	if small != (runmodel.TreeBudget{MaxFiles: 5, MaxFileBytes: 1024, MaxTotalBytes: 2048}) {
		t.Fatalf("tree budget = %+v, want small copy_max_* values to stay effective", small)
	}
}

func TestConfigTreeBudgetDefaultsWhenUnset(t *testing.T) {
	got := (&Config{}).treeBudget()
	if got != (runmodel.TreeBudget{MaxFiles: 2000, MaxFileBytes: 4 << 20, MaxTotalBytes: 64 << 20}) {
		t.Fatalf("tree budget = %+v, want 2000/4MiB/64MiB defaults", got)
	}
	if got := (*Config)(nil).treeBudget(); got.MaxFiles != 2000 {
		t.Fatalf("nil config budget = %+v, want defaults", got)
	}
}
