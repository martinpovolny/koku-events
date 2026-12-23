package rating

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/shopspring/decimal"
)

const CatalogRatesNotifyChannel = "koku_catalog_rates_changed"

// EffectiveCatalogRate mirrors one row of <koku_schema>.v1_effective_catalog_rates.
type EffectiveCatalogRate struct {
	ProviderUUID       string
	CostModelUUID      string
	PriceListUUID      string
	Priority           int
	EffectiveStartDate time.Time
	EffectiveEndDate   time.Time
	Currency           string
	CatalogUUID        string
	CatalogName        string
	CatalogItemUUID    string
	ExternalSKU        string
	ExternalID         string
	OSACTenantID       string
	ItemName           string
	ObjectType         string
	ExternalType       string
	RateUUID           string
	Measurement        string
	Rate               decimal.Decimal
	PerSecondRate      *decimal.Decimal
	CostType           string
	UpdatedAt          time.Time
}

// PriceListWindow represents one attached price list's validity window and
// priority so winning-price-list resolution matches PriceListManager verbatim
// even when the highest-priority price list contains zero catalog item rates.
type PriceListWindow struct {
	ProviderUUID       string
	PriceListUUID      string
	Priority           int
	EffectiveStartDate time.Time
	EffectiveEndDate   time.Time
}

type catalogRateSnapshot struct {
	windows     []PriceListWindow
	rates       []EffectiveCatalogRate
	byPriceList map[string][]EffectiveCatalogRate
	fingerprint string
}

// CatalogRateProvider maintains an in-memory date-indexed view of Koku's
// v1_effective_catalog_rates, kept fresh via PostgreSQL LISTEN/NOTIFY plus a
// 30-second safety poll.
type CatalogRateProvider struct {
	pool         *pgxpool.Pool
	kokuSchema   string
	providerUUID string
	pollInterval time.Duration
	logger       *slog.Logger

	mu   sync.RWMutex
	snap *catalogRateSnapshot
}

// NewCatalogRateProvider creates a provider reading <kokuSchema>.v1_effective_catalog_rates.
// providerUUID may be empty to match any Events provider attached in that schema.
func NewCatalogRateProvider(pool *pgxpool.Pool, kokuSchema, providerUUID string, logger *slog.Logger) *CatalogRateProvider {
	return &CatalogRateProvider{
		pool:         pool,
		kokuSchema:   strings.TrimSpace(kokuSchema),
		providerUUID: strings.TrimSpace(providerUUID),
		pollInterval: 30 * time.Second,
		logger:       logger,
		snap:         buildCatalogRateSnapshot(nil, nil),
	}
}

// NewStaticCatalogRateProvider creates an in-memory provider for unit tests.
func NewStaticCatalogRateProvider(windows []PriceListWindow, rates []EffectiveCatalogRate) *CatalogRateProvider {
	return &CatalogRateProvider{
		snap: buildCatalogRateSnapshot(windows, rates),
	}
}

// SetPollInterval overrides the fallback poll interval (useful in tests).
func (p *CatalogRateProvider) SetPollInterval(d time.Duration) {
	if d > 0 {
		p.pollInterval = d
	}
}

func (p *CatalogRateProvider) tbl(name string) string {
	return pgx.Identifier{p.kokuSchema, name}.Sanitize()
}

// Reload queries <kokuSchema>.v1_effective_catalog_rates (and attached price
// list windows) and returns true if the effective rate set changed.
func (p *CatalogRateProvider) Reload(ctx context.Context) (bool, error) {
	if p.pool == nil || p.kokuSchema == "" {
		return false, nil
	}

	rates, err := p.queryEffectiveRates(ctx)
	if err != nil {
		return false, err
	}
	windows, err := p.queryPriceListWindows(ctx)
	if err != nil {
		// Fallback gracefully if only the view grant is available.
		windows = deriveWindowsFromRates(rates)
	}

	next := buildCatalogRateSnapshot(windows, rates)

	p.mu.Lock()
	changed := p.snap == nil || p.snap.fingerprint != next.fingerprint
	p.snap = next
	p.mu.Unlock()

	if changed && p.logger != nil {
		p.logger.Info("reloaded Koku effective catalog rates",
			"schema", p.kokuSchema, "rates", len(rates), "windows", len(windows))
	}
	return changed, nil
}

func (p *CatalogRateProvider) queryEffectiveRates(ctx context.Context) ([]EffectiveCatalogRate, error) {
	q := fmt.Sprintf(`
		SELECT
			provider_uuid::text,
			cost_model_uuid::text,
			price_list_uuid::text,
			priority,
			effective_start_date,
			effective_end_date,
			currency,
			catalog_uuid::text,
			catalog_name,
			catalog_item_uuid::text,
			external_sku,
			COALESCE(external_id, ''),
			COALESCE(osac_tenant_id, ''),
			item_name,
			object_type,
			COALESCE(external_type, ''),
			rate_uuid::text,
			measurement,
			rate,
			per_second_rate,
			cost_type,
			updated_at
		FROM %s
		WHERE ($1 = '' OR provider_uuid::text = $1)
		ORDER BY priority ASC, price_list_uuid ASC, catalog_item_uuid ASC
	`, p.tbl("v1_effective_catalog_rates"))

	rows, err := p.pool.Query(ctx, q, p.providerUUID)
	if err != nil {
		return nil, fmt.Errorf("query %s.v1_effective_catalog_rates: %w", p.kokuSchema, err)
	}
	defer rows.Close()

	var results []EffectiveCatalogRate
	for rows.Next() {
		var r EffectiveCatalogRate
		if err := rows.Scan(
			&r.ProviderUUID, &r.CostModelUUID, &r.PriceListUUID, &r.Priority,
			&r.EffectiveStartDate, &r.EffectiveEndDate, &r.Currency,
			&r.CatalogUUID, &r.CatalogName, &r.CatalogItemUUID,
			&r.ExternalSKU, &r.ExternalID, &r.OSACTenantID,
			&r.ItemName, &r.ObjectType, &r.ExternalType,
			&r.RateUUID, &r.Measurement, &r.Rate, &r.PerSecondRate,
			&r.CostType, &r.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan effective catalog rate: %w", err)
		}
		results = append(results, r)
	}
	return results, rows.Err()
}

func (p *CatalogRateProvider) queryPriceListWindows(ctx context.Context) ([]PriceListWindow, error) {
	q := fmt.Sprintf(`
		SELECT DISTINCT
			cmm.provider_uuid::text,
			pl.uuid::text,
			plm.priority,
			pl.effective_start_date,
			pl.effective_end_date
		FROM %s cmm
		JOIN %s plm ON plm.cost_model_id = cmm.cost_model_id
		JOIN %s pl  ON pl.uuid = plm.price_list_id
		WHERE ($1 = '' OR cmm.provider_uuid::text = $1)
		ORDER BY plm.priority ASC, pl.uuid::text ASC
	`, p.tbl("cost_model_map"), p.tbl("price_list_cost_model_map"), p.tbl("price_list"))

	rows, err := p.pool.Query(ctx, q, p.providerUUID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var windows []PriceListWindow
	for rows.Next() {
		var w PriceListWindow
		if err := rows.Scan(&w.ProviderUUID, &w.PriceListUUID, &w.Priority, &w.EffectiveStartDate, &w.EffectiveEndDate); err != nil {
			return nil, err
		}
		windows = append(windows, w)
	}
	return windows, rows.Err()
}

func deriveWindowsFromRates(rates []EffectiveCatalogRate) []PriceListWindow {
	seen := make(map[string]PriceListWindow)
	for _, r := range rates {
		key := r.ProviderUUID + "|" + r.PriceListUUID
		if _, ok := seen[key]; !ok {
			seen[key] = PriceListWindow{
				ProviderUUID:       r.ProviderUUID,
				PriceListUUID:      r.PriceListUUID,
				Priority:           r.Priority,
				EffectiveStartDate: r.EffectiveStartDate,
				EffectiveEndDate:   r.EffectiveEndDate,
			}
		}
	}
	windows := make([]PriceListWindow, 0, len(seen))
	for _, w := range seen {
		windows = append(windows, w)
	}
	return windows
}

func buildCatalogRateSnapshot(windows []PriceListWindow, rates []EffectiveCatalogRate) *catalogRateSnapshot {
	if len(windows) == 0 && len(rates) > 0 {
		windows = deriveWindowsFromRates(rates)
	}
	sort.Slice(windows, func(i, j int) bool {
		if windows[i].Priority != windows[j].Priority {
			return windows[i].Priority < windows[j].Priority
		}
		return windows[i].PriceListUUID < windows[j].PriceListUUID
	})
	sort.Slice(rates, func(i, j int) bool {
		if rates[i].Priority != rates[j].Priority {
			return rates[i].Priority < rates[j].Priority
		}
		if rates[i].PriceListUUID != rates[j].PriceListUUID {
			return rates[i].PriceListUUID < rates[j].PriceListUUID
		}
		return rates[i].CatalogItemUUID < rates[j].CatalogItemUUID
	})

	byPL := make(map[string][]EffectiveCatalogRate)
	h := sha256.New()
	for _, w := range windows {
		fmt.Fprintf(h, "W|%s|%d|%s|%s\n",
			w.PriceListUUID, w.Priority,
			w.EffectiveStartDate.UTC().Format("2006-01-02"),
			w.EffectiveEndDate.UTC().Format("2006-01-02"))
	}
	for _, r := range rates {
		byPL[r.PriceListUUID] = append(byPL[r.PriceListUUID], r)
		fmt.Fprintf(h, "R|%s|%s|%s|%s|%s|%s|%s|%s|%s|%s\n",
			r.PriceListUUID, r.CatalogItemUUID, r.ExternalSKU, r.ExternalID,
			r.OSACTenantID, r.ObjectType, r.Measurement, r.Rate.String(),
			r.CostType, r.Currency)
	}

	return &catalogRateSnapshot{
		windows:     windows,
		rates:       rates,
		byPriceList: byPL,
		fingerprint: hex.EncodeToString(h.Sum(nil)),
	}
}

// Lookup resolves the effective catalog SKU rate for (usageTime, catalogKey,
// tenantID, objectType) per PRD-COST-8021 §3.3:
//  1. Find the single winning price list covering DATE(usageTime AT TIME ZONE 'UTC')
//     with minimum priority.
//  2. Inside that winning price list only, match (external_sku, osac_tenant_id)
//     -> (external_sku, global) -> (external_id, osac_tenant_id) -> (external_id, global).
//  3. Return nil if no price list covers usageDate or the SKU is unrated in the
//     winning price list (so caller falls back to classic rates).
func (p *CatalogRateProvider) Lookup(usageTime time.Time, catalogKey, tenantID, objectType string) *EffectiveCatalogRate {
	if p == nil || catalogKey == "" {
		return nil
	}
	p.mu.RLock()
	snap := p.snap
	p.mu.RUnlock()
	if snap == nil || len(snap.windows) == 0 {
		return nil
	}

	u := usageTime.UTC()
	usageDay := time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC)

	// Step 1: Single winning price list for usageDay (windows already sorted by priority ASC).
	var winningPL string
	for _, w := range snap.windows {
		start := dateOnlyUTC(w.EffectiveStartDate)
		end := dateOnlyUTC(w.EffectiveEndDate)
		if !usageDay.Before(start) && !usageDay.After(end) {
			winningPL = w.PriceListUUID
			break
		}
	}
	if winningPL == "" {
		return nil
	}

	candidates := snap.byPriceList[winningPL]
	if len(candidates) == 0 {
		return nil
	}

	// Step 2: Precedence match inside the winning price list.
	var matchSKUGlobal, matchIDTenant, matchIDGlobal *EffectiveCatalogRate
	for i := range candidates {
		c := &candidates[i]
		if objectType != "" && !strings.EqualFold(c.ObjectType, objectType) {
			continue
		}
		if c.ExternalSKU == catalogKey {
			if tenantID != "" && c.OSACTenantID == tenantID {
				return c
			}
			if c.OSACTenantID == "" && matchSKUGlobal == nil {
				matchSKUGlobal = c
			}
		}
		if c.ExternalID != "" && c.ExternalID == catalogKey {
			if tenantID != "" && c.OSACTenantID == tenantID && matchIDTenant == nil {
				matchIDTenant = c
			}
			if c.OSACTenantID == "" && matchIDGlobal == nil {
				matchIDGlobal = c
			}
		}
	}
	if matchSKUGlobal != nil {
		return matchSKUGlobal
	}
	if matchIDTenant != nil {
		return matchIDTenant
	}
	return matchIDGlobal
}

func dateOnlyUTC(t time.Time) time.Time {
	u := t.UTC()
	return time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC)
}

// RunListener maintains a PostgreSQL LISTEN koku_catalog_rates_changed loop
// with a safety poll fallback, calling onChanged whenever effective rates change.
func (p *CatalogRateProvider) RunListener(ctx context.Context, onChanged func(ctx context.Context)) error {
	if p.pool == nil || p.kokuSchema == "" {
		return nil
	}
	if _, err := p.Reload(ctx); err != nil && p.logger != nil {
		p.logger.Warn("initial effective catalog rate reload failed (will retry)", "error", err)
	}

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := p.listenSession(ctx, onChanged); err != nil && ctx.Err() == nil && p.logger != nil {
			p.logger.Warn("catalog rate LISTEN session interrupted, reconnecting", "error", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(3 * time.Second):
		}
	}
}

func (p *CatalogRateProvider) listenSession(ctx context.Context, onChanged func(ctx context.Context)) error {
	conn, err := p.pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("acquire listen conn: %w", err)
	}
	defer conn.Release()

	if _, err := conn.Exec(ctx, "LISTEN "+CatalogRatesNotifyChannel); err != nil {
		return fmt.Errorf("LISTEN %s: %w", CatalogRatesNotifyChannel, err)
	}

	for {
		waitCtx, cancel := context.WithTimeout(ctx, p.pollInterval)
		notif, err := conn.Conn().WaitForNotification(waitCtx)
		cancel()

		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil && waitCtx.Err() == nil {
			return err
		}

		// Either a notification arrived or the safety poll interval elapsed.
		if notif != nil && notif.Payload != "" && notif.Payload != p.kokuSchema {
			continue
		}
		changed, reloadErr := p.Reload(ctx)
		if reloadErr != nil {
			if p.logger != nil {
				p.logger.Warn("effective catalog rate reload failed", "error", reloadErr)
			}
			continue
		}
		if changed && onChanged != nil {
			onChanged(ctx)
		}
	}
}
