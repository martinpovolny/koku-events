package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/osac-project/cost-event-consumer/internal/osacmetering"
	"github.com/shopspring/decimal"
)

func TestGenerateEvents_ContractComplianceAndRealisticMix(t *testing.T) {
	cfg := Config{
		From:               time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC),
		To:                 time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC),
		EmitTime:           time.Date(2026, 12, 20, 6, 0, 0, 0, time.UTC),
		Seed:               42,
		IncludeCorrections: true,
	}

	events, sum := GenerateEvents(cfg)
	if len(events) == 0 {
		t.Fatal("expected generated events, got 0")
	}
	if sum.TotalEvents != len(events) {
		t.Fatalf("summary TotalEvents=%d, want %d", sum.TotalEvents, len(events))
	}
	if sum.CorrectionEvents != 2 {
		t.Fatalf("expected 2 correction events, got %d", sum.CorrectionEvents)
	}

	rates := rateLookup()
	seenServices := make(map[string]int)
	seenUsers := make(map[string]int)
	seenCatalogs := make(map[string]int)
	seenMonths := make(map[string]int)
	negEntries := 0

	for i, ev := range events {
		rawData, err := json.Marshal(ev.Data)
		if err != nil {
			t.Fatalf("event %d marshal data: %v", i, err)
		}
		evTime, err := time.Parse(time.RFC3339Nano, ev.Time)
		if err != nil {
			t.Fatalf("event %d parse time %q: %v", i, ev.Time, err)
		}
		norm, err := osacmetering.TranslateEnvelope(osacmetering.EnvelopeInput{
			SpecVersion:      ev.SpecVersion,
			ID:               ev.ID,
			Source:           ev.Source,
			Type:             ev.Type,
			DataContentType:  ev.DataContentType,
			Time:             evTime,
			Subject:          ev.Subject,
			OSACResourceID:   ev.ResourceID,
			OSACResourceType: ev.ResourceType,
			OSACTenant:       ev.Tenant,
			OSACProject:      ev.Project,
			Data:             rawData,
		})
		if err != nil {
			t.Fatalf("event %d (%s / %s) failed TranslateEnvelope: %v", i, ev.ID, ev.Type, err)
		}
		if norm.PeriodEnd.After(cfg.EmitTime) {
			t.Fatalf("event %d (%s) PeriodEnd %s exceeds EmitTime %s", i, ev.ID, norm.PeriodEnd, cfg.EmitTime)
		}
		me := norm.ToMeteringEntry()
		if _, ok := findDemoRate(rates, me.ResourceType, me.CatalogItem, me.MeterName); !ok {
			t.Fatalf("event %d (%s) has no matching rate for (%s, %s, %s)", i, ev.ID, me.ResourceType, me.CatalogItem, me.MeterName)
		}
		seenServices[me.ResourceType]++
		if me.UserID != "" {
			seenUsers[me.UserID]++
		}
		if me.CatalogItem != "" {
			seenCatalogs[me.CatalogItem]++
		}
		seenMonths[me.PeriodStart.UTC().Format("2006-01")]++
		if me.Value < 0 {
			negEntries++
		}
	}

	// All 7 canonical services must be represented.
	wantServices := []string{
		osacmetering.ResourceTypeComputeInstance,
		osacmetering.ResourceTypeClusterOrder,
		osacmetering.ResourceTypeBareMetalInstance,
		osacmetering.ResourceTypeVolume,
		osacmetering.ResourceTypeExternalIP,
		osacmetering.ResourceTypeNATGateway,
		osacmetering.ResourceTypeMaaSInference,
	}
	for _, svc := range wantServices {
		if seenServices[svc] == 0 {
			t.Errorf("missing generated events for service %q", svc)
		}
	}

	if len(seenUsers) < 6 {
		t.Errorf("expected at least 6 distinct MaaS users, got %d (%v)", len(seenUsers), seenUsers)
	}
	if len(seenCatalogs) < 12 {
		t.Errorf("expected at least 12 distinct catalog items, got %d", len(seenCatalogs))
	}
	for _, ym := range []string{"2026-10", "2026-11", "2026-12"} {
		if seenMonths[ym] == 0 {
			t.Errorf("expected events in month %s", ym)
		}
		if sum.ByMonthCost[ym].LessThan(decimal.NewFromInt(10000)) {
			t.Errorf("expected realistic monthly cost >= $10k in %s, got $%s", ym, sum.ByMonthCost[ym].StringFixed(2))
		}
	}
	if negEntries != 2 {
		t.Errorf("expected 2 negative correction entries, got %d", negEntries)
	}

	// MaaS should represent a meaningful share (20%-70%) of total spend.
	maasCost := sum.ByServiceCost[osacmetering.ResourceTypeMaaSInference]
	maasShare := maasCost.Div(sum.TotalEstimatedUSD).InexactFloat64()
	if maasShare < 0.20 || maasShare > 0.70 {
		t.Errorf("expected MaaS cost share between 20%% and 70%%, got %.1f%% ($%s / $%s)",
			maasShare*100, maasCost.StringFixed(2), sum.TotalEstimatedUSD.StringFixed(2))
	}
}

func TestGenerateEvents_Deterministic(t *testing.T) {
	cfg := Config{
		From:               time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC),
		To:                 time.Date(2026, 11, 7, 0, 0, 0, 0, time.UTC),
		Seed:               99,
		IncludeCorrections: false,
	}
	a, sumA := GenerateEvents(cfg)
	b, sumB := GenerateEvents(cfg)
	if len(a) != len(b) || !sumA.TotalEstimatedUSD.Equal(sumB.TotalEstimatedUSD) {
		t.Fatalf("non-deterministic generation: (%d, %s) vs (%d, %s)",
			len(a), sumA.TotalEstimatedUSD, len(b), sumB.TotalEstimatedUSD)
	}
}

func TestEmitSeedSQL(t *testing.T) {
	noReset := EmitSeedSQL(false)
	if strings.Contains(noReset, "TRUNCATE TABLE") {
		t.Error("expected EmitSeedSQL(false) not to include TRUNCATE")
	}
	for _, want := range []string{"inventory_tenant", "inventory_project", "inventory_catalog_item", "inventory_model", "INSERT INTO rates", "INSERT INTO quotas", "INSERT INTO wallets", "maas-claude-sonnet-4"} {
		if !strings.Contains(noReset, want) {
			t.Errorf("seed SQL missing %q", want)
		}
	}

	withReset := EmitSeedSQL(true)
	if !strings.Contains(withReset, "TRUNCATE TABLE") {
		t.Error("expected EmitSeedSQL(true) to include TRUNCATE")
	}
}
