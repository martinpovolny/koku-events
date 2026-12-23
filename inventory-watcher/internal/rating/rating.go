package rating

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/shopspring/decimal"

	"github.com/osac-project/cost-event-consumer/internal/billing"
	"github.com/osac-project/cost-event-consumer/internal/inventory"
	"github.com/osac-project/cost-event-consumer/internal/metrics"
	"github.com/osac-project/cost-event-consumer/internal/ruleengine"
)

// Rater periodically processes unrated metering entries, looks up applicable
// rates, and produces cost entries.
type Rater struct {
	store        *inventory.Store
	interval     time.Duration
	batch        int
	logger       *slog.Logger
	rules        *ruleengine.Engine
	catalogRates *CatalogRateProvider
	mu           sync.Mutex
}

func (r *Rater) SetRuleEngine(engine *ruleengine.Engine) {
	r.rules = engine
}

// SetCatalogRateProvider attaches a Koku v1_effective_catalog_rates provider
// so catalog-SKU metering entries are rated using Koku Price Lists (PRD-COST-8021).
func (r *Rater) SetCatalogRateProvider(p *CatalogRateProvider) {
	r.catalogRates = p
}

func New(store *inventory.Store, interval time.Duration, batchSize int, logger *slog.Logger) *Rater {
	if batchSize <= 0 {
		batchSize = 2000
	}
	return &Rater{store: store, interval: interval, batch: batchSize, logger: logger}
}

func (r *Rater) Run(ctx context.Context) error {
	ticker := time.NewTicker(r.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			r.sweep(ctx)
		}
	}
}

// SweepOnce runs a single rating sweep synchronously (useful for tests and on-demand rating).
func (r *Rater) SweepOnce(ctx context.Context) {
	r.sweep(ctx)
}

// RerateCurrentMonth recalculates only the current UTC month (period_start >=
// 1st of current UTC month) after catalog or price-list rate changes, preserving
// all closed months verbatim and posting a net rate_adjustment wallet delta (R8 / F5).
func (r *Rater) RerateCurrentMonth(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	now := time.Now().UTC()
	monthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)

	oldApplied, err := r.store.CurrentMonthWalletAppliedByTenant(ctx, monthStart)
	if err != nil {
		return fmt.Errorf("snapshot prior wallet_applied: %w", err)
	}

	resetCount, err := r.store.ResetCurrentMonthRating(ctx, monthStart)
	if err != nil {
		return fmt.Errorf("reset current month rating: %w", err)
	}

	// Re-rate all current-month entries (including previously unrated ones) without
	// triggering DeductWallets, which would double-deduct already-applied balances.
	r.sweepLocked(ctx, false)

	newTotals, err := r.store.CurrentMonthCostTotalsByTenant(ctx, monthStart)
	if err != nil {
		return fmt.Errorf("query post-rerate totals: %w", err)
	}

	tenants := make(map[string]struct{}, len(oldApplied)+len(newTotals))
	for t := range oldApplied {
		tenants[t] = struct{}{}
	}
	for t := range newTotals {
		tenants[t] = struct{}{}
	}

	adjusted := 0
	for tenantID := range tenants {
		wallet, wErr := r.store.GetWalletForTenant(ctx, tenantID)
		if wErr != nil || wallet == nil || wallet.LifecycleState != "active" {
			continue
		}
		delta := newTotals[tenantID].Sub(oldApplied[tenantID])
		if !delta.IsZero() {
			if _, adjErr := r.store.RecordWalletRateAdjustment(
				ctx, wallet.ID, delta, "current-month catalog rate recalculation",
			); adjErr != nil {
				r.logger.Error("wallet rate adjustment failed",
					"tenant", tenantID, "wallet", wallet.ID, "delta", delta, "error", adjErr)
				continue
			}
			adjusted++
		}
		if markErr := r.store.MarkCurrentMonthCostEntriesWalletApplied(ctx, tenantID, monthStart); markErr != nil {
			r.logger.Error("mark wallet_applied after rerate failed", "tenant", tenantID, "error", markErr)
		}
	}

	r.logger.Info("current-month re-rating complete",
		"month_start", monthStart.Format("2006-01-02"),
		"entries_reset", resetCount,
		"wallets_adjusted", adjusted)
	return nil
}

func (r *Rater) sweep(ctx context.Context) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sweepLocked(ctx, true)
}

func (r *Rater) sweepLocked(ctx context.Context, runWalletDeductions bool) {
	start := time.Now()
	totalRated, totalSkipped := 0, 0

	// Fetch all classic rate rows once per sweep and resolve per entry using
	// me.PeriodStart (UTC) so backdated entries match their usage-date validity
	// window rather than wall-clock time.Now() (F5).
	allRates, err := r.store.AllRates(ctx)
	if err != nil {
		r.logger.Error("failed to fetch rates", "error", err)
		metrics.RatingSweepErrors.Inc()
		return
	}

	if r.rules != nil {
		if reloaded, err := r.rules.ReloadIfChanged(ctx); err != nil {
			r.logger.Warn("rule engine reload check failed", "error", err)
		} else if reloaded {
			r.logger.Info("pricing rules reloaded from database")
		}
	}

	for {
		if ctx.Err() != nil {
			return
		}

		entries, err := r.store.UnratedMeteringEntries(ctx, r.batch)
		if err != nil {
			r.logger.Error("failed to fetch unrated entries", "error", err)
			metrics.RatingSweepErrors.Inc()
			break
		}
		if len(entries) == 0 {
			break // queue empty
		}

		type accumKey struct{ tenant, meter, period string }
		priorUsageCache := make(map[accumKey]float64)
		skippedMeters := make(map[string]bool)

		var costEntries []inventory.CostEntry
		var ratedIDs []int64

		for _, me := range entries {
			lookupAt := me.PeriodStart.UTC()
			if lookupAt.IsZero() {
				lookupAt = time.Now().UTC()
			}

			// 1. Catalog SKU rate lookup (PRD-COST-8021) takes precedence for eligible
			//    resource+meter pairs when a winning Price List rates the SKU.
			if r.catalogRates != nil && me.CatalogItem != "" {
				if objType, eligible := catalogObjectTypeForEntry(me.ResourceType, me.MeterName); eligible {
					if catRate := r.catalogRates.Lookup(lookupAt, me.CatalogItem, me.TenantID, objType); catRate != nil {
						ce, ok := r.rateWithCatalogSKU(ctx, me, catRate)
						if ok {
							costEntries = append(costEntries, ce)
							ratedIDs = append(ratedIDs, me.ID)
							metrics.CostEntriesCreated.WithLabelValues(me.ResourceType, catRate.CostType).Inc()
							continue
						}
					}
				}
			}

			// 2. Classic rate lookup effective at me.PeriodStart (F5 fix).
			rate := matchRateAt(allRates, me.TenantID, me.CatalogItem, me.InstanceType, me.ResourceType, me.MeterName, lookupAt)
			if rate == nil {
				totalSkipped++
				ratedIDs = append(ratedIDs, me.ID)
				key := me.ResourceType + "/" + me.MeterName
				if !skippedMeters[key] {
					r.logger.Warn("no rate found for meter", "resource_type", me.ResourceType, "meter_name", me.MeterName)
					skippedMeters[key] = true
				}
				metrics.MeteringEntriesSkippedNoRate.WithLabelValues(me.ResourceType, me.MeterName).Inc()
				continue
			}

			if rate.RuleName != "" {
				if ce, ok := r.evalRuleRate(ctx, me, *rate); ok {
					costEntries = append(costEntries, ce)
					ratedIDs = append(ratedIDs, me.ID)
					metrics.CostEntriesCreated.WithLabelValues(me.ResourceType, "RuleEngine").Inc()
					continue
				}
			}

			var cost decimal.Decimal
			if len(rate.Tiers) > 0 && rate.TierMode == "cumulative" {
				period := rate.TierPeriod
				if period == "" {
					period = "monthly"
				}
				periodStart, periodEnd, err := billing.ResolvePeriod(period, me.PeriodEnd)
				if err != nil {
					r.logger.Warn("invalid tier_period", "period", period, "error", err)
					cost = ApplyRate(me.Value, *rate)
				} else {
					ak := accumKey{me.TenantID, me.MeterName, billing.PeriodLabel(period, me.PeriodEnd)}
					prior, cached := priorUsageCache[ak]
					if !cached {
						prior, _ = r.store.MeteringSumBefore(ctx, me.TenantID, me.MeterName, periodStart, periodEnd, me.ID)
						priorUsageCache[ak] = prior
					}
					cost = ApplyRateCumulative(me.Value, prior, *rate)
					priorUsageCache[ak] = prior + me.Value
				}
			} else {
				cost = ApplyRate(me.Value, *rate)
			}

			costEntries = append(costEntries, inventory.CostEntry{
				MeteringEntryID: me.ID,
				RateID:          rate.ID,
				TenantID:        me.TenantID,
				ProjectID:       me.ProjectID,
				UserID:          me.UserID,
				ResourceType:    me.ResourceType,
				ResourceID:      me.ResourceID,
				MeterName:       me.MeterName,
				MeteredValue:    me.Value,
				CostAmount:      cost,
				Currency:        rate.Currency,
				PeriodStart:     me.PeriodStart,
				PeriodEnd:       me.PeriodEnd,
				CostType:        rate.CostType,
			})
			ratedIDs = append(ratedIDs, me.ID)
			metrics.CostEntriesCreated.WithLabelValues(me.ResourceType, rate.CostType).Inc()
		}

		if len(costEntries) > 0 {
			if err := r.store.InsertCostEntryBatch(ctx, costEntries); err != nil {
				r.logger.Error("failed to batch insert cost entries", "count", len(costEntries), "error", err)
				break
			}
		}
		if len(ratedIDs) > 0 {
			if err := r.store.MarkMeteringEntriesRated(ctx, ratedIDs); err != nil {
				r.logger.Error("failed to mark entries rated", "count", len(ratedIDs), "error", err)
			}
		}

		totalRated += len(costEntries)

		// If we got fewer than a full batch, queue is now empty.
		if len(entries) < r.batch {
			break
		}
	}

	elapsed := time.Since(start)
	r.logger.Info("rating sweep complete", "rated", totalRated, "skipped", totalSkipped, "duration", elapsed.Round(time.Millisecond))
	metrics.RatingSweepDuration.Observe(elapsed.Seconds())

	// Housekeeping only when queue is clear — avoids adding latency mid-backlog.
	r.evaluateThresholds(ctx)
	if runWalletDeductions {
		r.DeductWallets(ctx)
	}
}

func catalogObjectTypeForEntry(resourceType, meterName string) (string, bool) {
	switch resourceType {
	case "compute_instance":
		if meterName == "compute" || meterName == "vm_uptime_seconds" {
			return "VM", true
		}
	case "bare_metal_instance", "bare_metal":
		// Per PRD-COST-8021 resolved decision: bare-metal node presence is driven by allocation > 0.
		if meterName == "allocation" {
			return "node", true
		}
	case "cluster_order", "cluster":
		if meterName == "control_plane" {
			return "cluster", true
		}
	}
	return "", false
}

func (r *Rater) rateWithCatalogSKU(ctx context.Context, me inventory.MeteringEntry, catRate *EffectiveCatalogRate) (inventory.CostEntry, bool) {
	qty := decimal.NewFromFloat(me.Value)
	var cost decimal.Decimal
	var billingMode string

	switch catRate.Measurement {
	case "hour":
		perSec := catRate.Rate.Div(decimal.NewFromInt(3600))
		if catRate.PerSecondRate != nil {
			perSec = *catRate.PerSecondRate
		}
		cost = qty.Mul(perSec)
		billingMode = "hourly"
	case "month":
		u := me.PeriodStart.UTC()
		monthStart := time.Date(u.Year(), u.Month(), 1, 0, 0, 0, 0, time.UTC)
		delta, err := r.store.ApplyMonthlyPresenceDelta(
			ctx,
			inventory.MonthlyPresenceKey{
				BillingMonth:    monthStart,
				TenantID:        me.TenantID,
				ResourceType:    me.ResourceType,
				ResourceID:      me.ResourceID,
				CatalogItemUUID: catRate.CatalogItemUUID,
			},
			qty,
			catRate.Rate,
			catRate.Currency,
			catRate.RateUUID,
		)
		if err != nil {
			r.logger.Error("monthly SKU presence update failed",
				"resource_id", me.ResourceID, "catalog_item_uuid", catRate.CatalogItemUUID, "error", err)
			return inventory.CostEntry{}, false
		}
		cost = delta
		billingMode = "monthly_presence"
	default:
		return inventory.CostEntry{}, false
	}

	costType := catRate.CostType
	if costType == "" {
		costType = "Infrastructure"
	}
	curr := catRate.Currency
	if curr == "" {
		curr = "USD"
	}

	return inventory.CostEntry{
		MeteringEntryID: me.ID,
		RateID:          0,
		TenantID:        me.TenantID,
		ProjectID:       me.ProjectID,
		UserID:          me.UserID,
		ResourceType:    me.ResourceType,
		ResourceID:      me.ResourceID,
		MeterName:       me.MeterName,
		MeteredValue:    me.Value,
		CostAmount:      cost,
		Currency:        curr,
		PeriodStart:     me.PeriodStart,
		PeriodEnd:       me.PeriodEnd,
		CatalogItemUUID: catRate.CatalogItemUUID,
		BillingMode:     billingMode,
		CatalogRateUUID: catRate.RateUUID,
		CostType:        costType,
	}, true
}

func matchRateAt(allRates []inventory.RateRecord, tenantID, catalogItem, instanceType, resourceType, meterName string, at time.Time) *inventory.RateRecord {
	active := make([]inventory.RateRecord, 0, 8)
	for _, r := range allRates {
		if r.ResourceType != resourceType || r.MeterName != meterName {
			continue
		}
		if r.EffectiveFrom.After(at) {
			continue
		}
		if r.EffectiveTo != nil && !r.EffectiveTo.After(at) {
			continue
		}
		active = append(active, r)
	}
	if len(active) == 0 {
		return nil
	}
	return matchRate(buildRateIndex(active), tenantID, catalogItem, instanceType, resourceType, meterName)
}

// evalRuleRate evaluates a specific GoRules decision model bound to a rate card.
func (r *Rater) evalRuleRate(ctx context.Context, me inventory.MeteringEntry, rate inventory.RateRecord) (inventory.CostEntry, bool) {
	if r.rules == nil || rate.RuleName == "" {
		return inventory.CostEntry{}, false
	}

	instanceType := me.InstanceType
	tenantTier := ""
	if me.ResourceType == "compute_instance" {
		inst, err := r.store.GetComputeInstance(ctx, me.ResourceID)
		if err == nil && inst != nil {
			if instanceType == "" {
				instanceType = inst.InstanceType
			}
			tenantTier = r.store.TenantTier(ctx, me.TenantID)
		}
	} else if me.TenantID != "" {
		tenantTier = r.store.TenantTier(ctx, me.TenantID)
	}

	output, err := r.rules.EvaluateRate(rate.RuleName, ruleengine.PricingInput{
		InstanceType: instanceType,
		CatalogItem:  me.CatalogItem,
		TenantTier:   tenantTier,
		TenantID:     me.TenantID,
		ResourceType: me.ResourceType,
		MeterName:    me.MeterName,
		Value:        me.Value,
	})
	if err != nil {
		r.logger.Warn("rule engine evaluation failed for rate card, falling back to static rate",
			"rule", rate.RuleName, "rate_id", rate.ID, "resource", me.ResourceID, "error", err)
		return inventory.CostEntry{}, false
	}

	r.logger.Debug("rule rate evaluated entry",
		"resource", me.ResourceID, "rule", rate.RuleName, "rate_id", rate.ID,
		"cost", output.CostAmount, "effective_rate", output.EffectiveRate)

	curr := output.Currency
	if curr == "" {
		curr = rate.Currency
	}
	if curr == "" {
		curr = "USD"
	}

	return inventory.CostEntry{
		MeteringEntryID: me.ID,
		RateID:          rate.ID,
		TenantID:        me.TenantID,
		ProjectID:       me.ProjectID,
		UserID:          me.UserID,
		ResourceType:    me.ResourceType,
		ResourceID:      me.ResourceID,
		MeterName:       me.MeterName,
		MeteredValue:    me.Value,
		CostAmount:      decimal.NewFromFloat(output.CostAmount),
		Currency:        curr,
		PeriodStart:     me.PeriodStart,
		PeriodEnd:       me.PeriodEnd,
	}, true
}

func (r *Rater) DeductWallets(ctx context.Context) {
	tenants, err := r.store.AllTenantsWithWallets(ctx)
	if err != nil || len(tenants) == 0 {
		return
	}

	deducted := 0
	for _, tenantID := range tenants {
		wallet, err := r.store.GetWalletForTenant(ctx, tenantID)
		if err != nil || wallet == nil || wallet.LifecycleState != "active" {
			continue
		}

		entries, err := r.store.UnappliedCostEntries(ctx, tenantID)
		if err != nil || len(entries) == 0 {
			continue
		}

		for _, ce := range entries {
			remaining := ce.CostAmount.Sub(ce.WalletApplied)
			if remaining.IsZero() || remaining.IsNegative() {
				continue
			}

			available := wallet.Balance.Sub(wallet.BalanceFloor)
			if available.IsZero() || available.IsNegative() {
				r.logger.Info("wallet depleted", "tenant", tenantID, "wallet", wallet.ID)
				break
			}

			debit := remaining
			if debit.GreaterThan(available) {
				debit = available
			}

			if _, err := r.store.DeductFromWallet(ctx, wallet.ID, ce.ID, debit); err != nil {
				r.logger.Error("wallet deduction failed", "wallet", wallet.ID, "cost_entry", ce.ID, "error", err)
				continue
			}

			// Refresh wallet balance after deduction
			wallet, _ = r.store.GetWallet(ctx, wallet.ID)
			deducted++
		}
	}

	if deducted > 0 {
		r.logger.Info("wallet deductions complete", "entries_applied", deducted)
	}
}

type rateKey struct {
	tenant       string
	catalogItem  string
	instanceType string
	resourceType string
	meterName    string
}

func buildRateIndex(rates []inventory.RateRecord) map[rateKey]*inventory.RateRecord {
	idx := make(map[rateKey]*inventory.RateRecord, len(rates))
	for i := range rates {
		r := &rates[i]
		tenant := ""
		if r.TenantID != nil {
			tenant = *r.TenantID
		}
		key := rateKey{tenant: tenant, catalogItem: r.CatalogItem, instanceType: r.InstanceType, resourceType: r.ResourceType, meterName: r.MeterName}
		if _, exists := idx[key]; !exists {
			idx[key] = r
		}
	}
	return idx
}

// matchRate looks up a rate with catalog-specific pricing taking precedence
// over machine-type pricing, followed by tenant and global defaults. The
// legacy instance_type=CATALOG-SKU representation is checked after the new
// catalog_item dimension so existing rate definitions remain usable.
func matchRate(idx map[rateKey]*inventory.RateRecord, tenantID, catalogItem, instanceType, resourceType, meterName string) *inventory.RateRecord {
	base := rateKey{resourceType: resourceType, meterName: meterName}
	candidates := []rateKey{
		{tenant: tenantID, catalogItem: catalogItem, instanceType: instanceType, resourceType: resourceType, meterName: meterName},
		{catalogItem: catalogItem, instanceType: instanceType, resourceType: resourceType, meterName: meterName},
		{tenant: tenantID, catalogItem: catalogItem, resourceType: resourceType, meterName: meterName},
		{catalogItem: catalogItem, resourceType: resourceType, meterName: meterName},
		{tenant: tenantID, instanceType: instanceType, resourceType: resourceType, meterName: meterName},
		{instanceType: instanceType, resourceType: resourceType, meterName: meterName},
		// Before catalog_item existed, catalog SKUs were stored in instance_type.
		{tenant: tenantID, instanceType: catalogItem, resourceType: resourceType, meterName: meterName},
		{instanceType: catalogItem, resourceType: resourceType, meterName: meterName},
		{tenant: tenantID, resourceType: resourceType, meterName: meterName},
		base,
	}
	for _, candidate := range candidates {
		if r, ok := idx[candidate]; ok {
			return r
		}
	}
	return nil
}

var ThresholdLevels = []float64{50, 70, 90, 100}

func (r *Rater) evaluateThresholds(ctx context.Context) {
	now := time.Now().UTC()

	tenants, err := r.store.AllTenantsWithQuotas(ctx, now)
	if err != nil {
		r.logger.Error("failed to list tenants for threshold check", "error", err)
		return
	}

	fired := 0
	for _, tenantID := range tenants {
		quotas, err := r.store.QuotasForTenant(ctx, tenantID, now)
		if err != nil {
			continue
		}

		for _, q := range quotas {
			qPeriod := q.Period
			if qPeriod == "" {
				qPeriod = "monthly"
			}
			periodStart, periodEnd, err := billing.ResolvePeriod(qPeriod, now)
			if err != nil {
				r.logger.Warn("invalid quota period", "tenant", tenantID, "meter", q.MeterName, "period", qPeriod, "error", err)
				continue
			}
			period := billing.PeriodLabel(qPeriod, now)

			var consumed float64
			if isBudgetUnit(q.Unit) {
				if q.MeterName == "" || q.MeterName == "*" {
					consumed, err = r.store.TenantCostSum(ctx, tenantID, periodStart, periodEnd)
				} else {
					consumed, err = r.store.CostSum(ctx, tenantID, q.MeterName, periodStart, periodEnd)
				}
			} else {
				consumed, err = r.store.MeteringSum(ctx, tenantID, q.MeterName, periodStart, periodEnd)
			}
			if err != nil || consumed == 0 || q.LimitValue <= 0 {
				continue
			}

			pct := (consumed / q.LimitValue) * 100

			levels := ThresholdLevels
			if len(q.Thresholds) > 0 {
				levels = q.Thresholds
			}
			for _, threshold := range levels {
				if pct >= threshold {
					inserted, err := r.store.InsertAlert(ctx, inventory.AlertRecord{
						TenantID:     tenantID,
						MeterName:    q.MeterName,
						ThresholdPct: threshold,
						Consumed:     consumed,
						LimitValue:   q.LimitValue,
						Period:       period,
					})
					if err != nil {
						r.logger.Error("failed to insert alert", "tenant", tenantID, "meter", q.MeterName, "error", err)
					}
					if inserted {
						r.logger.Info("threshold alert fired",
							"tenant", tenantID, "meter", q.MeterName,
							"threshold", threshold, "consumed", consumed, "limit", q.LimitValue)
						metrics.AlertsFiredTotal.WithLabelValues(fmt.Sprintf("%.0f", threshold)).Inc()
						fired++
					}
				}
			}
		}
	}

	if fired > 0 {
		r.logger.Info("threshold evaluation complete", "new_alerts", fired)
	}
}

func isBudgetUnit(unit string) bool {
	switch unit {
	case "USD", "EUR", "GBP", "JPY", "CNY", "CHF", "CAD", "AUD":
		return true
	}
	return false
}

// ApplyRate computes cost for a metered value using flat or tiered pricing.
// Returns decimal.Decimal for billing-grade precision. Negative values
// (additive billing corrections) are priced symmetrically as negative cost.
func ApplyRate(value float64, rate inventory.RateRecord) decimal.Decimal {
	if len(rate.Tiers) > 0 {
		if value < 0 {
			return applyTieredRate(-value, rate.Tiers).Neg()
		}
		return applyTieredRate(value, rate.Tiers)
	}
	return decimal.NewFromFloat(value).Mul(rate.PricePerUnit)
}

func applyTieredRate(value float64, tiers []inventory.Tier) decimal.Decimal {
	cost := decimal.Zero
	remaining := value
	prev := 0.0

	for _, tier := range tiers {
		if remaining <= 0 {
			break
		}

		var tierSize float64
		if tier.UpTo != nil {
			tierSize = *tier.UpTo - prev
			prev = *tier.UpTo
		} else {
			tierSize = remaining
		}

		consumed := tierSize
		if consumed > remaining {
			consumed = remaining
		}

		cost = cost.Add(decimal.NewFromFloat(consumed).Mul(tier.PricePerUnit))
		remaining -= consumed
	}

	return cost
}

// ApplyRateCumulative computes cost for a metered value given prior
// cumulative usage in the billing period. The waterfall starts at
// priorUsage instead of 0 — only the marginal delta is priced.
func ApplyRateCumulative(value, priorUsage float64, rate inventory.RateRecord) decimal.Decimal {
	if len(rate.Tiers) == 0 {
		return decimal.NewFromFloat(value).Mul(rate.PricePerUnit)
	}
	return applyTieredRateCumulative(value, priorUsage, rate.Tiers)
}

func applyTieredRateCumulative(value, priorUsage float64, tiers []inventory.Tier) decimal.Decimal {
	totalUsage := priorUsage + value
	costTotal := applyTieredRate(totalUsage, tiers)
	costPrior := applyTieredRate(priorUsage, tiers)
	return costTotal.Sub(costPrior)
}

// SeedDefaultRates populates the rates table with sensible defaults if empty.
func SeedDefaultRates(ctx context.Context, store *inventory.Store, logger *slog.Logger) error {
	count, err := store.RateCount(ctx)
	if err != nil {
		return err
	}
	if count > 0 {
		logger.Info("rates already seeded", "count", count)
		return nil
	}

	freeTier1M := 1_000_000.0
	freeTier20GiBHours := 20.0 * 3600.0
	paidTier120GiBHours := 120.0 * 3600.0
	d := decimal.NewFromFloat
	perHour := func(rate float64) decimal.Decimal { return d(rate).Div(d(3600)) }
	perMillion := func(rate float64) decimal.Decimal { return d(rate).Div(d(1_000_000)) }

	now := time.Now().UTC()
	defaults := []inventory.RateRecord{
		{ResourceType: "compute_instance", MeterName: "vm_uptime_seconds", KokuMetric: "vm_cost_per_hour", CostType: "Infrastructure", PricePerUnit: perHour(0.01), Currency: "USD", EffectiveFrom: now},
		{ResourceType: "compute_instance", MeterName: "vm_cpu_core_seconds", KokuMetric: "cpu_core_request_per_hour", CostType: "Supplementary", PricePerUnit: perHour(0.005), Currency: "USD", EffectiveFrom: now},
		{ResourceType: "compute_instance", MeterName: "vm_memory_gib_seconds", KokuMetric: "memory_gb_request_per_hour", CostType: "Supplementary", PricePerUnit: decimal.Zero, Currency: "USD", TierMode: "cumulative", TierPeriod: "monthly", Tiers: []inventory.Tier{{UpTo: &freeTier20GiBHours, PricePerUnit: decimal.Zero}, {UpTo: &paidTier120GiBHours, PricePerUnit: perHour(0.08)}, {UpTo: nil, PricePerUnit: perHour(0.07)}}, Description: "First 20 GiB-hours free/month, then graduated ($0.08/$0.07 per GiB-hr)", EffectiveFrom: now},
		{ResourceType: "cluster", MeterName: "cluster_uptime_seconds", KokuMetric: "cluster_cost_per_hour", CostType: "Infrastructure", PricePerUnit: perHour(0.50), Currency: "USD", EffectiveFrom: now},
		{ResourceType: "cluster", MeterName: "cluster_worker_node_seconds", KokuMetric: "node_cost_per_hour", CostType: "Infrastructure", PricePerUnit: perHour(0.10), Currency: "USD", EffectiveFrom: now},
		{ResourceType: "model", MeterName: "maas_tokens_in", KokuMetric: "", CostType: "Supplementary", PricePerUnit: decimal.Zero, Currency: "USD", TierMode: "cumulative", TierPeriod: "monthly", Tiers: []inventory.Tier{{UpTo: &freeTier1M, PricePerUnit: decimal.Zero}, {UpTo: nil, PricePerUnit: perMillion(0.50)}}, Description: "First 1M tokens free/month, then $0.50/M", EffectiveFrom: now},
		{ResourceType: "model", MeterName: "maas_tokens_out", KokuMetric: "", CostType: "Supplementary", PricePerUnit: perMillion(1.50), Currency: "USD", Description: "Completion/output tokens (includes reasoning)", EffectiveFrom: now},
		{ResourceType: "model", MeterName: "maas_requests", KokuMetric: "", CostType: "Supplementary", PricePerUnit: perMillion(5.00), Currency: "USD", EffectiveFrom: now},
		{ResourceType: "bare_metal", MeterName: "bm_uptime_seconds", KokuMetric: "node_cost_per_hour", CostType: "Infrastructure", PricePerUnit: perHour(0.05), Currency: "USD", EffectiveFrom: now},
	}

	for _, rate := range defaults {
		if _, err := store.UpsertRate(ctx, rate); err != nil {
			return err
		}
	}

	logger.Info("seeded default rates", "count", len(defaults))
	return nil
}

// SeedDefaultQuotas populates the quotas table with demo defaults if empty.
func SeedDefaultQuotas(ctx context.Context, store *inventory.Store, logger *slog.Logger) error {
	count, err := store.QuotaCount(ctx)
	if err != nil {
		return err
	}
	if count > 0 {
		logger.Info("quotas already seeded", "count", count)
		return nil
	}

	now := time.Now().UTC()
	tenants := []string{"tenant-acme", "tenant-globex", "tenant-initech", "shared"}

	type quotaDef struct {
		meterName string
		limit     float64
		unit      string
	}
	defs := []quotaDef{
		{"vm_cpu_core_seconds", 360000, "core_seconds"},
		{"vm_memory_gib_seconds", 1440000, "gib_seconds"},
		{"vm_uptime_seconds", 86400, "seconds"},
		{"maas_tokens_in", 10_000_000, "tokens"},
		{"maas_tokens_out", 5_000_000, "tokens"},
		{"maas_requests", 100_000, "requests"},
		{"*", 5000, "USD"},
	}

	seeded := 0
	for _, tenant := range tenants {
		for _, d := range defs {
			if _, err := store.UpsertQuota(ctx, inventory.QuotaRecord{
				TenantID:      tenant,
				MeterName:     d.meterName,
				LimitValue:    d.limit,
				Unit:          d.unit,
				Period:        "monthly",
				EffectiveFrom: now,
			}); err != nil {
				return err
			}
			seeded++
		}
	}

	logger.Info("seeded default quotas", "count", seeded)
	return nil
}
