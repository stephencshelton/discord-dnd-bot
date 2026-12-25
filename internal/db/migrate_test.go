package db

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
)

type fakeMigrationRunner struct {
	ensured     bool
	applied     map[string]bool
	executed    []string
	executedSQL map[string]string
	failOn      string
}

func (f *fakeMigrationRunner) EnsureSchemaMigrationsTable(_ context.Context) error {
	f.ensured = true
	return nil
}

func (f *fakeMigrationRunner) AppliedMigrations(_ context.Context) (map[string]bool, error) {
	out := make(map[string]bool, len(f.applied))
	for k, v := range f.applied {
		out[k] = v
	}
	return out, nil
}

func (f *fakeMigrationRunner) ApplyMigration(_ context.Context, filename, sql string) error {
	if f.failOn != "" && filename == f.failOn {
		return errors.New("simulated migration failure")
	}
	f.executed = append(f.executed, filename)
	if f.executedSQL == nil {
		f.executedSQL = make(map[string]string)
	}
	f.executedSQL[filename] = sql
	if f.applied == nil {
		f.applied = make(map[string]bool)
	}
	f.applied[filename] = true
	return nil
}

// TestApplyEmbeddedMigrationsSkipsAlreadyAppliedAndRecordsNew protects the
// boot-time invariant that once a migration (such as 0017_catalog_sell.sql) is
// recorded in schema_migrations, subsequent restarts skip it rather than
// re-running older DDL that could fail against rows created by newer
// migrations (such as 0018_catalog_use.sql).
func TestApplyEmbeddedMigrationsSkipsAlreadyAppliedAndRecordsNew(t *testing.T) {
	fsys := fstest.MapFS{
		"migrations/0018_catalog_use.sql":  {Data: []byte("SELECT 'use';")},
		"migrations/0001_init.sql":         {Data: []byte("CREATE TABLE t (v vector(__EMBED_DIM__));")},
		"migrations/0017_catalog_sell.sql": {Data: []byte("ALTER TABLE catalog_orders ADD CONSTRAINT c CHECK (order_kind IN ('purchase','craft','sell'));")},
		"migrations/README.txt":            {Data: []byte("not a migration")},
	}

	runner := &fakeMigrationRunner{
		applied: map[string]bool{
			"0001_init.sql": true,
		},
	}

	// First run: 0001 skipped, 0017 and 0018 executed in lexical order.
	if err := applyEmbeddedMigrations(context.Background(), fsys, runner, 768); err != nil {
		t.Fatalf("first applyEmbeddedMigrations error: %v", err)
	}
	if !runner.ensured {
		t.Fatal("EnsureSchemaMigrationsTable was not called")
	}
	wantFirst := []string{"0017_catalog_sell.sql", "0018_catalog_use.sql"}
	if !slices.Equal(runner.executed, wantFirst) {
		t.Fatalf("first run executed = %v, want %v", runner.executed, wantFirst)
	}

	// Second run (simulating pod restart after 'use' rows exist): all applied
	// files are skipped, including 0017_catalog_sell.sql.
	runner.executed = nil
	if err := applyEmbeddedMigrations(context.Background(), fsys, runner, 768); err != nil {
		t.Fatalf("second applyEmbeddedMigrations error: %v", err)
	}
	if len(runner.executed) != 0 {
		t.Fatalf("second run re-executed already-applied migrations: %v", runner.executed)
	}

	// Fresh DB run: verifies __EMBED_DIM__ substitution and default fallback.
	fresh := &fakeMigrationRunner{}
	if err := applyEmbeddedMigrations(context.Background(), fsys, fresh, 0); err != nil {
		t.Fatalf("fresh applyEmbeddedMigrations error: %v", err)
	}
	if !strings.Contains(fresh.executedSQL["0001_init.sql"], "vector(1536)") {
		t.Errorf("expected default 1536 embedDim substitution, got %q", fresh.executedSQL["0001_init.sql"])
	}
}
