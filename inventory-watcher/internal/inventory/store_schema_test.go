package inventory

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/shopspring/decimal"
)

func testDBURLForSchema(t *testing.T, baseURL, schemaName string) string {
	t.Helper()
	parsed, err := url.Parse(baseURL)
	if err != nil {
		t.Fatalf("parse TEST_DB_URL: %v", err)
	}
	q := parsed.Query()
	q.Set("search_path", schemaName+",public")
	parsed.RawQuery = q.Encode()
	return parsed.String()
}

func TestStore_CustomSchemaIsolation(t *testing.T) {
	if os.Getenv("TEST_SKIP_DB") == "1" {
		t.Skip("TEST_SKIP_DB=1")
	}

	baseURL := os.Getenv("TEST_DB_URL")
	if baseURL == "" {
		baseURL = "postgres://user:pass@localhost:5434/costdb_test"
	}

	ctx := context.Background()
	adminPool, err := pgxpool.New(ctx, baseURL)
	if err != nil {
		t.Fatalf("connect admin pool: %v", err)
	}
	defer adminPool.Close()

	if err := adminPool.Ping(ctx); err != nil {
		t.Fatalf("ping test DB: %v", err)
	}

	suffix := time.Now().UnixNano()
	schemaA := fmt.Sprintf("cost_events_a_%d", suffix)
	schemaB := fmt.Sprintf("cost_events_b_%d", suffix)

	for _, sc := range []string{schemaA, schemaB} {
		ident := pgx.Identifier{sc}.Sanitize()
		if _, err := adminPool.Exec(ctx, "CREATE SCHEMA "+ident); err != nil {
			t.Fatalf("create schema %s: %v", sc, err)
		}
		scName := sc
		t.Cleanup(func() {
			_, _ = adminPool.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+pgx.Identifier{scName}.Sanitize()+" CASCADE")
		})
	}

	// Seed a legacy TEXT kafka_dead_letters.record_key inside schemaA before
	// RunMigrations so we prove schemaEvolutions inspects current_schema()
	// rather than hardcoding 'public'.
	if _, err := adminPool.Exec(ctx, fmt.Sprintf(`
		CREATE TABLE %s.kafka_dead_letters (
			id BIGSERIAL PRIMARY KEY,
			topic TEXT NOT NULL,
			partition INTEGER NOT NULL,
			record_offset BIGINT NOT NULL,
			record_key TEXT NOT NULL DEFAULT '',
			payload BYTEA NOT NULL,
			reason TEXT NOT NULL,
			error_message TEXT NOT NULL,
			failed_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			UNIQUE (topic, partition, record_offset)
		)
	`, pgx.Identifier{schemaA}.Sanitize())); err != nil {
		t.Fatalf("seed legacy kafka_dead_letters in %s: %v", schemaA, err)
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	poolA, err := pgxpool.New(ctx, testDBURLForSchema(t, baseURL, schemaA))
	if err != nil {
		t.Fatalf("connect poolA: %v", err)
	}
	defer poolA.Close()

	poolB, err := pgxpool.New(ctx, testDBURLForSchema(t, baseURL, schemaB))
	if err != nil {
		t.Fatalf("connect poolB: %v", err)
	}
	defer poolB.Close()

	storeA := NewStore(poolA, logger)
	storeB := NewStore(poolB, logger)

	if err := storeA.RunMigrations(ctx); err != nil {
		t.Fatalf("RunMigrations(schemaA): %v", err)
	}
	if err := storeB.RunMigrations(ctx); err != nil {
		t.Fatalf("RunMigrations(schemaB): %v", err)
	}

	// Verify legacy kafka_dead_letters.record_key was migrated to BYTEA in schemaA.
	var dataType string
	if err := adminPool.QueryRow(ctx, `
		SELECT data_type FROM information_schema.columns
		WHERE table_schema = $1 AND table_name = 'kafka_dead_letters' AND column_name = 'record_key'
	`, schemaA).Scan(&dataType); err != nil {
		t.Fatalf("inspect schemaA kafka_dead_letters.record_key: %v", err)
	}
	if dataType != "bytea" {
		t.Fatalf("expected schemaA kafka_dead_letters.record_key data_type=bytea, got %q", dataType)
	}

	// PipelineSummary must succeed on a freshly migrated schema even when
	// another schema in the same database has identical table names and before
	// autovacuum/ANALYZE has populated pg_stat_user_tables.
	freshSummary, err := storeA.PipelineSummary(ctx)
	if err != nil {
		t.Fatalf("PipelineSummary(fresh schemaA): %v", err)
	}
	if freshSummary.Rates != 0 {
		t.Fatalf("expected 0 rates in fresh schemaA, got %d", freshSummary.Rates)
	}

	// Write a full pipeline slice (raw event -> metering -> rate -> cost entry)
	// strictly into schemaA and leave schemaB empty.
	day := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	if _, err := storeA.InsertRawEvent(ctx, RawEvent{
		EventID:      "evt-schema-test-1",
		EventType:    "osac.compute_instance.heartbeat.v1",
		EventSource:  "osac",
		EventTime:    day,
		TenantID:     "tenant-schema-a",
		ResourceType: "compute_instance",
		ResourceID:   "vm-schema-a-1",
		Data:         json.RawMessage(`{"schema":"a"}`),
	}); err != nil {
		t.Fatalf("InsertRawEvent(schemaA): %v", err)
	}

	if err := storeA.InsertMeteringEntryBatch(ctx, []MeteringEntry{{
		ResourceType: "compute_instance",
		ResourceID:   "vm-schema-a-1",
		TenantID:     "tenant-schema-a",
		ProjectID:    "proj-schema-a",
		CatalogItem:  "sku-vm-small",
		MeterName:    "vm_cpu_seconds",
		Value:        3600,
		Unit:         "cpu-seconds",
		PeriodStart:  day,
		PeriodEnd:    day.Add(time.Hour),
	}}); err != nil {
		t.Fatalf("InsertMeteringEntryBatch(schemaA): %v", err)
	}

	unrated, err := storeA.UnratedMeteringEntries(ctx, 10)
	if err != nil || len(unrated) != 1 {
		t.Fatalf("UnratedMeteringEntries(schemaA): got %d err=%v", len(unrated), err)
	}

	rateID, err := storeA.UpsertRate(ctx, RateRecord{
		ResourceType:  "compute_instance",
		CatalogItem:   "sku-vm-small",
		MeterName:     "vm_cpu_seconds",
		CostType:      "Infrastructure",
		PricePerUnit:  decimal.RequireFromString("0.001"),
		Currency:      "USD",
		EffectiveFrom: day.Add(-24 * time.Hour),
	})
	if err != nil {
		t.Fatalf("UpsertRate(schemaA): %v", err)
	}

	if err := storeA.InsertCostEntry(ctx, CostEntry{
		MeteringEntryID: unrated[0].ID,
		RateID:          rateID,
		TenantID:        "tenant-schema-a",
		ProjectID:       "proj-schema-a",
		ResourceType:    "compute_instance",
		ResourceID:      "vm-schema-a-1",
		MeterName:       "vm_cpu_seconds",
		MeteredValue:    3600,
		CostAmount:      decimal.RequireFromString("3.60"),
		Currency:        "USD",
		PeriodStart:     day,
		PeriodEnd:       day.Add(time.Hour),
	}); err != nil {
		t.Fatalf("InsertCostEntry(schemaA): %v", err)
	}

	// Verify v1_daily_cost_rollup and export queries see data in schemaA only.
	var rollupCountA, rollupCountB int
	if err := poolA.QueryRow(ctx, `SELECT count(*) FROM v1_daily_cost_rollup`).Scan(&rollupCountA); err != nil {
		t.Fatalf("query schemaA v1_daily_cost_rollup: %v", err)
	}
	if err := poolB.QueryRow(ctx, `SELECT count(*) FROM v1_daily_cost_rollup`).Scan(&rollupCountB); err != nil {
		t.Fatalf("query schemaB v1_daily_cost_rollup: %v", err)
	}
	if rollupCountA != 1 || rollupCountB != 0 {
		t.Fatalf("expected rollup counts A=1 B=0, got A=%d B=%d", rollupCountA, rollupCountB)
	}

	rollupsA, err := storeA.QueryExportDailyRollups(ctx, []string{"2026-12-15"}, "", true)
	if err != nil {
		t.Fatalf("QueryExportDailyRollups(schemaA): %v", err)
	}
	if len(rollupsA) != 1 || !rollupsA[0].CostAmount.Equal(decimal.RequireFromString("3.60")) {
		t.Fatalf("unexpected schemaA rollups: %+v", rollupsA)
	}

	rollupsB, err := storeB.QueryExportDailyRollups(ctx, []string{"2026-12-15"}, "", true)
	if err != nil {
		t.Fatalf("QueryExportDailyRollups(schemaB): %v", err)
	}
	if len(rollupsB) != 0 {
		t.Fatalf("expected 0 rollups in schemaB, got %d", len(rollupsB))
	}

	// Run ANALYZE in both schemas and confirm PipelineSummary + GetSizingStats
	// stay strictly scoped to current_schema().
	for _, tbl := range []string{"raw_events", "metering_entries", "cost_entries", "wallet_ledger_entries"} {
		if _, err := poolA.Exec(ctx, "ANALYZE "+pgx.Identifier{tbl}.Sanitize()); err != nil {
			t.Fatalf("ANALYZE schemaA.%s: %v", tbl, err)
		}
		if _, err := poolB.Exec(ctx, "ANALYZE "+pgx.Identifier{tbl}.Sanitize()); err != nil {
			t.Fatalf("ANALYZE schemaB.%s: %v", tbl, err)
		}
	}

	summaryA, err := storeA.PipelineSummary(ctx)
	if err != nil {
		t.Fatalf("PipelineSummary(schemaA): %v", err)
	}
	summaryB, err := storeB.PipelineSummary(ctx)
	if err != nil {
		t.Fatalf("PipelineSummary(schemaB): %v", err)
	}
	if summaryA.Rates != 1 || summaryB.Rates != 0 {
		t.Fatalf("expected Rates A=1 B=0, got A=%d B=%d", summaryA.Rates, summaryB.Rates)
	}

	sizingA := storeA.GetSizingStats(ctx)
	sizingB := storeB.GetSizingStats(ctx)
	if sizingA.TableRows["cost_entries"] != 1 || sizingB.TableRows["cost_entries"] != 0 {
		t.Fatalf("expected GetSizingStats cost_entries A=1 B=0, got A=%d B=%d",
			sizingA.TableRows["cost_entries"], sizingB.TableRows["cost_entries"])
	}
	if sizingA.TableRows["raw_events"] != 1 || sizingB.TableRows["raw_events"] != 0 {
		t.Fatalf("expected GetSizingStats raw_events A=1 B=0, got A=%d B=%d",
			sizingA.TableRows["raw_events"], sizingB.TableRows["raw_events"])
	}
}
