package registry

import (
	"strings"
	"testing"

	"github.com/fedorenko-sv/forge/internal/orchestrator"
)

// Pure unit tests — no database required, always run.

func TestLoadMigrations(t *testing.T) {
	migrations, err := LoadMigrations()
	if err != nil {
		t.Fatalf("LoadMigrations: %v", err)
	}
	if len(migrations) == 0 {
		t.Fatal("expected at least the 0001 baseline migration")
	}
	for i, m := range migrations {
		if m.Version <= 0 {
			t.Errorf("migration %d: bad version", i)
		}
		if m.SQL == "" {
			t.Errorf("migration %s: empty SQL", m.Name)
		}
		if i > 0 && migrations[i-1].Version >= m.Version {
			t.Errorf("migrations not strictly ordered: %s then %s",
				migrations[i-1].Name, m.Name)
		}
	}
	// Baseline must create the frozen-schema tables (architecture-review R4 keys).
	base := migrations[0].SQL
	for _, want := range []string{
		"CREATE TABLE IF NOT EXISTS tasks",
		"CREATE TABLE IF NOT EXISTS stage_runs",
		"PRIMARY KEY (run_id, stage, attempt, started_at)",
		"CREATE TABLE IF NOT EXISTS run_outcomes",
		"CREATE TABLE IF NOT EXISTS decisions",
		"CREATE TABLE IF NOT EXISTS pending_approvals",
	} {
		if !strings.Contains(base, want) {
			t.Errorf("baseline migration missing %q", want)
		}
	}
}

func TestRunIDMapping(t *testing.T) {
	if got := RunIDForTaskID("abc"); got != orchestrator.WorkflowIDPrefix+"-abc" {
		t.Errorf("RunIDForTaskID = %q", got)
	}
	if got := TaskIDFromRunID("forge-run-abc"); got != "abc" {
		t.Errorf("TaskIDFromRunID = %q", got)
	}
	if got := TaskIDFromRunID("unrelated"); got != "" {
		t.Errorf("TaskIDFromRunID(unprefixed) = %q, want empty", got)
	}
}
