package catalogsync

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/osac-project/cost-event-consumer/internal/inventory"
)

const (
	OSACCatalogSource     = "osac"
	OSACCatalogExternalID = "osac-default"
	OSACCatalogName       = "OSAC Catalog"
	NotifyChannel         = "koku_catalog_rates_changed"
)

// SyncResult summarizes one OSAC -> Koku catalog synchronization pass.
type SyncResult struct {
	Upserted            int
	Deleted             int
	RatesRemoved        int
	AffectedPriceLists  int
	Collisions          int
	Notified            bool
}

// Syncer synchronizes OSAC catalog items stored in inventory_catalog_item into
// Koku's tenant schema (cost_model_catalog, cost_model_catalog_item, and
// explicit ordered deletes on cost_model_catalog_item_rate without DB CASCADE).
type Syncer struct {
	pool       *pgxpool.Pool
	kokuSchema string
	logger     *slog.Logger
}

// New creates a Syncer targeting the given Koku tenant schema (e.g. "org1234567").
func New(pool *pgxpool.Pool, kokuSchema string, logger *slog.Logger) *Syncer {
	return &Syncer{
		pool:       pool,
		kokuSchema: strings.TrimSpace(kokuSchema),
		logger:     logger,
	}
}

func (s *Syncer) tbl(name string) string {
	return pgx.Identifier{s.kokuSchema, name}.Sanitize()
}

// MapObjectType maps OSAC catalog table/item types to PRD-COST-8021 object_type values.
func MapObjectType(itemType string) string {
	switch strings.ToLower(strings.TrimSpace(itemType)) {
	case "compute_instance":
		return "VM"
	case "bare_metal_instance", "bare_metal":
		return "node"
	case "cluster", "cluster_order":
		return "cluster"
	default:
		return "VM"
	}
}

// Sync reads all OSAC catalog items (including tombstones) from store and
// reconciles them into <kokuSchema>.cost_model_catalog*.
func (s *Syncer) SyncFromStore(ctx context.Context, store *inventory.Store) (*SyncResult, error) {
	items, err := store.ListCatalogItemsIncludingDeleted(ctx)
	if err != nil {
		return nil, fmt.Errorf("list catalog items for sync: %w", err)
	}
	return s.Sync(ctx, items)
}

// Sync reconciles the provided OSAC catalog item snapshot into Koku's tenant schema.
func (s *Syncer) Sync(ctx context.Context, items []inventory.CatalogItemRecord) (*SyncResult, error) {
	res := &SyncResult{}
	if s.kokuSchema == "" || len(items) == 0 {
		return res, nil
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin catalog sync tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	catalogUUID, err := s.ensureOSACCatalog(ctx, tx)
	if err != nil {
		return nil, err
	}

	var deletedItems []inventory.CatalogItemRecord
	var activeItems []inventory.CatalogItemRecord
	for _, item := range items {
		if item.DeletedAt != nil {
			deletedItems = append(deletedItems, item)
		} else {
			activeItems = append(activeItems, item)
		}
	}

	// Process deletions first so freed SKUs/names are immediately reusable by recreated items.
	if len(deletedItems) > 0 {
		if err := s.processDeletions(ctx, tx, catalogUUID, deletedItems, res); err != nil {
			return nil, err
		}
	}

	for _, item := range activeItems {
		changed, err := s.upsertItem(ctx, tx, catalogUUID, item, res)
		if err != nil {
			return nil, err
		}
		if changed {
			res.Upserted++
		}
	}

	if res.Upserted > 0 || res.Deleted > 0 {
		if _, err := tx.Exec(ctx, fmt.Sprintf(`
			UPDATE %s SET version = version + 1, updated_timestamp = NOW() WHERE uuid = $1
		`, s.tbl("cost_model_catalog")), catalogUUID); err != nil {
			return nil, fmt.Errorf("bump OSAC catalog version: %w", err)
		}
		if _, err := tx.Exec(ctx, `SELECT pg_notify($1, $2)`, NotifyChannel, s.kokuSchema); err != nil {
			return nil, fmt.Errorf("notify catalog change: %w", err)
		}
		res.Notified = true
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit catalog sync tx: %w", err)
	}
	return res, nil
}

func (s *Syncer) ensureOSACCatalog(ctx context.Context, tx pgx.Tx) (string, error) {
	var existingUUID string
	err := tx.QueryRow(ctx, fmt.Sprintf(`
		SELECT uuid::text FROM %s
		WHERE source = $1 AND external_id = $2 AND deleted_at IS NULL
		LIMIT 1
	`, s.tbl("cost_model_catalog")), OSACCatalogSource, OSACCatalogExternalID).Scan(&existingUUID)
	if err == nil {
		return existingUUID, nil
	}
	if err != pgx.ErrNoRows {
		return "", fmt.Errorf("lookup OSAC catalog: %w", err)
	}

	newUUID := uuid.NewString()
	_, err = tx.Exec(ctx, fmt.Sprintf(`
		INSERT INTO %s (uuid, name, description, enabled, version, source, external_id, created_timestamp, updated_timestamp)
		VALUES ($1::uuid, $2, $3, TRUE, 1, $4, $5, NOW(), NOW())
	`, s.tbl("cost_model_catalog")), newUUID, OSACCatalogName, "Auto-synced read-only catalog from OSAC", OSACCatalogSource, OSACCatalogExternalID)
	if err != nil {
		return "", fmt.Errorf("create synthetic OSAC catalog: %w", err)
	}
	return newUUID, nil
}

func (s *Syncer) upsertItem(ctx context.Context, tx pgx.Tx, catalogUUID string, item inventory.CatalogItemRecord, res *SyncResult) (bool, error) {
	externalSKU := strings.TrimSpace(item.Name)
	if externalSKU == "" {
		externalSKU = item.CatalogItemID
	}
	displayName := strings.TrimSpace(item.Title)
	if displayName == "" {
		displayName = externalSKU
	}
	objectType := MapObjectType(item.ItemType)
	var osacTenant *string
	if t := strings.TrimSpace(item.Tenant); t != "" {
		osacTenant = &t
	}
	tenantCoalesce := ""
	if osacTenant != nil {
		tenantCoalesce = *osacTenant
	}

	// 1. Check if this exact OSAC item already exists (active).
	var existingUUID, curSKU, curName, curDesc, curObjType string
	var curPublished bool
	var curOSACVer *int32
	err := tx.QueryRow(ctx, fmt.Sprintf(`
		SELECT uuid::text, external_sku, name, description, object_type, published, osac_version
		FROM %s
		WHERE source = $1 AND external_type = $2 AND external_id = $3 AND deleted_at IS NULL
		LIMIT 1
	`, s.tbl("cost_model_catalog_item")), OSACCatalogSource, item.ItemType, item.CatalogItemID).Scan(
		&existingUUID, &curSKU, &curName, &curDesc, &curObjType, &curPublished, &curOSACVer,
	)
	if err != nil && err != pgx.ErrNoRows {
		return false, fmt.Errorf("lookup catalog item %s/%s: %w", item.ItemType, item.CatalogItemID, err)
	}

	// 2. Check cross-table SKU collision (F2): another active item with the same
	// (external_sku, osac_tenant_id) and a different UUID.
	var skuOwnerUUID string
	skuErr := tx.QueryRow(ctx, fmt.Sprintf(`
		SELECT uuid::text FROM %s
		WHERE external_sku = $1
		  AND COALESCE(osac_tenant_id, '') = $2
		  AND deleted_at IS NULL
		LIMIT 1
	`, s.tbl("cost_model_catalog_item")), externalSKU, tenantCoalesce).Scan(&skuOwnerUUID)
	if skuErr == nil && skuOwnerUUID != existingUUID {
		res.Collisions++
		if s.logger != nil {
			s.logger.Error("cross-table OSAC catalog SKU collision; skipping item to avoid corrupting rates",
				"external_sku", externalSKU, "external_type", item.ItemType, "external_id", item.CatalogItemID,
				"tenant", tenantCoalesce, "existing_uuid", skuOwnerUUID)
		}
		return false, nil
	} else if skuErr != nil && skuErr != pgx.ErrNoRows {
		return false, fmt.Errorf("check SKU collision %s: %w", externalSKU, skuErr)
	}

	// 3. Disambiguate display name if another active item already uses it (F2).
	resolvedName, err := s.resolveUniqueName(ctx, tx, displayName, externalSKU, tenantCoalesce, existingUUID)
	if err != nil {
		return false, err
	}

	if existingUUID != "" {
		verSame := (curOSACVer != nil && *curOSACVer == item.OSACVersion) || (curOSACVer == nil && item.OSACVersion == 0)
		if curSKU == externalSKU && curName == resolvedName && curDesc == item.Description &&
			curObjType == objectType && curPublished == item.Published && verSame {
			return false, nil
		}
		_, err = tx.Exec(ctx, fmt.Sprintf(`
			UPDATE %s
			SET external_sku = $2,
			    osac_tenant_id = $3,
			    name = $4,
			    description = $5,
			    object_type = $6,
			    published = $7,
			    osac_version = $8,
			    updated_timestamp = NOW()
			WHERE uuid = $1::uuid
		`, s.tbl("cost_model_catalog_item")),
			existingUUID, externalSKU, osacTenant, resolvedName, item.Description,
			objectType, item.Published, item.OSACVersion)
		if err != nil {
			return false, fmt.Errorf("update catalog item %s: %w", existingUUID, err)
		}
		return true, nil
	}

	newUUID := uuid.NewString()
	_, err = tx.Exec(ctx, fmt.Sprintf(`
		INSERT INTO %s (
			uuid, catalog_id, external_sku, external_id, osac_tenant_id,
			name, description, object_type, external_type, published,
			source, osac_version, created_timestamp, updated_timestamp
		) VALUES (
			$1::uuid, $2::uuid, $3, $4, $5,
			$6, $7, $8, $9, $10,
			$11, $12, NOW(), NOW()
		)
	`, s.tbl("cost_model_catalog_item")),
		newUUID, catalogUUID, externalSKU, item.CatalogItemID, osacTenant,
		resolvedName, item.Description, objectType, item.ItemType, item.Published,
		OSACCatalogSource, item.OSACVersion)
	if err != nil {
		return false, fmt.Errorf("insert catalog item %s/%s: %w", item.ItemType, item.CatalogItemID, err)
	}
	return true, nil
}

func (s *Syncer) resolveUniqueName(ctx context.Context, tx pgx.Tx, candidate, externalSKU, tenantCoalesce, selfUUID string) (string, error) {
	check := func(name string) (bool, error) {
		var ownerUUID string
		err := tx.QueryRow(ctx, fmt.Sprintf(`
			SELECT uuid::text FROM %s
			WHERE name = $1 AND COALESCE(osac_tenant_id, '') = $2 AND deleted_at IS NULL
			LIMIT 1
		`, s.tbl("cost_model_catalog_item")), name, tenantCoalesce).Scan(&ownerUUID)
		if err == pgx.ErrNoRows {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		return ownerUUID != selfUUID, nil
	}

	taken, err := check(candidate)
	if err != nil {
		return "", err
	}
	if !taken {
		return candidate, nil
	}

	disambiguated := fmt.Sprintf("%s (%s)", candidate, externalSKU)
	if len(disambiguated) > 255 {
		disambiguated = disambiguated[:255]
	}
	if s.logger != nil {
		s.logger.Warn("OSAC catalog display name collision; disambiguating with SKU",
			"original_name", candidate, "resolved_name", disambiguated, "external_sku", externalSKU)
	}
	return disambiguated, nil
}

// processDeletions implements the explicit ordered deletion sequence without
// database-level ON DELETE CASCADE (PRD-COST-8021 §3.1):
//  1. DELETE FROM cost_model_catalog_item_rate WHERE catalog_item_id = ANY(...) RETURNING price_list_id
//  2. UPDATE price_list SET version = version + 1 WHERE uuid = ANY(affected_price_lists)
//  3. UPDATE cost_model_catalog_item SET deleted_at = NOW() WHERE uuid = ANY(...)
func (s *Syncer) processDeletions(ctx context.Context, tx pgx.Tx, _ string, deleted []inventory.CatalogItemRecord, res *SyncResult) error {
	var targetUUIDs []string
	for _, item := range deleted {
		var itemUUID string
		err := tx.QueryRow(ctx, fmt.Sprintf(`
			SELECT uuid::text FROM %s
			WHERE source = $1 AND external_type = $2 AND external_id = $3 AND deleted_at IS NULL
			LIMIT 1
		`, s.tbl("cost_model_catalog_item")), OSACCatalogSource, item.ItemType, item.CatalogItemID).Scan(&itemUUID)
		if err == pgx.ErrNoRows {
			continue
		}
		if err != nil {
			return fmt.Errorf("lookup deleted catalog item %s/%s: %w", item.ItemType, item.CatalogItemID, err)
		}
		targetUUIDs = append(targetUUIDs, itemUUID)
	}
	if len(targetUUIDs) == 0 {
		return nil
	}

	// Step 1: Explicitly remove SKU rates referencing these items and collect affected price lists.
	rows, err := tx.Query(ctx, fmt.Sprintf(`
		DELETE FROM %s
		WHERE catalog_item_id = ANY($1::uuid[])
		RETURNING price_list_id::text
	`, s.tbl("cost_model_catalog_item_rate")), targetUUIDs)
	if err != nil {
		return fmt.Errorf("explicit delete catalog item rates: %w", err)
	}
	affectedSet := make(map[string]struct{})
	for rows.Next() {
		var plID string
		if err := rows.Scan(&plID); err != nil {
			rows.Close()
			return err
		}
		res.RatesRemoved++
		affectedSet[plID] = struct{}{}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	// Step 2: Bump version on every affected price list.
	if len(affectedSet) > 0 {
		affectedIDs := make([]string, 0, len(affectedSet))
		for id := range affectedSet {
			affectedIDs = append(affectedIDs, id)
		}
		if _, err := tx.Exec(ctx, fmt.Sprintf(`
			UPDATE %s SET version = version + 1, updated_timestamp = NOW()
			WHERE uuid = ANY($1::uuid[])
		`, s.tbl("price_list")), affectedIDs); err != nil {
			return fmt.Errorf("bump affected price list versions: %w", err)
		}
		res.AffectedPriceLists = len(affectedIDs)
	}

	// Step 3: Soft-delete the catalog items so closed-month reports keep resolving names.
	tag, err := tx.Exec(ctx, fmt.Sprintf(`
		UPDATE %s
		SET deleted_at = NOW(), updated_timestamp = NOW()
		WHERE uuid = ANY($1::uuid[]) AND deleted_at IS NULL
	`, s.tbl("cost_model_catalog_item")), targetUUIDs)
	if err != nil {
		return fmt.Errorf("soft-delete catalog items: %w", err)
	}
	res.Deleted = int(tag.RowsAffected())
	return nil
}
