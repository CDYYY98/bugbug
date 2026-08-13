package main

import (
	"context"
	"log"
	"time"
)

func (s *Server) runHubWorkspaceProbeWorker() {
	if s == nil || s.customers == nil || !hubWorkspaceProbeEnabled() {
		return
	}
	ticker := time.NewTicker(hubWorkspaceProbeInterval)
	defer ticker.Stop()
	run := func() {
		ctx, cancel := context.WithTimeout(s.workerContext, 50*time.Second)
		processed, err := s.customers.ProcessHubWorkspaceProbeRound(ctx, time.Now().UTC())
		cancel()
		if err != nil {
			log.Printf("hub workspace probe: %v", err)
			return
		}
		if processed > 0 {
			log.Printf("hub workspace probe: processed=%d kill=%t", processed, hubWorkspaceProbeKillEnabled())
		}
	}
	run()
	for {
		select {
		case <-s.workerContext.Done():
			return
		case <-ticker.C:
			run()
		}
	}
}
