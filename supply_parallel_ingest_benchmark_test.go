package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"testing"
	"time"
)

func TestParallelSupplyIngestBenchmarkGrid(t *testing.T) {
	if os.Getenv("CODEXFLOW_SUPPLY_BENCH") != "1" {
		t.Skip("set CODEXFLOW_SUPPLY_BENCH=1 to run the parameter grid")
	}
	databaseURL := os.Getenv("CODEXFLOW_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("CODEXFLOW_TEST_DATABASE_URL is not configured")
	}
	accounts := envIntDefaultBench("CODEXFLOW_SUPPLY_BENCH_ACCOUNTS", 1000)
	repeats := envIntDefaultBench("CODEXFLOW_SUPPLY_BENCH_REPEATS", 3)

	ctx := context.Background()
	database, err := OpenSupplyPostgres(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	if err := database.ApplyMigrations(ctx); err != nil {
		t.Fatal(err)
	}
	store := openTestStore(t)
	defer store.Close()

	productID, err := newSupplyID()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	const productCode = "bench-parallel-ingest"
	if _, err := database.pool.Exec(ctx, `
		INSERT INTO customer_products(id, code, name, fulfillment_kind, price_fen, enabled, created_at, updated_at)
		VALUES ($1, $2, 'Bench ingest', 'sub2_bundle_v1', 500, true, $3, $3)
		ON CONFLICT (code) DO UPDATE SET enabled = true, fulfillment_kind='sub2_bundle_v1', updated_at = EXCLUDED.updated_at`,
		productID, productCode, now); err != nil {
		t.Fatal(err)
	}

	finalisers := []int{1, 2, 4, 6, 8}
	shards := []int{4, 8, 16}
	chunks := []int{500, 1000, 2000}
	redisWorkers := []int{1, 2, 4, 8}
	best := time.Hour
	var bestLabel string
	for _, finaliser := range finalisers {
		for _, shard := range shards {
			for _, chunk := range chunks {
				for _, redisWorker := range redisWorkers {
					label := fmt.Sprintf("f=%d s=%d c=%d r=%d", finaliser, shard, chunk, redisWorker)
					t.Run(label, func(t *testing.T) {
						t.Setenv("CODEXFLOW_SUPPLY_FINALISER_WORKERS", strconv.Itoa(finaliser))
						t.Setenv("CODEXFLOW_SUPPLY_SHARD_COUNT", strconv.Itoa(shard))
						t.Setenv("CODEXFLOW_SUPPLY_COPY_CHUNK_ROWS", strconv.Itoa(chunk))
						t.Setenv("CODEXFLOW_SUPPLY_REDIS_WORKERS", strconv.Itoa(redisWorker))
						repository := NewCustomerRepository(database)
						repository.store = store
						repository.ingest = newSupplyIngestRuntime(loadParallelSupplyConfig())
						actor := AdminActor{Username: "bench", Role: adminRoleOperator}
						var total time.Duration
						for round := 0; round < repeats; round++ {
							resetSupplyUploadIntegrationData(t, database)
							payload := buildBenchSupplyPayload(t, accounts, round)
							started := time.Now()
							batch, err := repository.ImportSupplyUpload(ctx, store, actor, SupplyUploadInput{
								ProductCode:      productCode,
								SourceFilename:   fmt.Sprintf("bench-%d.json", round),
								ServiceExpiresAt: time.Now().UTC().Add(2 * time.Hour),
								Payload:          payload,
							}, time.Now().UTC())
							elapsed := time.Since(started)
							if err != nil {
								t.Fatalf("import failed: %v", err)
							}
							if batch.Total != accounts {
								t.Fatalf("total=%d want %d", batch.Total, accounts)
							}
							total += elapsed
							t.Logf("%s round=%d elapsed=%s inserted=%d rejected=%d", label, round, elapsed, batch.Inserted, batch.Rejected)
						}
						avg := total / time.Duration(repeats)
						if avg < best {
							best = avg
							bestLabel = label
						}
					})
				}
			}
		}
	}
	t.Logf("best average configuration: %s avg=%s", bestLabel, best)
}

func buildBenchSupplyPayload(t *testing.T, accounts, salt int) []byte {
	t.Helper()
	items := make([]map[string]any, 0, accounts)
	for index := 0; index < accounts; index++ {
		email := fmt.Sprintf("bench-%d-%d@example.test", salt, index)
		workspace := fmt.Sprintf("ws-bench-%d-%d", salt, index%64)
		items = append(items, map[string]any{
			"credentials": map[string]any{
				"access_token": supplyUploadTestJWT(t, map[string]any{
					"email":                       email,
					"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": workspace},
				}),
				"email": email,
			},
		})
	}
	payload, err := json.Marshal(map[string]any{"accounts": items})
	if err != nil {
		t.Fatal(err)
	}
	return payload
}

func envIntDefaultBench(name string, fallback int) int {
	value := os.Getenv(name)
	if value == "" {
		return fallback
	}
	parsed, err := strconv.Atoi(value)
	if err != nil {
		return fallback
	}
	return parsed
}
