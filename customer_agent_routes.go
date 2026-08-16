package main

import "net/http"

// registerAgentRoutes keeps the customer and admin Agent API surface together.
// The handlers live in customer_agent_http.go; without these registrations the
// customer console falls through to ServeMux's 404 handler.
func registerAgentRoutes(server *Server, publicMux, adminMux *http.ServeMux) {
	publicMux.HandleFunc("GET /api/customer/agent/children", server.customerAgentChildren)
	publicMux.HandleFunc("POST /api/customer/agent/children", server.customerAgentChildren)
	publicMux.HandleFunc("POST /api/customer/agent/topup", server.customerAgentTopup)
	publicMux.HandleFunc("POST /api/customer/agent/topup/preview", server.customerAgentTopupPreview)
	publicMux.HandleFunc("POST /api/customer/agent/deduct", server.customerAgentDeduct)
	publicMux.HandleFunc("POST /api/customer/agent/deduct/preview", server.customerAgentDeductPreview)
	publicMux.HandleFunc("POST /api/customer/agent/rate", server.customerAgentRateLegacy)
	publicMux.HandleFunc("POST /api/customer/agent/rate/preview", server.customerAgentRatePreview)
	publicMux.HandleFunc("POST /api/customer/agent/rate/commit", server.customerAgentRateCommit)
	publicMux.HandleFunc("POST /api/customer/agent/reset-password", server.customerAgentResetPassword)
	publicMux.HandleFunc("POST /api/customer/agent/invite", server.customerAgentInvite)
	publicMux.HandleFunc("POST /api/customer/agent/contact", server.customerAgentContact)
	publicMux.HandleFunc("POST /api/customer/agent/announcement", server.customerAgentAnnouncement)
	publicMux.HandleFunc("GET /api/customer/agent/tiers", server.customerAgentTiers)
	publicMux.HandleFunc("POST /api/customer/agent/cdk/mint", server.customerAgentCDKMint)
	publicMux.HandleFunc("GET /api/customer/agent/cdk/batches", server.customerAgentCDKBatches)
	publicMux.HandleFunc("POST /api/customer/agent/cdk/revoke", server.customerAgentCDKRevoke)
	publicMux.HandleFunc("GET /api/customer/agent/topup-history", server.customerAgentTopupHistory)
	publicMux.HandleFunc("GET /api/customer/agent/directory", server.customerAgentDirectory)
	publicMux.HandleFunc("POST /api/customer/agent/permissions", server.customerAgentPermissions)
	publicMux.HandleFunc("POST /api/customer/agent/reparent", server.customerAgentReparent)
	publicMux.HandleFunc("GET /api/customer/agent/orders", server.customerAgentOrders)
	publicMux.HandleFunc("GET /api/customer/agent/orders/{id}/download", server.customerAgentOrderDownload)
	publicMux.HandleFunc("POST /api/customer/agent/orders/{id}/refund", server.customerAgentOrderRefund)

	adminMux.HandleFunc("POST /api/agent/top-agent", server.adminSetTopAgent)
	adminMux.HandleFunc("GET /api/agent/tiers", server.adminAgentTiers)
	adminMux.HandleFunc("POST /api/agent/tiers", server.adminAgentTiers)
	adminMux.HandleFunc("GET /api/agent/platform-invites", server.adminPlatformInvites)
	adminMux.HandleFunc("POST /api/agent/platform-invites", server.adminPlatformInvites)
	adminMux.HandleFunc("DELETE /api/agent/platform-invites/{code}", server.adminRevokePlatformInvite)
}
