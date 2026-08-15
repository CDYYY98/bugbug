package main

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestHubPushClaimLimitDefaultsToWaveSize(t *testing.T) {
	t.Setenv("CODEXFLOW_HUB_PUSH_CLAIM_LIMIT", "")
	if got := hubPushClaimLimit(); got != 100 {
		t.Fatalf("claim limit = %d, want 100", got)
	}
	t.Setenv("CODEXFLOW_HUB_PUSH_CLAIM_LIMIT", "0")
	if got := hubPushClaimLimit(); got != 0 {
		t.Fatalf("claim limit disable = %d, want 0", got)
	}
	t.Setenv("CODEXFLOW_HUB_PUSH_CLAIM_LIMIT", "12")
	if got := hubPushClaimLimit(); got != 12 {
		t.Fatalf("claim limit override = %d, want 12", got)
	}
}

func TestHubPushInFlightSlotsClampsToPerHubWeight(t *testing.T) {
	t.Setenv("CODEXFLOW_HUB_ACTIVE_WEIGHT", "16")
	t.Setenv("CODEXFLOW_HUB_GLOBAL_ACTIVE_WEIGHT", "64")
	t.Setenv("CODEXFLOW_HUB_ADMISSION_TIMEOUT", "50ms")
	resetHubDeliveryAdmissionForTest()
	t.Cleanup(resetHubDeliveryAdmissionForTest)

	if got := hubPushInFlightSlots(0); got != 1 {
		t.Fatalf("slots(0)=%d want 1", got)
	}
	if got := hubPushInFlightSlots(8); got != 8 {
		t.Fatalf("slots(8)=%d want 8", got)
	}
	if got := hubPushInFlightSlots(300); got != 16 {
		t.Fatalf("slots(300)=%d want 16 (per-hub cap, not order size)", got)
	}
}

func TestAcquireHubDeliveryPerHubParallelism(t *testing.T) {
	t.Setenv("CODEXFLOW_HUB_ACTIVE_WEIGHT", "8")
	t.Setenv("CODEXFLOW_HUB_GLOBAL_ACTIVE_WEIGHT", "40")
	t.Setenv("CODEXFLOW_HUB_ADMISSION_TIMEOUT", "200ms")
	resetHubDeliveryAdmissionForTest()
	t.Cleanup(resetHubDeliveryAdmissionForTest)

	// Five hubs each taking 8 in-flight slots fit under global 40.
	releases := make([]func(), 0, 5)
	for i := 0; i < 5; i++ {
		release, err := acquireHubDelivery(context.Background(), "hub-"+string(rune('a'+i)), 8)
		if err != nil {
			t.Fatalf("hub %d acquire: %v", i, err)
		}
		releases = append(releases, release)
	}
	for _, release := range releases {
		release()
	}
}

func TestAcquireHubDeliverySameHubQueuesInsteadOfInstantFail(t *testing.T) {
	t.Setenv("CODEXFLOW_HUB_ACTIVE_WEIGHT", "8")
	t.Setenv("CODEXFLOW_HUB_GLOBAL_ACTIVE_WEIGHT", "32")
	t.Setenv("CODEXFLOW_HUB_ADMISSION_TIMEOUT", "800ms")
	resetHubDeliveryAdmissionForTest()
	t.Cleanup(resetHubDeliveryAdmissionForTest)

	first, err := acquireHubDelivery(context.Background(), "same-hub", 8)
	if err != nil {
		t.Fatal(err)
	}

	var secondErr error
	var secondRelease func()
	done := make(chan struct{})
	go func() {
		defer close(done)
		secondRelease, secondErr = acquireHubDelivery(context.Background(), "same-hub", 8)
	}()

	time.Sleep(80 * time.Millisecond)
	first()
	<-done
	if secondErr != nil {
		t.Fatalf("second acquire should wait and succeed after release, got %v", secondErr)
	}
	if secondRelease != nil {
		secondRelease()
	}
}

func TestAcquireHubDeliveryTimeoutWhenSaturated(t *testing.T) {
	t.Setenv("CODEXFLOW_HUB_ACTIVE_WEIGHT", "4")
	t.Setenv("CODEXFLOW_HUB_GLOBAL_ACTIVE_WEIGHT", "4")
	t.Setenv("CODEXFLOW_HUB_ADMISSION_TIMEOUT", "40ms")
	resetHubDeliveryAdmissionForTest()
	t.Cleanup(resetHubDeliveryAdmissionForTest)

	release, err := acquireHubDelivery(context.Background(), "hub-a", 4)
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	if _, err := acquireHubDelivery(context.Background(), "hub-b", 4); !errors.Is(err, errCustomerParallelDeliveryAdmissionTimeout) {
		t.Fatalf("global saturation error=%v want timeout", err)
	}
}

func TestAcquireHubDeliveryThreeHundredOrderUsesInFlightNotQuantity(t *testing.T) {
	t.Setenv("CODEXFLOW_HUB_ACTIVE_WEIGHT", "20")
	t.Setenv("CODEXFLOW_HUB_GLOBAL_ACTIVE_WEIGHT", "100")
	t.Setenv("CODEXFLOW_HUB_ADMISSION_TIMEOUT", "100ms")
	resetHubDeliveryAdmissionForTest()
	t.Cleanup(resetHubDeliveryAdmissionForTest)

	// Old bug: weight=min(300,20)=20 monopolized global capacity.
	// New: each push takes only its in-flight slots (20), five hubs fit in 100.
	var held atomic.Int32
	var wait sync.WaitGroup
	errCh := make(chan error, 5)
	for i := 0; i < 5; i++ {
		wait.Add(1)
		go func(i int) {
			defer wait.Done()
			slots := hubPushInFlightSlots(min(20, 300))
			release, err := acquireHubDelivery(context.Background(), "tenant-hub-"+string(rune('a'+i)), slots)
			if err != nil {
				errCh <- err
				return
			}
			held.Add(1)
			time.Sleep(30 * time.Millisecond)
			release()
		}(i)
	}
	wait.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent large-order admits should succeed across hubs: %v", err)
	}
	if got := held.Load(); got != 5 {
		t.Fatalf("held=%d want 5", got)
	}
}
