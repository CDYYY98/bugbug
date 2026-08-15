package main

import (
	"context"
	"log"
	"time"
)

func (s *Server) runCredentialRepushWorker() {
	if s == nil || s.workers() == nil || credentialRepushEnvDisabled() {
		return
	}
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-s.workerContext.Done():
			return
		case <-ticker.C:
		}
		ctx, cancel := context.WithTimeout(s.workerContext, credentialRepushRoundTimeout())
		processed, err := s.workers().ProcessCredentialRepushRound(ctx, time.Now().UTC(), nil)
		cancel()
		if err != nil {
			log.Printf("credential repush: %v", err)
			continue
		}
		if processed > 0 {
			log.Printf("credential repush: processed=%d concurrency=%d verify_pct=%d", processed, credentialRepushConcurrency(), credentialRepushVerifyPercent())
		}
	}
}
