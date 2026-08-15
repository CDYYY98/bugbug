package main

import (
	"context"
	"log"
	"time"
)

func pickupPushWorkerTick() time.Duration {
	return clampDuration(supplyEnvDurationDefault("CODEXFLOW_HUB_PUSH_WORKER_TICK", 2*time.Second), time.Second, 30*time.Second)
}

func pickupPushRoundTimeout() time.Duration {
	return clampDuration(supplyEnvDurationDefault("CODEXFLOW_HUB_PUSH_ROUND_TIMEOUT", 12*time.Minute), time.Minute, 20*time.Minute)
}

func (s *Server) runPickupPushWorker() {
	if s == nil || s.customers == nil {
		return
	}
	ticker := time.NewTicker(pickupPushWorkerTick())
	defer ticker.Stop()
	for {
		select {
		case <-s.workerContext.Done():
			return
		case <-ticker.C:
		}
		ctx, cancel := context.WithTimeout(s.workerContext, pickupPushRoundTimeout())
		processed, err := s.customers.ProcessPickupPushRound(ctx, time.Now().UTC(), nil)
		cancel()
		if err != nil {
			log.Printf("pickup push: %v", err)
			continue
		}
		if processed > 0 {
			log.Printf("pickup push: processed=%d", processed)
		}
	}
}
