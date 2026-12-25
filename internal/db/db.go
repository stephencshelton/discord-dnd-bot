// Package db provides the PostgreSQL connection pool, embedded migrations, and
// typed data-access methods (the Store) used by every service.
package db

import (
	"context"
	"embed"
	"fmt"
	"io/fs"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/stephencshelton/discord-dnd-bot/internal/config"
	"github.com/stephencshelton/discord-dnd-bot/internal/metrics"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

// DB wraps a pgx pool.
type DB struct {
	Pool *pgxpool.Pool
}

// Connect opens a pgx pool using the provided database config.
func Connect(ctx context.Context, cfg config.DatabaseConfig) (*DB, error) {
	pcfg, err := pgxpool.ParseConfig(cfg.DSN())
	if err != nil {
		return nil, fmt.Errorf("parse database url: %w", err)
	}
	if cfg.MaxConns > 0 {
		pcfg.MaxConns = cfg.MaxConns
	}
	if cfg.ConnMaxLifetime > 0 {
		pcfg.MaxConnLifetime = cfg.ConnMaxLifetime
	}
	pool, err := pgxpool.NewWithConfig(ctx, pcfg)
	if err != nil {
		return nil, fmt.Errorf("connect database: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping database: %w", err)
	}
	return &DB{Pool: pool}, nil
}

// Close releases the pool.
func (d *DB) Close() {
	if d.Pool != nil {
		d.Pool.Close()
	}
}

// ReportPoolStats periodically publishes pgx pool statistics as gauges (and a
// debug log line) until the context is cancelled. Gives visibility into pool
// exhaustion / acquire contention. Best effort and panic-safe.
func (d *DB) ReportPoolStats(ctx context.Context, log *slog.Logger, every time.Duration) {
	if d.Pool == nil {
		return
	}
	if log == nil {
		log = slog.Default()
	}
	defer func() {
		if r := recover(); r != nil {
			metrics.PanicsRecovered.WithLabelValues("goroutine").Inc()
			log.Error("db pool-stats reporter panicked; recovered", "panic", r)
		}
	}()
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s := d.Pool.Stat()
			metrics.DBPoolConns.WithLabelValues("total").Set(float64(s.TotalConns()))
			metrics.DBPoolConns.WithLabelValues("acquired").Set(float64(s.AcquiredConns()))
			metrics.DBPoolConns.WithLabelValues("idle").Set(float64(s.IdleConns()))
			log.Debug("db pool stats",
				"total", s.TotalConns(),
				"acquired", s.AcquiredConns(),
				"idle", s.IdleConns(),
				"max", s.MaxConns(),
				"acquire_count", s.AcquireCount(),
				"empty_acquire_count", s.EmptyAcquireCount(),
			)
		}
	}
}

// migrationRunner abstracts the SQL operations performed by Migrate so the
// lexical-order skip/apply loop can be unit-tested without a live PostgreSQL.
type migrationRunner interface {
	EnsureSchemaMigrationsTable(ctx context.Context) error
	AppliedMigrations(ctx context.Context) (map[string]bool, error)
	ApplyMigration(ctx context.Context, filename, sql string) error
}

type pgxMigrationRunner struct {
	conn *pgxpool.Conn
}

func (r pgxMigrationRunner) EnsureSchemaMigrationsTable(ctx context.Context) error {
	_, err := r.conn.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS schema_migrations (
			filename TEXT PRIMARY KEY,
			applied_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`)
	if err != nil {
		return fmt.Errorf("ensure schema_migrations table: %w", err)
	}
	return nil
}

func (r pgxMigrationRunner) AppliedMigrations(ctx context.Context) (map[string]bool, error) {
	rows, err := r.conn.Query(ctx, `SELECT filename FROM schema_migrations`)
	if err != nil {
		return nil, fmt.Errorf("query applied migrations: %w", err)
	}
	defer rows.Close()

	applied := make(map[string]bool)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, fmt.Errorf("scan applied migration filename: %w", err)
		}
		applied[name] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate applied migrations: %w", err)
	}
	return applied, nil
}

func (r pgxMigrationRunner) ApplyMigration(ctx context.Context, filename, stmt string) error {
	tx, err := r.conn.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin migration %s tx: %w", filename, err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, stmt); err != nil {
		return fmt.Errorf("apply migration %s: %w", filename, err)
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO schema_migrations (filename) VALUES ($1) ON CONFLICT (filename) DO NOTHING`,
		filename,
	); err != nil {
		return fmt.Errorf("record migration %s: %w", filename, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit migration %s: %w", filename, err)
	}
	return nil
}

// Migrate applies all embedded .sql migrations in lexical order under a
// Postgres session advisory lock, recording each applied filename in
// schema_migrations so already-applied files are skipped on subsequent boots.
// Skipping previously applied files prevents older migrations (such as
// 0017_catalog_sell.sql) from re-running and narrowing constraints after newer
// migrations (such as 0018_catalog_use.sql) have already shipped and written
// rows.
//
// embedDim sizes the pgvector column for /ask retrieval, substituted for the
// __EMBED_DIM__ placeholder in the embeddings migration.
func (d *DB) Migrate(ctx context.Context, embedDim int) error {
	// Serialize migrations across concurrently-starting replicas with a session
	// advisory lock, so two gateways don't race on DDL.
	conn, err := d.Pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("acquire migration conn: %w", err)
	}
	defer conn.Release()
	const migrationLockKey = 0x646E6462 // "dndb"
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock($1)`, migrationLockKey); err != nil {
		return fmt.Errorf("acquire migration lock: %w", err)
	}
	defer func() { _, _ = conn.Exec(ctx, `SELECT pg_advisory_unlock($1)`, migrationLockKey) }()

	return applyEmbeddedMigrations(ctx, migrationsFS, pgxMigrationRunner{conn: conn}, embedDim)
}

func applyEmbeddedMigrations(ctx context.Context, fsys fs.ReadFileFS, runner migrationRunner, embedDim int) error {
	if embedDim < 1 {
		embedDim = 1536
	}
	if err := runner.EnsureSchemaMigrationsTable(ctx); err != nil {
		return err
	}
	applied, err := runner.AppliedMigrations(ctx)
	if err != nil {
		return err
	}
	entries, err := fs.ReadDir(fsys, "migrations")
	if err != nil {
		return err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".sql") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	dimStr := strconv.Itoa(embedDim)
	for _, name := range names {
		if applied[name] {
			continue
		}
		sqlBytes, err := fsys.ReadFile("migrations/" + name)
		if err != nil {
			return err
		}
		stmt := strings.ReplaceAll(string(sqlBytes), "__EMBED_DIM__", dimStr)
		if err := runner.ApplyMigration(ctx, name, stmt); err != nil {
			return err
		}
	}
	return nil
}
