package main

import (
	"context"
	"log"
	"time"
)

func (s *Server) runCommerceOutboxWorker() {
	if s == nil || s.customers == nil {
		return
	}
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for range ticker.C {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		for i := 0; i < 10; i++ {
			ok, err := s.customers.ProcessCommerceOutboxOnce(ctx, time.Now())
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
