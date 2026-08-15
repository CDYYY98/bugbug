package main

import (
	"context"
	"log"
	"time"
)

func (s *Server) runRetail401RecoveryWorker() {
	if s == nil || s.workers() == nil || !retail401RecoveryEnabled() {
		return
	}
	run := func() {
		ctx, cancel := context.WithTimeout(s.workerContext, retail401RoundTimeout)
		defer cancel()
		processed, err := s.workers().ProcessRetail401Round(ctx, time.Now().UTC(), nil, nil)
		if err != nil {
			log.Printf("retail 401 recovery worker: %v", err)
			return
		}
		if processed > 0 {
			log.Printf("retail 401 recovery worker checked=%d", processed)
		}
	}
	run()
	ticker := time.NewTicker(retail401PollInterval)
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
