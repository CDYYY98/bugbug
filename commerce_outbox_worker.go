package main

import (
	"context"
	"log"
	"time"
)

func (s *Server) runCommerceOutboxWorker() {
	if s == nil || s.workers() == nil {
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
		ctx, cancel := context.WithTimeout(s.workerContext, 20*time.Second)
		for i := 0; i < 10; i++ {
			ok, err := s.workers().ProcessCommerceOutboxOnce(ctx, time.Now())
			if err != nil {
				log.Printf("commerce outbox: %v", err)
				break
			}
			if !ok {
				break
			}
		}
		cancel()
	}
}
