package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"time"
)

const arrivalMailScanInterval = 15 * time.Second

func (repository *CustomerRepository) NotifyPickupArrivalEmails(ctx context.Context, now time.Time, mailer *SMTPMailer, limit int) (int, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil || mailer == nil || !mailer.Enabled() {
		return 0, nil
	}
	if limit < 1 || limit > 100 {
		limit = 20
	}
	rows, err := repository.database.pool.Query(ctx, `
		SELECT take.id, pickup.public_id, pickup.state, pickup.delivered_quantity, pickup.quantity,
		       user_account.email_normalized, COALESCE(take.download_filename, 'artifact.json')
		FROM customer_pickup_takes take
		JOIN customer_pickup_orders pickup ON pickup.id = take.pickup_order_id
		JOIN customer_users user_account ON user_account.id = pickup.requested_by_user_id
		WHERE take.arrival_email_sent_at IS NULL
		  AND pickup.state IN ('partial', 'completed')
		ORDER BY take.taken_at
		LIMIT $1`, limit)
	if err != nil {
		// Column may be missing before a follow-up migration; ignore quietly.
		return 0, nil
	}
	defer rows.Close()
	type item struct {
		TakeID    string
		PublicID  string
		State     string
		Delivered int
		Quantity  int
		Email     string
		Filename  string
	}
	items := make([]item, 0)
	for rows.Next() {
		var row item
		if err := rows.Scan(&row.TakeID, &row.PublicID, &row.State, &row.Delivered, &row.Quantity, &row.Email, &row.Filename); err != nil {
			return 0, err
		}
		items = append(items, row)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	sent := 0
	for _, row := range items {
		subject := "【BugTeam】提货到货通知"
		progress := fmt.Sprintf("%d/%d", row.Delivered, row.Quantity)
		if row.State == "completed" {
			subject = "【BugTeam】提货已全部到货"
		} else {
			subject = "【BugTeam】提货部分到货"
		}
		body := fmt.Sprintf("订单 %s 已交付 %s。\n请登录 BugTeam 客户控制台下载：https://bugteam.team/ （订单下载需登录）\nAPI：/api/customer/pickup/orders/%s/download?format=sub2\n\n— BugTeam 爆炸车 Team 补货运营台\n",
			row.PublicID, progress, row.PublicID)
		if err := mailer.Send(row.Email, subject, body); err != nil {
			log.Printf("arrival mail %s: %v", row.PublicID, err)
			continue
		}
		if _, err := repository.database.pool.Exec(ctx, `
			UPDATE customer_pickup_takes SET arrival_email_sent_at = $2 WHERE id = $1`, row.TakeID, now.UTC()); err != nil {
			return sent, err
		}
		sent++
	}
	return sent, nil
}

func (s *Server) runArrivalMailWorker() {
	if s == nil || s.customers == nil || s.mailer == nil || !s.mailer.Enabled() {
		return
	}
	run := func() {
		ctx, cancel := context.WithTimeout(s.workerContext, 30*time.Second)
		defer cancel()
		if _, err := s.customers.NotifyPickupArrivalEmails(ctx, time.Now(), s.mailer, 20); err != nil {
			log.Printf("arrival mail worker: %v", err)
		}
	}
	run()
	ticker := time.NewTicker(arrivalMailScanInterval)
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

func (s *Server) adminListIngressWaves(w http.ResponseWriter, r *http.Request) {
	if !s.requireCustomerRepository(w) {
		return
	}
	waves, err := s.customers.ListIngressWaves(r.Context(), r.URL.Query().Get("product"), 48)
	if err != nil {
		writeError(w, err, http.StatusBadRequest)
		return
	}
	writeJSON(w, map[string]any{"waves": waves}, http.StatusOK)
}
