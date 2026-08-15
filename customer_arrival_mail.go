package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"
)

const (
	arrivalMailScanInterval     = 15 * time.Second
	arrivalMailBackoffBase      = 15 * time.Minute
	arrivalMailBackoffShort     = 2 * time.Minute
	arrivalMailBackoffMax       = time.Hour
	defaultArrivalMailInterval  = 30
	defaultArrivalMailDigestCap = 10
	maxArrivalMailDigestCap     = 50
)

type arrivalMailBackoffError struct {
	after time.Duration
	err   error
}

func (e arrivalMailBackoffError) Error() string {
	if e.err == nil {
		return "arrival mail smtp backoff"
	}
	return e.err.Error()
}

func (e arrivalMailBackoffError) Unwrap() error { return e.err }

type arrivalMailOrder struct {
	PublicID  string
	Delivered int
	Quantity  int
}

type arrivalMailTake struct {
	TakeID    string
	PublicID  string
	Delivered int
	Quantity  int
}

func arrivalMailEnabled() bool {
	return supplyEnvBoolDefault("CODEXFLOW_ARRIVAL_MAIL_ENABLED", true)
}

func arrivalMailRecipientInterval() time.Duration {
	minutes := supplyEnvIntDefault("CODEXFLOW_ARRIVAL_MAIL_INTERVAL_MIN", defaultArrivalMailInterval)
	if minutes < 1 {
		minutes = defaultArrivalMailInterval
	}
	if minutes > 24*60 {
		minutes = 24 * 60
	}
	return time.Duration(minutes) * time.Minute
}

func smtpArrivalMailBackoff(err error) (time.Duration, bool) {
	if err == nil {
		return 0, false
	}
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "quota exceeded") || strings.Contains(msg, "daily sending quota") ||
		(strings.Contains(msg, "552") && strings.Contains(msg, "quota")) {
		return arrivalMailBackoffBase, true
	}
	if strings.HasPrefix(msg, "421") || strings.HasPrefix(msg, "450") || strings.HasPrefix(msg, "454") ||
		strings.Contains(msg, " 421 ") || strings.Contains(msg, " 450 ") || strings.Contains(msg, " 454 ") {
		return arrivalMailBackoffShort, true
	}
	return 0, false
}

func uniqueArrivalMailOrders(takes []arrivalMailTake) []arrivalMailOrder {
	seen := make(map[string]int, len(takes))
	orders := make([]arrivalMailOrder, 0, len(takes))
	for _, take := range takes {
		publicID := strings.TrimSpace(take.PublicID)
		if publicID == "" {
			continue
		}
		if index, ok := seen[publicID]; ok {
			orders[index].Delivered = take.Delivered
			orders[index].Quantity = take.Quantity
			continue
		}
		seen[publicID] = len(orders)
		orders = append(orders, arrivalMailOrder{
			PublicID:  publicID,
			Delivered: take.Delivered,
			Quantity:  take.Quantity,
		})
	}
	return orders
}

func formatArrivalMail(orders []arrivalMailOrder) (subject, body string) {
	if len(orders) == 0 {
		return "", ""
	}
	if len(orders) == 1 {
		order := orders[0]
		return "【BugTeam】提货已全部到货", fmt.Sprintf(
			"订单 %s 已全部到货（%d/%d）。\n请登录 BugTeam 客户控制台下载：https://bugteam.team/ （订单下载需登录）\nAPI：/api/customer/pickup/orders/%s/download?format=sub2\n\n— BugTeam 爆炸车 Team 补货运营台\n",
			order.PublicID, order.Delivered, order.Quantity, order.PublicID,
		)
	}
	var builder strings.Builder
	builder.WriteString(fmt.Sprintf("共 %d 单已全部到货：\n", len(orders)))
	for _, order := range orders {
		builder.WriteString(fmt.Sprintf("- %s  %d/%d\n", order.PublicID, order.Delivered, order.Quantity))
	}
	builder.WriteString("请登录 BugTeam 客户控制台下载：https://bugteam.team/ （订单下载需登录）\n\n— BugTeam 爆炸车 Team 补货运营台\n")
	return fmt.Sprintf("【BugTeam】提货到货汇总（%d 单）", len(orders)), builder.String()
}

func (repository *CustomerRepository) NotifyPickupArrivalEmails(ctx context.Context, now time.Time, mailer *SMTPMailer, limit int) (int, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil || mailer == nil || !mailer.Enabled() {
		return 0, nil
	}
	if !arrivalMailEnabled() {
		return 0, nil
	}
	if limit < 1 || limit > maxArrivalMailDigestCap {
		limit = defaultArrivalMailDigestCap
	}
	now = now.UTC()
	interval := arrivalMailRecipientInterval()
	emails, err := repository.listArrivalMailRecipients(ctx, now, interval, limit)
	if err != nil {
		return 0, err
	}
	sent := 0
	for _, email := range emails {
		takes, loadErr := repository.loadCompletedArrivalMailTakes(ctx, email)
		if loadErr != nil {
			return sent, loadErr
		}
		if len(takes) == 0 {
			continue
		}
		inCooldown, cooldownErr := repository.arrivalMailRecipientInCooldown(ctx, email, now, interval)
		if cooldownErr != nil {
			return sent, cooldownErr
		}
		if inCooldown {
			continue
		}
		orders := uniqueArrivalMailOrders(takes)
		subject, body := formatArrivalMail(orders)
		if subject == "" || body == "" {
			continue
		}
		if sendErr := mailer.Send(email, subject, body); sendErr != nil {
			log.Printf("arrival mail %s: %v", orders[0].PublicID, sendErr)
			if after, ok := smtpArrivalMailBackoff(sendErr); ok {
				return sent, arrivalMailBackoffError{after: after, err: sendErr}
			}
			continue
		}
		takeIDs := make([]string, 0, len(takes))
		for _, take := range takes {
			takeIDs = append(takeIDs, take.TakeID)
		}
		if _, markErr := repository.database.pool.Exec(ctx, `
			UPDATE customer_pickup_takes
			SET arrival_email_sent_at = $2
			WHERE id = ANY($1::uuid[])
			  AND arrival_email_sent_at IS NULL`, takeIDs, now); markErr != nil {
			return sent, markErr
		}
		sent++
	}
	return sent, nil
}

func (repository *CustomerRepository) listArrivalMailRecipients(ctx context.Context, now time.Time, interval time.Duration, limit int) ([]string, error) {
	rows, err := repository.database.pool.Query(ctx, `
		WITH pending AS (
			SELECT user_account.email_normalized AS email,
			       MIN(take.taken_at) AS oldest_take
			FROM customer_pickup_takes take
			JOIN customer_pickup_orders pickup ON pickup.id = take.pickup_order_id
			JOIN customer_users user_account ON user_account.id = pickup.requested_by_user_id
			WHERE take.arrival_email_sent_at IS NULL
			  AND pickup.state = 'completed'
			  AND user_account.email_normalized <> ''
			GROUP BY user_account.email_normalized
		)
		SELECT pending.email
		FROM pending
		WHERE NOT EXISTS (
			SELECT 1
			FROM customer_pickup_takes sent
			JOIN customer_pickup_orders pickup ON pickup.id = sent.pickup_order_id
			JOIN customer_users user_account ON user_account.id = pickup.requested_by_user_id
			WHERE user_account.email_normalized = pending.email
			  AND sent.arrival_email_sent_at IS NOT NULL
			  AND sent.arrival_email_sent_at > $1
		)
		ORDER BY pending.oldest_take, pending.email
		LIMIT $2`, now.Add(-interval), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	emails := make([]string, 0, limit)
	for rows.Next() {
		var email string
		if err := rows.Scan(&email); err != nil {
			return nil, err
		}
		email = strings.TrimSpace(email)
		if email == "" {
			continue
		}
		emails = append(emails, email)
	}
	return emails, rows.Err()
}

func (repository *CustomerRepository) loadCompletedArrivalMailTakes(ctx context.Context, email string) ([]arrivalMailTake, error) {
	rows, err := repository.database.pool.Query(ctx, `
		SELECT take.id::text, pickup.public_id, pickup.delivered_quantity, pickup.quantity
		FROM customer_pickup_takes take
		JOIN customer_pickup_orders pickup ON pickup.id = take.pickup_order_id
		JOIN customer_users user_account ON user_account.id = pickup.requested_by_user_id
		WHERE take.arrival_email_sent_at IS NULL
		  AND pickup.state = 'completed'
		  AND user_account.email_normalized = $1
		ORDER BY take.taken_at, pickup.public_id, take.wave_ordinal, take.id`, email)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	takes := make([]arrivalMailTake, 0)
	for rows.Next() {
		var take arrivalMailTake
		if err := rows.Scan(&take.TakeID, &take.PublicID, &take.Delivered, &take.Quantity); err != nil {
			return nil, err
		}
		takes = append(takes, take)
	}
	return takes, rows.Err()
}

func (repository *CustomerRepository) arrivalMailRecipientInCooldown(ctx context.Context, email string, now time.Time, interval time.Duration) (bool, error) {
	var lastSent *time.Time
	if err := repository.database.pool.QueryRow(ctx, `
		SELECT MAX(take.arrival_email_sent_at)
		FROM customer_pickup_takes take
		JOIN customer_pickup_orders pickup ON pickup.id = take.pickup_order_id
		JOIN customer_users user_account ON user_account.id = pickup.requested_by_user_id
		WHERE user_account.email_normalized = $1
		  AND take.arrival_email_sent_at IS NOT NULL`, email).Scan(&lastSent); err != nil {
		return false, err
	}
	if lastSent == nil {
		return false, nil
	}
	return now.Sub(lastSent.UTC()) < interval, nil
}

func (s *Server) runArrivalMailWorker() {
	if s == nil || s.workers() == nil || s.mailer == nil || !s.mailer.Enabled() {
		return
	}
	if !arrivalMailEnabled() {
		log.Printf("arrival mail worker: disabled")
		return
	}
	run := func() {
		if !arrivalMailEnabled() {
			return
		}
		if wait := s.arrivalMailBackoffRemaining(time.Now()); wait > 0 {
			return
		}
		ctx, cancel := context.WithTimeout(s.workerContext, 90*time.Second)
		defer cancel()
		sent, err := s.workers().NotifyPickupArrivalEmails(ctx, time.Now(), s.mailer, defaultArrivalMailDigestCap)
		var backoff arrivalMailBackoffError
		if errors.As(err, &backoff) {
			s.noteArrivalMailBackoff(time.Now(), backoff.after)
			log.Printf("arrival mail worker: backing off %s: %v", backoff.after, err)
			return
		}
		if err != nil {
			log.Printf("arrival mail worker: %v", err)
			return
		}
		if sent > 0 {
			s.clearArrivalMailBackoff()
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

func (s *Server) arrivalMailBackoffRemaining(now time.Time) time.Duration {
	if s == nil {
		return 0
	}
	s.arrivalMailMu.Lock()
	defer s.arrivalMailMu.Unlock()
	if s.arrivalMailBackoffUntil.IsZero() || !s.arrivalMailBackoffUntil.After(now) {
		return 0
	}
	return s.arrivalMailBackoffUntil.Sub(now)
}

func (s *Server) noteArrivalMailBackoff(now time.Time, base time.Duration) {
	if s == nil {
		return
	}
	if base <= 0 {
		base = arrivalMailBackoffBase
	}
	s.arrivalMailMu.Lock()
	defer s.arrivalMailMu.Unlock()
	s.arrivalMailBackoffLevel++
	delay := base
	for i := 1; i < s.arrivalMailBackoffLevel && delay < arrivalMailBackoffMax; i++ {
		delay *= 2
	}
	if delay > arrivalMailBackoffMax {
		delay = arrivalMailBackoffMax
	}
	s.arrivalMailBackoffUntil = now.Add(delay)
}

func (s *Server) clearArrivalMailBackoff() {
	if s == nil {
		return
	}
	s.arrivalMailMu.Lock()
	defer s.arrivalMailMu.Unlock()
	s.arrivalMailBackoffLevel = 0
	s.arrivalMailBackoffUntil = time.Time{}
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
