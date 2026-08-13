package main

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestClassifyPickupPushStateConcurrentMatrix(t *testing.T) {
	cases := []CustomerPickupPushResult{
		{Total: 300, Succeeded: 300},
		{Total: 300, Succeeded: 150, Uncertain: 10},
		{Total: 300, Succeeded: 150, Uncertain: 10, Retryable: 5},
		{Total: 300, Succeeded: 290, Running: 10},
		{Total: 500, Succeeded: 134, Uncertain: 16},
		{Total: 10, Succeeded: 7, Uncertain: 3},
	}
	want := make([]string, len(cases))
	for i, c := range cases {
		want[i], _ = classifyPickupPushState(c)
	}
	const workers = 64
	var wg sync.WaitGroup
	errs := make(chan string, workers*len(cases))
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				for idx, c := range cases {
					got, _ := classifyPickupPushState(c)
					if got != want[idx] {
						errs <- got + "!=" + want[idx]
						return
					}
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for msg := range errs {
		t.Fatalf("classify race: %s", msg)
	}
	// Contract checks from acceptance matrix.
	if state, _ := classifyPickupPushState(CustomerPickupPushResult{Total: 500, Succeeded: 134, Uncertain: 16}); state != "retryable" {
		t.Fatalf("historical uncertain with pending must be retryable, got %q", state)
	}
	if state, _ := classifyPickupPushState(CustomerPickupPushResult{Total: 10, Succeeded: 7, Uncertain: 3}); state != "uncertain" {
		t.Fatalf("residual uncertain-only must stay uncertain, got %q", state)
	}
}

type flakyPresenceAdapter struct {
	*MockSupplyAdapter
	present map[string]bool
	calls   atomic.Int64
}

func (a *flakyPresenceAdapter) AuthFilePresent(ctx context.Context, name string) (bool, error) {
	a.calls.Add(1)
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if a.present == nil {
		return false, errors.New("no map")
	}
	ok, exists := a.present[name]
	if !exists {
		return false, nil
	}
	return ok, nil
}

func TestCpaAuthFileNameInListConcurrent(t *testing.T) {
	body := []byte(`{"files":[{"name":"a@b.com.1.json"},{"name":"c@d.com.2.json"}]}`)
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 1000; j++ {
				if !cpaAuthFileNameInList(body, "a@b.com.1.json") {
					t.Error("expected present")
					return
				}
				if cpaAuthFileNameInList(body, "missing.json") {
					t.Error("expected absent")
					return
				}
			}
		}()
	}
	wg.Wait()
}

func TestMockPresenceAdapterConcurrentImport(t *testing.T) {
	adapter := &flakyPresenceAdapter{
		MockSupplyAdapter: NewMockSupplyAdapter(),
		present:           map[string]bool{"x.json": true},
	}
	now := time.Now().UTC()
	items := make([]SupplyDeliveryItem, 50)
	for i := range items {
		items[i] = supplyFixtureItem("order-conc", "item-"+itoa(i), "id-"+itoa(i), "u"+itoa(i)+"@example.com", i+1, now)
	}
	var wg sync.WaitGroup
	results := make(chan error, 8)
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := RunSupplyImportBatch(context.Background(), adapter, "order-conc", items, 8, func() time.Time { return now })
			results <- err
		}()
	}
	wg.Wait()
	close(results)
	for err := range results {
		if err != nil {
			t.Fatal(err)
		}
	}
}

func itoa(v int) string {
	if v == 0 {
		return "0"
	}
	var b [16]byte
	i := len(b)
	for v > 0 {
		i--
		b[i] = byte('0' + v%10)
		v /= 10
	}
	return string(b[i:])
}
