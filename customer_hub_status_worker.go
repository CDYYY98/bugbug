package main

import (
	"context"
	"log"
	"time"
)

func (s *Server) runCustomerHubStatusWorker() {
	if s == nil || s.customers == nil {
		return
	}
	run := func() {
		ctx, cancel := context.WithTimeout(s.workerContext, customerHubStatusRoundTimeout)
		processed, err := s.customers.ProcessCustomerHubStatusRound(ctx, time.Now().UTC(), customerHubStatusRoundLimit, nil)
		cancel()
		if err != nil {
			// The repository deliberately returns a non-sensitive aggregate error.
			log.Printf("Hub status sampler: %v", err)
		} else if processed > 0 {
			log.Printf("Hub status sampler: sampled=%d", processed)
		}
	}
	run()
	ticker := time.NewTicker(customerHubStatusPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.workerContext.Done():
			return
		case <-ticker.C:
			run()
		}
	}
}
