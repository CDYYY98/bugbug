package main

import (
	"context"
	"log"
	"time"
)

func (s *Server) runShadowAutoReplenishWorker() {
	if s == nil || s.workers() == nil {
		return
	}
	// The worker name is kept for compatibility with existing startup wiring;
	// it now drives both shadow evaluations and the live execution state machine.
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	lastShadow := time.Time{}
	for {
		select {
		case <-s.workerContext.Done():
			return
		case <-ticker.C:
		}
		ctx, cancel := context.WithTimeout(s.workerContext, autoReplenishWorkerTick())
		now := time.Now().UTC()
		if _, err := s.workers().ProcessAutoReplenishRound(ctx, now, 50, nil); err != nil {
			log.Printf("live auto-replenish execute: %v", err)
		}
		if lastShadow.IsZero() || now.Sub(lastShadow) >= time.Minute {
			items, err := s.workers().EvaluateAllAutoReplenishShadow(ctx, now, 50)
			if err != nil {
				log.Printf("shadow auto-replenish evaluate: %v", err)
			} else {
				triggered := 0
				for _, item := range items {
					if item.WouldTrigger {
						triggered++
					}
				}
				if len(items) > 0 {
					log.Printf("shadow auto-replenish: evaluated=%d would_trigger=%d", len(items), triggered)
				}
			}
			lastShadow = now
		}
		cancel()
	}
}
