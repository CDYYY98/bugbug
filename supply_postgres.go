package main

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed migrations/*.sql
var supplyMigrationFiles embed.FS

type SupplyPostgres struct {
	pool *pgxpool.Pool
}

func OpenSupplyPostgres(ctx context.Context, databaseURL string) (*SupplyPostgres, error) {
	config, err := pgxpool.ParseConfig(strings.TrimSpace(databaseURL))
	if err != nil {
		return nil, fmt.Errorf("parse supply database URL: %w", err)
	}
	config.MaxConnLifetime = 30 * time.Minute
	config.MaxConnIdleTime = 5 * time.Minute
	config.HealthCheckPeriod = time.Minute

	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		return nil, fmt.Errorf("open supply database pool: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping supply database: %w", err)
	}
	return &SupplyPostgres{pool: pool}, nil
}

func (database *SupplyPostgres) Close() {
	if database != nil && database.pool != nil {
		database.pool.Close()
	}
}

func (database *SupplyPostgres) ApplyMigrations(ctx context.Context) error {
	if database == nil || database.pool == nil {
		return errors.New("supply database is not open")
	}
	migrations, err := embeddedSupplyMigrations()
	if err != nil {
		return err
	}

	tx, err := database.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return fmt.Errorf("begin supply migration transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS supply_schema_migrations (
			name TEXT PRIMARY KEY,
			applied_at TIMESTAMPTZ NOT NULL
		)`); err != nil {
		return fmt.Errorf("create supply migration ledger: %w", err)
	}
	for _, migration := range migrations {
		var applied bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM supply_schema_migrations WHERE name = $1)`, migration.Name).Scan(&applied); err != nil {
			return fmt.Errorf("check supply migration %s: %w", migration.Name, err)
		}
		if applied {
			continue
		}
		if _, err := tx.Exec(ctx, migration.SQL); err != nil {
			return fmt.Errorf("apply supply migration %s: %w", migration.Name, err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO supply_schema_migrations(name, applied_at) VALUES ($1, $2)`, migration.Name, time.Now().UTC()); err != nil {
			return fmt.Errorf("record supply migration %s: %w", migration.Name, err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit supply migrations: %w", err)
	}
	return nil
}

type supplyMigration struct {
	Name string
	SQL  string
}

func embeddedSupplyMigrations() ([]supplyMigration, error) {
	entries, err := fs.ReadDir(supplyMigrationFiles, "migrations")
	if err != nil {
		return nil, fmt.Errorf("list supply migrations: %w", err)
	}
	migrations := make([]supplyMigration, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") {
			continue
		}
		payload, err := supplyMigrationFiles.ReadFile("migrations/" + entry.Name())
		if err != nil {
			return nil, fmt.Errorf("read supply migration %s: %w", entry.Name(), err)
		}
		if strings.TrimSpace(string(payload)) == "" {
			return nil, fmt.Errorf("supply migration %s is empty", entry.Name())
		}
		migrations = append(migrations, supplyMigration{Name: entry.Name(), SQL: string(payload)})
	}
	sort.Slice(migrations, func(i, j int) bool { return migrations[i].Name < migrations[j].Name })
	if len(migrations) == 0 {
		return nil, errors.New("no embedded supply migrations")
	}
	return migrations, nil
}
