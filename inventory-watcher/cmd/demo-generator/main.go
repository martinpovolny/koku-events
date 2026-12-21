// demo-generator produces a realistic, multi-month multi-service + MaaS
// CloudEvent dataset (osac.resource.heartbeat.v1 + osac.inference.usage.v1)
// and delivers it to cost-event-consumer's POST /api/v1/events/batch endpoint.
//
// Use -emit-seed-sql (with optional -reset-sql) to generate idempotent SQL for
// seeding matching rates, catalog items, inventory names, quotas, and wallets.
package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/osac-project/cost-event-consumer/internal/osacmetering"
)

type eventBatchPayload struct {
	Events []osacmetering.CloudEventEnvelope `json:"events"`
}

func defaultDateRange(now time.Time) (time.Time, time.Time) {
	u := now.UTC()
	// Default to yesterday UTC so every day in charts is a complete 24h day
	// (avoids an artificial partial-day drop on the final bar).
	to := time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC).AddDate(0, 0, -1)
	firstOfThisMonth := time.Date(u.Year(), u.Month(), 1, 0, 0, 0, 0, time.UTC)
	from := firstOfThisMonth.AddDate(0, -2, 0)
	if to.Before(from) {
		to = from
	}
	return from, to
}

func parseDate(s string) (time.Time, error) {
	return time.Parse("2006-01-02", strings.TrimSpace(s))
}

func printSummary(cfg Config, sum Summary) {
	fmt.Printf("Demo Dataset Summary (%s .. %s, seed=%d)\n",
		cfg.From.Format("2006-01-02"), cfg.To.Format("2006-01-02"), cfg.Seed)
	fmt.Printf("  Total events:       %d (incl. %d signed corrections)\n", sum.TotalEvents, sum.CorrectionEvents)
	fmt.Printf("  Estimated total:    $%s USD\n", sum.TotalEstimatedUSD.StringFixed(2))

	fmt.Println("\n  By Month (estimated USD):")
	for _, ym := range SortedKeys(sum.ByMonthCost) {
		fmt.Printf("    %-10s $%10s\n", ym, sum.ByMonthCost[ym].StringFixed(2))
	}

	fmt.Println("\n  By Service:")
	for _, svc := range SortedKeys(sum.ByServiceCount) {
		fmt.Printf("    %-22s %5d events   $%10s\n", svc, sum.ByServiceCount[svc], sum.ByServiceCost[svc].StringFixed(2))
	}

	fmt.Println("\n  By Tenant:")
	for _, ten := range SortedKeys(sum.ByTenantCost) {
		fmt.Printf("    %-22s $%10s\n", ten, sum.ByTenantCost[ten].StringFixed(2))
	}
	fmt.Println()
}

func main() {
	defFrom, defTo := defaultDateRange(time.Now())

	fromFlag := flag.String("from", defFrom.Format("2006-01-02"), "start UTC date (YYYY-MM-DD)")
	toFlag := flag.String("to", defTo.Format("2006-01-02"), "end UTC date inclusive (YYYY-MM-DD)")
	seed := flag.Int64("seed", 42, "PRNG seed for repeatable output")
	includeCorrections := flag.Bool("include-corrections", true, "include signed backdated correction intervals")
	target := flag.String("target", "http://127.0.0.1:18020", "cost-event-consumer base URL (or Envoy /api/cost-events base)")
	batchPath := flag.String("batch-path", "/api/v1/events/batch", "batch ingest endpoint path")
	token := flag.String("token", os.Getenv("CONSUMER_TOKEN"), "optional Bearer token (env: CONSUMER_TOKEN)")
	batchSize := flag.Int("batch-size", 100, "events per batch request (1..100)")
	workers := flag.Int("workers", 1, "concurrent batch sender goroutines")
	timeout := flag.Duration("timeout", 90*time.Second, "per-batch HTTP request timeout")
	insecure := flag.Bool("insecure", false, "skip TLS certificate verification")
	emitSeedSQL := flag.Bool("emit-seed-sql", false, "print PostgreSQL seed SQL (inventory, catalog, rates, quotas, wallets) to stdout and exit")
	resetSQL := flag.Bool("reset-sql", false, "prepend TRUNCATE statements when used with -emit-seed-sql")
	dryRun := flag.Bool("dry-run", false, "generate events and print summary without sending HTTP requests")
	flag.Parse()

	if *emitSeedSQL {
		fmt.Print(EmitSeedSQL(*resetSQL))
		return
	}

	fromTime, err := parseDate(*fromFlag)
	if err != nil {
		fmt.Fprintf(os.Stderr, "invalid -from date %q: %v\n", *fromFlag, err)
		os.Exit(1)
	}
	toTime, err := parseDate(*toFlag)
	if err != nil {
		fmt.Fprintf(os.Stderr, "invalid -to date %q: %v\n", *toFlag, err)
		os.Exit(1)
	}
	if *batchSize < 1 || *batchSize > 100 {
		fmt.Fprintf(os.Stderr, "invalid -batch-size %d: must be 1..100\n", *batchSize)
		os.Exit(1)
	}
	if *workers < 1 {
		*workers = 1
	}

	cfg := Config{
		From:               fromTime,
		To:                 toTime,
		Seed:               *seed,
		IncludeCorrections: *includeCorrections,
	}

	events, sum := GenerateEvents(cfg)
	printSummary(cfg, sum)

	if *dryRun {
		fmt.Println("[dry-run] No HTTP requests sent.")
		return
	}

	endpoint := strings.TrimRight(*target, "/") + *batchPath
	fmt.Printf("Sending %d events in batches of %d to %s (workers=%d)...\n", len(events), *batchSize, endpoint, *workers)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
		select {
		case <-sigCh:
			fmt.Fprintln(os.Stderr, "\nInterrupted — stopping...")
			cancel()
		case <-ctx.Done():
		}
	}()

	transport := http.DefaultTransport.(*http.Transport).Clone()
	if *insecure {
		transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // user-requested for local CRC self-signed certs
	}
	client := &http.Client{
		Transport: transport,
		Timeout:   *timeout,
	}

	var batches [][]osacmetering.CloudEventEnvelope
	for i := 0; i < len(events); i += *batchSize {
		end := i + *batchSize
		if end > len(events) {
			end = len(events)
		}
		batches = append(batches, events[i:end])
	}

	ch := make(chan []osacmetering.CloudEventEnvelope, *workers*2)
	var sentEvents, sentBatches, failedBatches atomic.Int64
	var firstErrMu sync.Mutex
	var firstErr error
	start := time.Now()

	var wg sync.WaitGroup
	for w := 0; w < *workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for batch := range ch {
				if ctx.Err() != nil {
					return
				}
				body, err := json.Marshal(eventBatchPayload{Events: batch})
				if err != nil {
					failedBatches.Add(1)
					continue
				}
				req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
				if err != nil {
					failedBatches.Add(1)
					continue
				}
				req.Header.Set("Content-Type", "application/json")
				if *token != "" {
					req.Header.Set("Authorization", "Bearer "+*token)
				}
				resp, err := client.Do(req)
				if err != nil {
					failedBatches.Add(1)
					firstErrMu.Lock()
					if firstErr == nil {
						firstErr = err
					}
					firstErrMu.Unlock()
					continue
				}
				respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
				resp.Body.Close()
				if resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusAccepted || resp.StatusCode == http.StatusOK {
					done := sentBatches.Add(1)
					sentEvents.Add(int64(len(batch)))
					if done%10 == 0 || int(done) == len(batches) {
						fmt.Printf("  progress: %d/%d batches (%d events)\n", done, len(batches), sentEvents.Load())
					}
				} else {
					failedBatches.Add(1)
					firstErrMu.Lock()
					if firstErr == nil {
						firstErr = fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
					}
					firstErrMu.Unlock()
				}
			}
		}()
	}

sendLoop:
	for _, batch := range batches {
		select {
		case ch <- batch:
		case <-ctx.Done():
			break sendLoop
		}
	}
	close(ch)
	wg.Wait()

	elapsed := time.Since(start).Round(time.Millisecond)
	fmt.Printf("Done in %s: %d/%d batches (%d events), %d failed\n",
		elapsed, sentBatches.Load(), len(batches), sentEvents.Load(), failedBatches.Load())
	if failedBatches.Load() > 0 {
		if firstErr != nil {
			fmt.Fprintf(os.Stderr, "First error: %v\n", firstErr)
		}
		os.Exit(1)
	}
}
