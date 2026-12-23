package catalogsync

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/osac-project/cost-event-consumer/internal/inventory"
)

func setupKokuCatalogSchema(t *testing.T, ctx context.Context, pool *pgxpool.Pool) string {
	t.Helper()
	schema := fmt.Sprintf("org_catsync_%d", time.Now().UnixNano())
	ident := pgx.Identifier{schema}.Sanitize()
	if _, err := pool.Exec(ctx, "CREATE SCHEMA "+ident); err != nil {
		t.Fatalf("create schema %s: %v", schema, err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+ident+" CASCADE")
	})

	ddl := fmt.Sprintf(`
		CREATE TABLE %s.price_list (
			uuid UUID PRIMARY KEY,
			name TEXT NOT NULL,
			description TEXT NOT NULL DEFAULT '',
			currency TEXT NOT NULL DEFAULT 'USD',
			effective_start_date DATE NOT NULL,
			effective_end_date DATE NOT NULL,
			enabled BOOLEAN NOT NULL DEFAULT TRUE,
			version INTEGER NOT NULL DEFAULT 1,
			rates JSONB NOT NULL DEFAULT '[]'::jsonb,
			created_timestamp TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_timestamp TIMESTAMPTZ NOT NULL DEFAULT NOW()
		);
		CREATE TABLE %s.cost_model_catalog (
			uuid UUID PRIMARY KEY,
			name VARCHAR(255) NOT NULL,
			description TEXT NOT NULL DEFAULT '',
			enabled BOOLEAN NOT NULL DEFAULT TRUE,
			version INTEGER NOT NULL DEFAULT 1,
			source VARCHAR(16) NOT NULL DEFAULT 'manual',
			external_id VARCHAR(255),
			deleted_at TIMESTAMPTZ,
			created_timestamp TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_timestamp TIMESTAMPTZ NOT NULL DEFAULT NOW()
		);
		CREATE UNIQUE INDEX uq_catalog_name_active ON %s.cost_model_catalog (name) WHERE deleted_at IS NULL;
		CREATE UNIQUE INDEX uq_catalog_source_ext_active ON %s.cost_model_catalog (source, external_id) WHERE external_id IS NOT NULL AND deleted_at IS NULL;

		CREATE TABLE %s.cost_model_catalog_item (
			uuid UUID PRIMARY KEY,
			catalog_id UUID NOT NULL REFERENCES %s.cost_model_catalog(uuid) ON DELETE NO ACTION,
			external_sku VARCHAR(255) NOT NULL,
			external_id VARCHAR(255),
			osac_tenant_id VARCHAR(255),
			name VARCHAR(255) NOT NULL,
			description TEXT NOT NULL DEFAULT '',
			object_type VARCHAR(16) NOT NULL,
			external_type VARCHAR(32),
			published BOOLEAN NOT NULL DEFAULT TRUE,
			source VARCHAR(16) NOT NULL DEFAULT 'manual',
			osac_version INTEGER,
			deleted_at TIMESTAMPTZ,
			created_timestamp TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_timestamp TIMESTAMPTZ NOT NULL DEFAULT NOW()
		);
		CREATE UNIQUE INDEX uq_ci_sku_active ON %s.cost_model_catalog_item (external_sku, COALESCE(osac_tenant_id, '')) WHERE deleted_at IS NULL;
		CREATE UNIQUE INDEX uq_ci_name_active ON %s.cost_model_catalog_item (name, COALESCE(osac_tenant_id, '')) WHERE deleted_at IS NULL;
		CREATE UNIQUE INDEX uq_ci_source_ext_active ON %s.cost_model_catalog_item (source, external_type, external_id) WHERE external_id IS NOT NULL AND deleted_at IS NULL;

		CREATE TABLE %s.cost_model_catalog_item_rate (
			uuid UUID PRIMARY KEY,
			price_list_id UUID NOT NULL REFERENCES %s.price_list(uuid) ON DELETE NO ACTION,
			catalog_item_id UUID NOT NULL REFERENCES %s.cost_model_catalog_item(uuid) ON DELETE NO ACTION,
			measurement VARCHAR(16) NOT NULL,
			rate NUMERIC(33, 15) NOT NULL,
			cost_type VARCHAR(20) NOT NULL DEFAULT 'Infrastructure',
			created_timestamp TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_timestamp TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			UNIQUE (price_list_id, catalog_item_id)
		);
	`, ident, ident, ident, ident, ident, ident, ident, ident, ident, ident, ident, ident)
	if _, err := pool.Exec(ctx, ddl); err != nil {
		t.Fatalf("create koku catalog tables: %v", err)
	}
	return schema
}

func TestSyncer_UpsertCollisionsUnpublishAndOrderedDelete(t *testing.T) {
	if os.Getenv("TEST_SKIP_DB") == "1" {
		t.Skip("TEST_SKIP_DB=1")
	}
	dbURL := os.Getenv("TEST_DB_URL")
	if dbURL == "" {
		dbURL = "postgres://user:pass@localhost:5434/costdb_test"
	}

	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		t.Fatalf("connect test DB: %v", err)
	}
	defer pool.Close()

	schema := setupKokuCatalogSchema(t, ctx, pool)
	ident := pgx.Identifier{schema}.Sanitize()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	syncer := New(pool, schema, logger)

	// 1. Initial sync: VM item (with metadata.name -> external_sku), bare metal with
	// empty name (F3 fallback to ID) + duplicate display title (F2 disambiguation),
	// plus a colliding bare-metal SKU sharing VM's external_sku (F2 skip).
	res, err := syncer.Sync(ctx, []inventory.CatalogItemRecord{
		{
			CatalogItemID: "osac-vm-1",
			ItemType:      "compute_instance",
			Name:          "gold-vm-4c",
			Title:         "Gold Instance",
			Description:   "4 vCPU VM",
			Published:     true,
			OSACVersion:   1,
		},
		{
			CatalogItemID: "osac-bm-fallback-id",
			ItemType:      "bare_metal_instance",
			Name:          "",
			Title:         "Gold Instance", // same title -> disambiguated
			Description:   "Bare metal host",
			Published:     true,
			OSACVersion:   1,
		},
		{
			CatalogItemID: "osac-bm-collision",
			ItemType:      "bare_metal_instance",
			Name:          "gold-vm-4c", // collides with VM external_sku -> skipped
			Title:         "Colliding BM",
			Published:     true,
			OSACVersion:   1,
		},
	})
	if err != nil {
		t.Fatalf("initial sync: %v", err)
	}
	if res.Upserted != 2 || res.Collisions != 1 || !res.Notified {
		t.Fatalf("unexpected initial sync result: %+v", res)
	}

	// Verify disambiguated name and F3 fallback SKU.
	var bmSKU, bmName, bmObjType string
	if err := pool.QueryRow(ctx, fmt.Sprintf(`
		SELECT external_sku, name, object_type FROM %s.cost_model_catalog_item
		WHERE external_id = 'osac-bm-fallback-id' AND deleted_at IS NULL
	`, ident)).Scan(&bmSKU, &bmName, &bmObjType); err != nil {
		t.Fatalf("query bm item: %v", err)
	}
	if bmSKU != "osac-bm-fallback-id" || bmName != "Gold Instance (osac-bm-fallback-id)" || bmObjType != "node" {
		t.Fatalf("unexpected BM mapping: sku=%q name=%q type=%q", bmSKU, bmName, bmObjType)
	}

	// Attach a PriceList + CatalogItemRate to gold-vm-4c.
	var vmUUID string
	if err := pool.QueryRow(ctx, fmt.Sprintf(`
		SELECT uuid::text FROM %s.cost_model_catalog_item WHERE external_id = 'osac-vm-1'
	`, ident)).Scan(&vmUUID); err != nil {
		t.Fatalf("get vm uuid: %v", err)
	}
	plUUID := uuid.NewString()
	if _, err := pool.Exec(ctx, fmt.Sprintf(`
		INSERT INTO %s.price_list (uuid, name, effective_start_date, effective_end_date, version)
		VALUES ($1::uuid, 'Dec List', '2026-12-01', '2026-12-31', 1)
	`, ident), plUUID); err != nil {
		t.Fatalf("insert price list: %v", err)
	}
	if _, err := pool.Exec(ctx, fmt.Sprintf(`
		INSERT INTO %s.cost_model_catalog_item_rate (uuid, price_list_id, catalog_item_id, measurement, rate)
		VALUES ($1::uuid, $2::uuid, $3::uuid, 'hour', 0.50)
	`, ident), uuid.NewString(), plUUID, vmUUID); err != nil {
		t.Fatalf("insert catalog item rate: %v", err)
	}

	// 2. F6: Unpublishing (published=false) must NOT delete rates or set deleted_at.
	res, err = syncer.Sync(ctx, []inventory.CatalogItemRecord{
		{
			CatalogItemID: "osac-vm-1",
			ItemType:      "compute_instance",
			Name:          "gold-vm-4c",
			Title:         "Gold Instance",
			Description:   "4 vCPU VM",
			Published:     false,
			OSACVersion:   2,
		},
	})
	if err != nil {
		t.Fatalf("unpublish sync: %v", err)
	}
	if res.Upserted != 1 || res.RatesRemoved != 0 || res.Deleted != 0 {
		t.Fatalf("unexpected unpublish result: %+v", res)
	}
	var rateCount int
	if err := pool.QueryRow(ctx, fmt.Sprintf(`SELECT count(*) FROM %s.cost_model_catalog_item_rate`, ident)).Scan(&rateCount); err != nil {
		t.Fatal(err)
	}
	if rateCount != 1 {
		t.Fatalf("F6 violated: unpublish deleted catalog rate (remaining=%d)", rateCount)
	}

	// 3. Real OSAC deletion -> explicit ordered delete (NO ON DELETE CASCADE):
	// removes rate, bumps price_list.version, soft-deletes item, emits pg_notify.
	listenConn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire listen conn: %v", err)
	}
	defer listenConn.Release()
	if _, err := listenConn.Exec(ctx, "LISTEN "+NotifyChannel); err != nil {
		t.Fatalf("LISTEN: %v", err)
	}

	deletedAt := time.Now().UTC()
	res, err = syncer.Sync(ctx, []inventory.CatalogItemRecord{
		{
			CatalogItemID: "osac-vm-1",
			ItemType:      "compute_instance",
			Name:          "gold-vm-4c",
			Title:         "Gold Instance",
			Published:     false,
			OSACVersion:   2,
			DeletedAt:     &deletedAt,
		},
	})
	if err != nil {
		t.Fatalf("delete sync: %v", err)
	}
	if res.Deleted != 1 || res.RatesRemoved != 1 || res.AffectedPriceLists != 1 || !res.Notified {
		t.Fatalf("unexpected delete sync result: %+v", res)
	}

	var plVersion int
	if err := pool.QueryRow(ctx, fmt.Sprintf(`SELECT version FROM %s.price_list WHERE uuid = $1::uuid`, ident), plUUID).Scan(&plVersion); err != nil {
		t.Fatal(err)
	}
	if plVersion != 2 {
		t.Fatalf("expected price_list version bumped to 2, got %d", plVersion)
	}

	var remainingRates int
	if err := pool.QueryRow(ctx, fmt.Sprintf(`SELECT count(*) FROM %s.cost_model_catalog_item_rate`, ident)).Scan(&remainingRates); err != nil {
		t.Fatal(err)
	}
	if remainingRates != 0 {
		t.Fatalf("expected 0 rates after explicit ordered delete, got %d", remainingRates)
	}

	var softDeleted bool
	if err := pool.QueryRow(ctx, fmt.Sprintf(`SELECT deleted_at IS NOT NULL FROM %s.cost_model_catalog_item WHERE uuid = $1::uuid`, ident), vmUUID).Scan(&softDeleted); err != nil {
		t.Fatal(err)
	}
	if !softDeleted {
		t.Fatalf("expected item to be soft-deleted (deleted_at IS NOT NULL)")
	}

	waitCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	notif, err := listenConn.Conn().WaitForNotification(waitCtx)
	if err != nil {
		t.Fatalf("expected pg_notify on %s, got err=%v", NotifyChannel, err)
	}
	if notif.Payload != schema {
		t.Fatalf("expected notification payload %q, got %q", schema, notif.Payload)
	}
}
