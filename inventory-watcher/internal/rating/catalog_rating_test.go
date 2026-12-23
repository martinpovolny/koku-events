package rating

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/shopspring/decimal"

	"github.com/osac-project/cost-event-consumer/internal/inventory"
)

func TestCatalogRateLookup_WinningPriceListAndPrecedence(t *testing.T) {
	pl1 := uuid.NewString()
	pl2 := uuid.NewString()
	skuGlobalUUID := uuid.NewString()
	skuTenantUUID := uuid.NewString()
	pl2OnlyUUID := uuid.NewString()

	decStart := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	decEnd := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	novStart := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	novEnd := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)

	provider := NewStaticCatalogRateProvider(
		[]PriceListWindow{
			{PriceListUUID: pl1, Priority: 1, EffectiveStartDate: decStart, EffectiveEndDate: decEnd},
			{PriceListUUID: pl2, Priority: 2, EffectiveStartDate: decStart, EffectiveEndDate: decEnd},
			{PriceListUUID: pl2, Priority: 1, EffectiveStartDate: novStart, EffectiveEndDate: novEnd},
		},
		[]EffectiveCatalogRate{
			{
				PriceListUUID: pl1, Priority: 1, EffectiveStartDate: decStart, EffectiveEndDate: decEnd,
				CatalogItemUUID: skuGlobalUUID, ExternalSKU: "vm-gold", ExternalID: "osac-id-gold",
				ObjectType: "VM", Measurement: "hour", Rate: decimal.RequireFromString("0.72"),
				Currency: "USD", CostType: "Infrastructure",
			},
			{
				PriceListUUID: pl1, Priority: 1, EffectiveStartDate: decStart, EffectiveEndDate: decEnd,
				CatalogItemUUID: skuTenantUUID, ExternalSKU: "vm-gold", ExternalID: "osac-id-gold-acme",
				OSACTenantID: "acme", ObjectType: "VM", Measurement: "hour", Rate: decimal.RequireFromString("0.36"),
				Currency: "USD", CostType: "Infrastructure",
			},
			{
				PriceListUUID: pl2, Priority: 2, EffectiveStartDate: decStart, EffectiveEndDate: decEnd,
				CatalogItemUUID: pl2OnlyUUID, ExternalSKU: "vm-silver",
				ObjectType: "VM", Measurement: "hour", Rate: decimal.RequireFromString("0.18"),
				Currency: "USD", CostType: "Infrastructure",
			},
		},
	)

	decDay := time.Date(2026, 12, 15, 14, 30, 0, 0, time.UTC)

	// Tenant-scoped SKU wins over global SKU in the winning price list.
	got := provider.Lookup(decDay, "vm-gold", "acme", "VM")
	if got == nil || got.CatalogItemUUID != skuTenantUUID {
		t.Fatalf("expected tenant rate %s, got %+v", skuTenantUUID, got)
	}

	// Other tenant gets global SKU (also reachable via immutable external_id fallback).
	got = provider.Lookup(decDay, "osac-id-gold", "globex", "VM")
	if got == nil || got.CatalogItemUUID != skuGlobalUUID {
		t.Fatalf("expected global external_id fallback %s, got %+v", skuGlobalUUID, got)
	}

	// Winning PriceList rule (§3.3): pl1 wins Dec at priority 1; vm-silver is NOT
	// in pl1, so it MUST NOT fall through to pl2 (returns nil -> classic fallback).
	if leaked := provider.Lookup(decDay, "vm-silver", "acme", "VM"); leaked != nil {
		t.Fatalf("expected nil (no fallthrough to priority-2 price list), got %+v", leaked)
	}

	// In November, pl2 IS the winning price list so vm-silver matches!
	novDay := time.Date(2026, 11, 20, 8, 0, 0, 0, time.UTC)
	got = provider.Lookup(novDay, "vm-silver", "acme", "VM")
	if got == nil || got.CatalogItemUUID != pl2OnlyUUID {
		t.Fatalf("expected Nov pl2 rate %s, got %+v", pl2OnlyUUID, got)
	}
}

func newIsolatedRatingStore(t *testing.T, ctx context.Context) *inventory.Store {
	t.Helper()
	baseURL := os.Getenv("TEST_DB_URL")
	if baseURL == "" {
		baseURL = "postgres://user:pass@localhost:5434/costdb_test"
	}
	schema := fmt.Sprintf("rating_cat_%d", time.Now().UnixNano())
	ident := pgx.Identifier{schema}.Sanitize()
	if _, err := testStore.Pool().Exec(ctx, "CREATE SCHEMA "+ident); err != nil {
		t.Fatalf("create isolated rating schema %s: %v", schema, err)
	}
	t.Cleanup(func() {
		_, _ = testStore.Pool().Exec(context.Background(), "DROP SCHEMA IF EXISTS "+ident+" CASCADE")
	})

	parsed, err := url.Parse(baseURL)
	if err != nil {
		t.Fatalf("parse TEST_DB_URL: %v", err)
	}
	q := parsed.Query()
	q.Set("search_path", schema+",public")
	parsed.RawQuery = q.Encode()

	pool, err := pgxpool.New(ctx, parsed.String())
	if err != nil {
		t.Fatalf("connect isolated rating pool: %v", err)
	}
	t.Cleanup(pool.Close)

	st := inventory.NewStore(pool, testLogger)
	if err := st.RunMigrations(ctx); err != nil {
		t.Fatalf("RunMigrations(%s): %v", schema, err)
	}
	return st
}

func TestSweep_UsageDateAwareCatalogHourlyMonthlyAndRerateCurrentMonth(t *testing.T) {
	ctx := context.Background()
	isoStore := newIsolatedRatingStore(t, ctx)

	ts := time.Now().UnixNano()
	tenantID := fmt.Sprintf("cat-tenant-%d", ts)
	vmHourlySKU := fmt.Sprintf("sku-vm-hr-%d", ts)
	bmMonthlySKU := fmt.Sprintf("sku-bm-mo-%d", ts)
	vmHourlyUUID := uuid.NewString()
	bmMonthlyUUID := uuid.NewString()

	now := time.Now().UTC()
	curMonthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	prevMonthStart := curMonthStart.AddDate(0, -1, 0)
	prevMonthEnd := curMonthStart.AddDate(0, 0, -1)
	curMonthEnd := curMonthStart.AddDate(0, 1, -1)

	prevDay := prevMonthStart.AddDate(0, 0, 10).Add(10 * time.Hour)
	curDay1 := curMonthStart.Add(10 * time.Hour)
	curDay2 := curMonthStart.Add(11 * time.Hour)

	plPrev := uuid.NewString()
	plCur := uuid.NewString()

	perSecPrev := decimal.RequireFromString("0.0001") // $0.36/hr
	perSecCurV1 := decimal.RequireFromString("0.0002") // $0.72/hr
	perSecCurV2 := decimal.RequireFromString("0.0003") // $1.08/hr

	catProviderV1 := NewStaticCatalogRateProvider(
		[]PriceListWindow{
			{PriceListUUID: plPrev, Priority: 1, EffectiveStartDate: prevMonthStart, EffectiveEndDate: prevMonthEnd},
			{PriceListUUID: plCur, Priority: 1, EffectiveStartDate: curMonthStart, EffectiveEndDate: curMonthEnd},
		},
		[]EffectiveCatalogRate{
			{
				PriceListUUID: plPrev, Priority: 1, EffectiveStartDate: prevMonthStart, EffectiveEndDate: prevMonthEnd,
				CatalogItemUUID: vmHourlyUUID, ExternalSKU: vmHourlySKU, ObjectType: "VM",
				Measurement: "hour", Rate: decimal.RequireFromString("0.36"), PerSecondRate: &perSecPrev,
				Currency: "USD", CostType: "Infrastructure", RateUUID: uuid.NewString(),
			},
			{
				PriceListUUID: plCur, Priority: 1, EffectiveStartDate: curMonthStart, EffectiveEndDate: curMonthEnd,
				CatalogItemUUID: vmHourlyUUID, ExternalSKU: vmHourlySKU, ObjectType: "VM",
				Measurement: "hour", Rate: decimal.RequireFromString("0.72"), PerSecondRate: &perSecCurV1,
				Currency: "USD", CostType: "Infrastructure", RateUUID: uuid.NewString(),
			},
			{
				PriceListUUID: plCur, Priority: 1, EffectiveStartDate: curMonthStart, EffectiveEndDate: curMonthEnd,
				CatalogItemUUID: bmMonthlyUUID, ExternalSKU: bmMonthlySKU, ObjectType: "node",
				Measurement: "month", Rate: decimal.RequireFromString("500.00"),
				Currency: "USD", CostType: "Supplementary", RateUUID: uuid.NewString(),
			},
		},
	)

	// Create an active prepaid wallet ($1000 balance) for tenantID to test rate_adjustment delta.
	walletID := fmt.Sprintf("wallet-%d", ts)
	if err := isoStore.CreateWallet(ctx, inventory.WalletRecord{
		ID:               walletID,
		TenantID:         tenantID,
		Currency:         "USD",
		Balance:          decimal.RequireFromString("1000"),
		BalanceFloor:     decimal.Zero,
		ReferenceBalance: decimal.RequireFromString("1000"),
		LifecycleState:   "active",
	}); err != nil {
		t.Fatalf("CreateWallet: %v", err)
	}

	// Insert:
	//  - 1 prior-month VM heartbeat (3600s -> $0.36 via prevMonth PriceList, F5 check!)
	//  - 1 current-month VM heartbeat (3600s -> $0.72 via curMonth PriceList)
	//  - 2 current-month bare-metal allocation heartbeats for same host (+3600s -> +$500, +3600s -> $0)
	//  - 1 current-month bare-metal negative correction (-7200s -> -$500 refund!) on second host after +3600s
	entries := []inventory.MeteringEntry{
		{
			ResourceType: "compute_instance", ResourceID: "vm-prev", TenantID: tenantID,
			CatalogItem: vmHourlySKU, MeterName: "compute", Value: 3600, Unit: "seconds",
			PeriodStart: prevDay, PeriodEnd: prevDay.Add(time.Hour),
		},
		{
			ResourceType: "compute_instance", ResourceID: "vm-cur", TenantID: tenantID,
			CatalogItem: vmHourlySKU, MeterName: "compute", Value: 3600, Unit: "seconds",
			PeriodStart: curDay1, PeriodEnd: curDay1.Add(time.Hour),
		},
		{
			ResourceType: "bare_metal_instance", ResourceID: "bm-1", TenantID: tenantID,
			CatalogItem: bmMonthlySKU, MeterName: "allocation", Value: 3600, Unit: "seconds",
			PeriodStart: curDay1, PeriodEnd: curDay1.Add(time.Hour),
		},
		{
			ResourceType: "bare_metal_instance", ResourceID: "bm-1", TenantID: tenantID,
			CatalogItem: bmMonthlySKU, MeterName: "allocation", Value: 3600, Unit: "seconds",
			PeriodStart: curDay2, PeriodEnd: curDay2.Add(time.Hour),
		},
		{
			ResourceType: "bare_metal_instance", ResourceID: "bm-refund", TenantID: tenantID,
			CatalogItem: bmMonthlySKU, MeterName: "allocation", Value: 3600, Unit: "seconds",
			PeriodStart: curDay1, PeriodEnd: curDay1.Add(time.Hour),
		},
		{
			ResourceType: "bare_metal_instance", ResourceID: "bm-refund", TenantID: tenantID,
			CatalogItem: bmMonthlySKU, MeterName: "allocation", Value: -3600, Unit: "seconds",
			PeriodStart: curDay2, PeriodEnd: curDay2.Add(time.Hour),
		},
	}
	if err := isoStore.InsertMeteringEntryBatch(ctx, entries); err != nil {
		t.Fatalf("InsertMeteringEntryBatch: %v", err)
	}

	rater := New(isoStore, time.Minute, 100, testLogger)
	rater.SetCatalogRateProvider(catProviderV1)
	rater.SweepOnce(ctx)

	// Verify closed month got $0.36 (NOT current month's $0.72) -> F5 verified!
	var prevCost decimal.Decimal
	if err := isoStore.Pool().QueryRow(ctx, `
		SELECT COALESCE(SUM(cost_amount), 0) FROM cost_entries
		WHERE tenant_id = $1 AND period_start < $2
	`, tenantID, curMonthStart).Scan(&prevCost); err != nil {
		t.Fatal(err)
	}
	if !prevCost.Equal(decimal.RequireFromString("0.36")) {
		t.Fatalf("F5 prior-month cost = %s, want 0.36", prevCost)
	}

	// Verify current month total = $0.72 (vm-cur) + $500 (bm-1 once!) + $0 (bm-refund +500-500) = $500.72.
	curTotals, err := isoStore.CurrentMonthCostTotalsByTenant(ctx, curMonthStart)
	if err != nil {
		t.Fatal(err)
	}
	if !curTotals[tenantID].Equal(decimal.RequireFromString("500.72")) {
		t.Fatalf("current-month cost = %s, want 500.72", curTotals[tenantID])
	}

	// Verify rollup export carries catalog_item_uuid, billing_mode, and Supplementary cost_type.
	rollups, err := isoStore.QueryExportDailyRollups(ctx, []string{curDay1.Format("2006-01-02")}, tenantID, true)
	if err != nil {
		t.Fatalf("QueryExportDailyRollups: %v", err)
	}
	foundBM := false
	for _, r := range rollups {
		if r.ResourceID != nil && *r.ResourceID == "bm-1" {
			foundBM = true
			if r.CatalogItemUUID == nil || *r.CatalogItemUUID != bmMonthlyUUID {
				t.Fatalf("expected catalog_item_uuid=%s on bm-1 rollup, got %v", bmMonthlyUUID, r.CatalogItemUUID)
			}
			if r.BillingMode == nil || *r.BillingMode != "monthly_presence" {
				t.Fatalf("expected billing_mode=monthly_presence, got %v", r.BillingMode)
			}
			if r.CostType != "Supplementary" {
				t.Fatalf("expected cost_type=Supplementary, got %q", r.CostType)
			}
		}
	}
	if !foundBM {
		t.Fatalf("expected bm-1 in daily rollups, got %+v", rollups)
	}

	walletBefore, err := isoStore.GetWallet(ctx, walletID)
	if err != nil {
		t.Fatal(err)
	}
	appliedBefore, err := isoStore.CurrentMonthWalletAppliedByTenant(ctx, curMonthStart)
	if err != nil {
		t.Fatal(err)
	}

	// Now update current-month VM hourly rate from $0.72/hr -> $1.08/hr (+$0.36)
	// and monthly BM rate from $500 -> $600 (+$100), then run RerateCurrentMonth!
	catProviderV2 := NewStaticCatalogRateProvider(
		[]PriceListWindow{
			{PriceListUUID: plPrev, Priority: 1, EffectiveStartDate: prevMonthStart, EffectiveEndDate: prevMonthEnd},
			{PriceListUUID: plCur, Priority: 1, EffectiveStartDate: curMonthStart, EffectiveEndDate: curMonthEnd},
		},
		[]EffectiveCatalogRate{
			{
				PriceListUUID: plPrev, Priority: 1, EffectiveStartDate: prevMonthStart, EffectiveEndDate: prevMonthEnd,
				CatalogItemUUID: vmHourlyUUID, ExternalSKU: vmHourlySKU, ObjectType: "VM",
				Measurement: "hour", Rate: decimal.RequireFromString("0.36"), PerSecondRate: &perSecPrev,
				Currency: "USD", CostType: "Infrastructure", RateUUID: uuid.NewString(),
			},
			{
				PriceListUUID: plCur, Priority: 1, EffectiveStartDate: curMonthStart, EffectiveEndDate: curMonthEnd,
				CatalogItemUUID: vmHourlyUUID, ExternalSKU: vmHourlySKU, ObjectType: "VM",
				Measurement: "hour", Rate: decimal.RequireFromString("1.08"), PerSecondRate: &perSecCurV2,
				Currency: "USD", CostType: "Infrastructure", RateUUID: uuid.NewString(),
			},
			{
				PriceListUUID: plCur, Priority: 1, EffectiveStartDate: curMonthStart, EffectiveEndDate: curMonthEnd,
				CatalogItemUUID: bmMonthlyUUID, ExternalSKU: bmMonthlySKU, ObjectType: "node",
				Measurement: "month", Rate: decimal.RequireFromString("600.00"),
				Currency: "USD", CostType: "Supplementary", RateUUID: uuid.NewString(),
			},
		},
	)
	rater.SetCatalogRateProvider(catProviderV2)
	if err := rater.RerateCurrentMonth(ctx); err != nil {
		t.Fatalf("RerateCurrentMonth: %v", err)
	}

	// Closed month must STILL be untouched ($0.36)!
	if err := isoStore.Pool().QueryRow(ctx, `
		SELECT COALESCE(SUM(cost_amount), 0) FROM cost_entries
		WHERE tenant_id = $1 AND period_start < $2
	`, tenantID, curMonthStart).Scan(&prevCost); err != nil {
		t.Fatal(err)
	}
	if !prevCost.Equal(decimal.RequireFromString("0.36")) {
		t.Fatalf("closed month was modified by RerateCurrentMonth: got %s, want 0.36", prevCost)
	}

	// New current-month total = $1.08 (vm-cur) + $600 (bm-1) + $0 (bm-refund) = $601.08.
	curTotalsV2, err := isoStore.CurrentMonthCostTotalsByTenant(ctx, curMonthStart)
	if err != nil {
		t.Fatal(err)
	}
	wantV2 := decimal.RequireFromString("601.08")
	if !curTotalsV2[tenantID].Equal(wantV2) {
		t.Fatalf("post-rerate current-month cost = %s, want %s", curTotalsV2[tenantID], wantV2)
	}

	// Wallet must reflect EXACTLY the net delta (newTotal - oldApplied) with a rate_adjustment ledger row!
	walletAfter, err := isoStore.GetWallet(ctx, walletID)
	if err != nil {
		t.Fatal(err)
	}
	expectedDelta := wantV2.Sub(appliedBefore[tenantID])
	expectedBalance := walletBefore.Balance.Sub(expectedDelta)
	if !walletAfter.Balance.Equal(expectedBalance) {
		t.Fatalf("wallet balance after rerate = %s, want %s (before=%s delta=%s)",
			walletAfter.Balance, expectedBalance, walletBefore.Balance, expectedDelta)
	}

	// Subsequent SweepOnce must NOT double-deduct wallet!
	rater.SweepOnce(ctx)
	walletAfterSweep, err := isoStore.GetWallet(ctx, walletID)
	if err != nil {
		t.Fatal(err)
	}
	if !walletAfterSweep.Balance.Equal(expectedBalance) {
		t.Fatalf("wallet double-deducted after sweep: got %s, want %s", walletAfterSweep.Balance, expectedBalance)
	}

	var adjCount int
	if err := isoStore.Pool().QueryRow(ctx, `
		SELECT count(*) FROM wallet_ledger_entries
		WHERE wallet_id = $1 AND entry_type = 'rate_adjustment'
	`, walletID).Scan(&adjCount); err != nil {
		t.Fatal(err)
	}
	if adjCount != 1 {
		t.Fatalf("expected 1 rate_adjustment ledger entry, got %d", adjCount)
	}
}
