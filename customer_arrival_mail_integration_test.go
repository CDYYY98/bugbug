package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

type recordedArrivalMail struct {
	To      string
	Subject string
	Body    string
}

func TestNotifyPickupArrivalEmailsCompletedDigestAndCooldown(t *testing.T) {
	repository, database := openArrivalMailTestRepo(t)
	ctx := context.Background()
	now := time.Date(2026, 8, 16, 2, 0, 0, 0, time.UTC)
	t.Setenv("CODEXFLOW_ARRIVAL_MAIL_ENABLED", "1")
	t.Setenv("CODEXFLOW_ARRIVAL_MAIL_INTERVAL_MIN", "30")

	owner := createArrivalMailCustomer(t, repository, "arrival-owner@example.test", "Arrival Owner", now)
	other := createArrivalMailCustomer(t, repository, "arrival-other@example.test", "Arrival Other", now)
	productID := upsertArrivalMailProduct(t, repository, database, "arrival-mail-sub2", now)

	partialOrder := insertArrivalMailOrder(t, database, owner, productID, "cus_partial_wave", "partial", 2, 1, now)
	insertArrivalMailTake(t, database, owner, partialOrder, 1, now)

	completedA := insertArrivalMailOrder(t, database, owner, productID, "cus_done_a", "completed", 3, 3, now)
	insertArrivalMailTake(t, database, owner, completedA, 1, now)
	insertArrivalMailTake(t, database, owner, completedA, 2, now.Add(time.Minute))

	completedB := insertArrivalMailOrder(t, database, owner, productID, "cus_done_b", "completed", 1, 1, now.Add(2*time.Minute))
	insertArrivalMailTake(t, database, owner, completedB, 1, now.Add(2*time.Minute))

	otherOrder := insertArrivalMailOrder(t, database, other, productID, "cus_other_done", "completed", 1, 1, now)
	insertArrivalMailTake(t, database, other, otherOrder, 1, now)

	var sent []recordedArrivalMail
	mailer := newTestSMTPMailer(func(to, subject, body string) error {
		sent = append(sent, recordedArrivalMail{To: to, Subject: subject, Body: body})
		return nil
	})

	count, err := repository.NotifyPickupArrivalEmails(ctx, now, mailer, 10)
	if err != nil {
		t.Fatal(err)
	}
	if count != 2 || len(sent) != 2 {
		t.Fatalf("first round sent=%d records=%d", count, len(sent))
	}
	ownerMail, otherMail := splitArrivalMails(sent)
	if ownerMail.Subject != "【BugTeam】提货到货汇总（2 单）" {
		t.Fatalf("owner subject = %q", ownerMail.Subject)
	}
	if !strings.Contains(ownerMail.Body, "cus_done_a") || !strings.Contains(ownerMail.Body, "cus_done_b") || strings.Contains(ownerMail.Body, "cus_partial_wave") {
		t.Fatalf("owner body leaked partial or missed completed: %q", ownerMail.Body)
	}
	if otherMail.Subject != "【BugTeam】提货已全部到货" || !strings.Contains(otherMail.Body, "cus_other_done") {
		t.Fatalf("other mail = %#v", otherMail)
	}
	assertArrivalMailSent(t, database, []string{completedA, completedB, otherOrder}, true)
	assertArrivalMailSent(t, database, []string{partialOrder}, false)

	if _, err := database.pool.Exec(ctx, `UPDATE customer_pickup_orders SET state='completed', delivered_quantity=2, outstanding_quantity=0, completed_at=$2 WHERE id=$1`, partialOrder, now.Add(5*time.Minute)); err != nil {
		t.Fatal(err)
	}
	sent = sent[:0]
	count, err = repository.NotifyPickupArrivalEmails(ctx, now.Add(10*time.Minute), mailer, 10)
	if err != nil {
		t.Fatal(err)
	}
	if count != 0 || len(sent) != 0 {
		t.Fatalf("cooldown should hold owner mail, sent=%d records=%d", count, len(sent))
	}
	assertArrivalMailSent(t, database, []string{partialOrder}, false)

	count, err = repository.NotifyPickupArrivalEmails(ctx, now.Add(31*time.Minute), mailer, 10)
	if err != nil {
		t.Fatal(err)
	}
	if count != 1 || len(sent) != 1 {
		t.Fatalf("after cooldown sent=%d records=%d", count, len(sent))
	}
	if sent[0].To != owner.Email || sent[0].Subject != "【BugTeam】提货已全部到货" || !strings.Contains(sent[0].Body, "cus_partial_wave") {
		t.Fatalf("post-complete mail = %#v", sent[0])
	}
	assertArrivalMailSent(t, database, []string{partialOrder}, true)
}

func TestNotifyPickupArrivalEmailsSkipsPartialAndFailedSend(t *testing.T) {
	repository, database := openArrivalMailTestRepo(t)
	ctx := context.Background()
	now := time.Date(2026, 8, 16, 3, 0, 0, 0, time.UTC)
	t.Setenv("CODEXFLOW_ARRIVAL_MAIL_ENABLED", "1")
	t.Setenv("CODEXFLOW_ARRIVAL_MAIL_INTERVAL_MIN", "30")

	owner := createArrivalMailCustomer(t, repository, "arrival-fail@example.test", "Arrival Fail", now)
	productID := upsertArrivalMailProduct(t, repository, database, "arrival-mail-fail-sub2", now)
	partial := insertArrivalMailOrder(t, database, owner, productID, "cus_still_partial", "partial", 5, 2, now)
	insertArrivalMailTake(t, database, owner, partial, 1, now)
	completed := insertArrivalMailOrder(t, database, owner, productID, "cus_fail_send", "completed", 1, 1, now)
	insertArrivalMailTake(t, database, owner, completed, 1, now)

	mailer := newTestSMTPMailer(func(to, subject, body string) error {
		return errors.New("smtp 421 Service not available")
	})
	count, err := repository.NotifyPickupArrivalEmails(ctx, now, mailer, 10)
	var backoff arrivalMailBackoffError
	if count != 0 || !errors.As(err, &backoff) || backoff.after != arrivalMailBackoffShort {
		t.Fatalf("quota/throttle result count=%d err=%v", count, err)
	}
	assertArrivalMailSent(t, database, []string{partial, completed}, false)

	disabled := newTestSMTPMailer(func(to, subject, body string) error {
		t.Fatal("disabled arrival mail must not send")
		return nil
	})
	t.Setenv("CODEXFLOW_ARRIVAL_MAIL_ENABLED", "0")
	count, err = repository.NotifyPickupArrivalEmails(ctx, now, disabled, 10)
	if err != nil || count != 0 {
		t.Fatalf("disabled send count=%d err=%v", count, err)
	}
	assertArrivalMailSent(t, database, []string{completed}, false)
}

func TestNotifyPickupArrivalEmailsTransientFailureDoesNotMark(t *testing.T) {
	repository, database := openArrivalMailTestRepo(t)
	ctx := context.Background()
	now := time.Date(2026, 8, 16, 4, 0, 0, 0, time.UTC)
	t.Setenv("CODEXFLOW_ARRIVAL_MAIL_ENABLED", "1")
	t.Setenv("CODEXFLOW_ARRIVAL_MAIL_INTERVAL_MIN", "30")

	owner := createArrivalMailCustomer(t, repository, "arrival-retry@example.test", "Arrival Retry", now)
	productID := upsertArrivalMailProduct(t, repository, database, "arrival-mail-retry-sub2", now)
	orderID := insertArrivalMailOrder(t, database, owner, productID, "cus_retry_once", "completed", 1, 1, now)
	insertArrivalMailTake(t, database, owner, orderID, 1, now)

	attempts := 0
	mailer := newTestSMTPMailer(func(to, subject, body string) error {
		attempts++
		if attempts == 1 {
			return errors.New("dial tcp: i/o timeout")
		}
		return nil
	})
	count, err := repository.NotifyPickupArrivalEmails(ctx, now, mailer, 10)
	if err != nil || count != 0 {
		t.Fatalf("timeout round count=%d err=%v", count, err)
	}
	assertArrivalMailSent(t, database, []string{orderID}, false)

	count, err = repository.NotifyPickupArrivalEmails(ctx, now.Add(time.Minute), mailer, 10)
	if err != nil || count != 1 || attempts != 2 {
		t.Fatalf("retry round count=%d attempts=%d err=%v", count, attempts, err)
	}
	assertArrivalMailSent(t, database, []string{orderID}, true)
}

func openArrivalMailTestRepo(t *testing.T) (*CustomerRepository, *SupplyPostgres) {
	t.Helper()
	databaseURL := os.Getenv("CODEXFLOW_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("CODEXFLOW_TEST_DATABASE_URL is not configured")
	}
	ctx := context.Background()
	database, err := OpenSupplyPostgres(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(database.Close)
	if err := database.ApplyMigrations(ctx); err != nil {
		t.Fatal(err)
	}
	resetCustomerTestData(t, database)
	resetSupplyTestData(t, database)
	t.Cleanup(func() {
		resetCustomerTestData(t, database)
		resetSupplyTestData(t, database)
	})
	return NewCustomerRepository(database), database
}

func createArrivalMailCustomer(t *testing.T, repository *CustomerRepository, email, name string, now time.Time) CustomerPrincipal {
	t.Helper()
	principal, err := repository.CreateCustomer(context.Background(), CreateCustomerInput{
		OrganizationName: name,
		Email:            email,
		DisplayName:      name,
		Password:         "correct-horse-battery-staple",
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	return principal
}

func upsertArrivalMailProduct(t *testing.T, repository *CustomerRepository, database *SupplyPostgres, code string, now time.Time) string {
	t.Helper()
	if _, err := repository.UpsertProduct(context.Background(), AdminProductInput{
		Code: code, Name: "Arrival Mail Sub2", FulfillmentKind: "sub2_bundle_v1",
		PriceFen: 500, BillingBaseSeconds: 3600, Enabled: true,
	}, now); err != nil {
		t.Fatal(err)
	}
	var productID string
	if err := database.pool.QueryRow(context.Background(), `SELECT id::text FROM customer_products WHERE code=$1`, code).Scan(&productID); err != nil {
		t.Fatal(err)
	}
	return productID
}

func insertArrivalMailOrder(t *testing.T, database *SupplyPostgres, principal CustomerPrincipal, productID, publicID, state string, quantity, delivered int, now time.Time) string {
	t.Helper()
	orderID, err := newSupplyID()
	if err != nil {
		t.Fatal(err)
	}
	outstanding := quantity - delivered
	if outstanding < 0 {
		t.Fatalf("delivered %d exceeds quantity %d", delivered, quantity)
	}
	var completedAt any
	if state == "completed" {
		completedAt = now.UTC()
	}
	sum := sha256.Sum256([]byte(publicID + ":" + principal.OrganizationID))
	if _, err := database.pool.Exec(context.Background(), `
		INSERT INTO customer_pickup_orders(
			id, public_id, organization_id, product_id, quantity, unit_price_fen, quoted_total_fen,
			state, idempotency_key_sha256, created_at, updated_at, completed_at,
			requested_by_user_id, reservation_expires_at, delivered_quantity, outstanding_quantity)
		VALUES ($1,$2,$3,$4,$5,500,500,$6,$7,$8,$8,$9,$10,$11,$12,$13)`,
		orderID, publicID, principal.OrganizationID, productID, quantity, state,
		hex.EncodeToString(sum[:]), now.UTC(), completedAt, principal.UserID,
		now.UTC().Add(time.Hour), delivered, outstanding); err != nil {
		t.Fatal(err)
	}
	return orderID
}

func insertArrivalMailTake(t *testing.T, database *SupplyPostgres, principal CustomerPrincipal, orderID string, wave int, takenAt time.Time) {
	t.Helper()
	takeID, err := newSupplyID()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.pool.Exec(context.Background(), `
		INSERT INTO customer_pickup_takes(id, pickup_order_id, user_id, taken_at, wave_ordinal, artifact_json)
		VALUES ($1,$2,$3,$4,$5,'{}'::jsonb)`, takeID, orderID, principal.UserID, takenAt.UTC(), wave); err != nil {
		t.Fatal(err)
	}
}

func assertArrivalMailSent(t *testing.T, database *SupplyPostgres, orderIDs []string, wantSent bool) {
	t.Helper()
	var unsent int
	if err := database.pool.QueryRow(context.Background(), `
		SELECT count(*)
		FROM customer_pickup_takes
		WHERE pickup_order_id = ANY($1::uuid[])
		  AND arrival_email_sent_at IS NULL`, orderIDs).Scan(&unsent); err != nil {
		t.Fatal(err)
	}
	if wantSent && unsent != 0 {
		t.Fatalf("expected all takes mailed, unsent=%d orders=%v", unsent, orderIDs)
	}
	if !wantSent && unsent == 0 {
		t.Fatalf("expected takes to stay unsent, orders=%v", orderIDs)
	}
}

func splitArrivalMails(sent []recordedArrivalMail) (owner, other recordedArrivalMail) {
	for _, mail := range sent {
		switch mail.To {
		case "arrival-owner@example.test":
			owner = mail
		case "arrival-other@example.test":
			other = mail
		}
	}
	return owner, other
}
