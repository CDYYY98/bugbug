package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const defaultAgentOrderPageSize = 20

const agentOrderLookupBaseFrom = `
		FROM customer_pickup_orders pickup
		JOIN customer_products product ON product.id=pickup.product_id
		JOIN customer_organizations org ON org.id=pickup.organization_id`

const agentOrderLookupOwnerJoin = `
		LEFT JOIN LATERAL (
			SELECT login_normalized, email_normalized FROM customer_users
			WHERE organization_id = org.id AND role_code='customer_owner'
			ORDER BY created_at LIMIT 1
		) u ON TRUE`

const agentOrderLookupSelectColumns = `
		SELECT pickup.id::text, pickup.public_id, product.code, product.name,
			pickup.quantity, pickup.quoted_total_fen, pickup.state,
			pickup.created_at, pickup.reservation_expires_at,
			COALESCE(pickup.charged_fen,0), COALESCE(pickup.released_fen,0), pickup.completed_at,
			COALESCE(pickup.source, 'manual'), COALESCE(pickup.delivered_quantity, 0),
			COALESCE(pickup.outstanding_quantity, pickup.quantity),
			pickup.unit_price_fen, pickup.catalog_unit_price_fen, pickup.rate_snapshot::float8,
			COALESCE(org.uid, 0), COALESCE(u.login_normalized,''), COALESCE(u.email_normalized,''), org.display_name`

type AgentOrderLookupQuery struct {
	OrderID  string
	UID      *int64
	Page     int
	PageSize int
}

type AgentPickupOrderView struct {
	OrderID               string                    `json:"order_id"`
	Product               string                    `json:"product"`
	ProductName           string                    `json:"product_name"`
	Quantity              int                       `json:"quantity"`
	Source                string                    `json:"source"`
	State                 string                    `json:"state"`
	HubPushState          string                    `json:"hub_push_state,omitempty"`
	QuotedTotalFen        int64                     `json:"quoted_total_fen"`
	ChargedFen            int64                     `json:"charged_fen"`
	ReleasedFen           int64                     `json:"released_fen"`
	CreatedAt             time.Time                 `json:"created_at"`
	CompletedAt           *time.Time                `json:"completed_at,omitempty"`
	ReservationExpiresAt  time.Time                 `json:"reservation_expires_at"`
	DeliveredQuantity     int                       `json:"delivered_quantity"`
	OutstandingQuantity   int                       `json:"outstanding_quantity"`
	HubPushSummaries      []CustomerHubPushSummary  `json:"hub_push_summaries"`
	AftercareSummary      CustomerAftercareSummary  `json:"aftercare_summary"`
	AftercareTargets      []CustomerAftercareTarget `json:"aftercare_targets"`
	OwnerUID              int64                     `json:"owner_uid"`
	OwnerAccount          string                    `json:"owner_account"`
	OwnerOrganizationName string                    `json:"owner_organization_name"`
	AccountEmails         []string                  `json:"account_emails"`
	HasJSONFile           bool                      `json:"has_json_file"`
	CanRefund             bool                      `json:"can_refund"`
	RateSnapshot          *float64                  `json:"rate_snapshot"`
	CatalogUnitPriceFen   *int64                    `json:"catalog_unit_price_fen"`
	UnitPriceFen          int64                     `json:"unit_price_fen"`
}

type AgentPickupOrderListResponse struct {
	CanLookupAllOrders bool                   `json:"can_lookup_all_orders"`
	Orders             []AgentPickupOrderView `json:"orders"`
	Page               int                    `json:"page"`
	PageSize           int                    `json:"page_size"`
	Total              int64                  `json:"total"`
	LastPage           int                    `json:"last_page"`
}

func agentCanLookupAllPickupOrders(isSiteAdmin, allowOrderLookup bool) bool {
	return isSiteAdmin || allowOrderLookup
}

func redactAgentHubPushSummaries(summaries []CustomerHubPushSummary) []CustomerHubPushSummary {
	if len(summaries) == 0 {
		return []CustomerHubPushSummary{}
	}
	out := make([]CustomerHubPushSummary, len(summaries))
	for index, summary := range summaries {
		summary.JobError = ""
		out[index] = summary
	}
	return out
}

func redactAgentAftercareTargets(targets []CustomerAftercareTarget) []CustomerAftercareTarget {
	if targets == nil {
		return []CustomerAftercareTarget{}
	}
	return targets
}

func agentOwnerDisplayAccount(login, email string) string {
	login = strings.TrimSpace(login)
	email = strings.TrimSpace(strings.ToLower(email))
	if email != "" && !strings.HasSuffix(email, "@customer.invalid") {
		return email
	}
	if login != "" {
		return login
	}
	return email
}

func agentOrderCanRefund(state string) bool {
	switch state {
	case "waiting_inventory", "ready", "partial":
		return true
	default:
		return false
	}
}

func normalizeAgentOrderLookupQuery(query AgentOrderLookupQuery) (AgentOrderLookupQuery, error) {
	if query.Page == 0 {
		query.Page = 1
	}
	if query.PageSize == 0 {
		query.PageSize = defaultAgentOrderPageSize
	}
	if query.Page < 1 || query.PageSize < 1 || query.PageSize > maxAgentPageSize {
		return query, ErrAgentListQueryInvalid
	}
	query.OrderID = strings.TrimSpace(query.OrderID)
	if query.OrderID != "" && !validCustomerOrderPublicID(query.OrderID) {
		return query, ErrAgentOrderIDInvalid
	}
	if query.UID != nil && *query.UID < 1001 {
		return query, ErrAgentListQueryInvalid
	}
	return query, nil
}

func parseAgentOrderLookupQuery(r *http.Request) (AgentOrderLookupQuery, error) {
	query := AgentOrderLookupQuery{Page: 1, PageSize: defaultAgentOrderPageSize}
	if raw := strings.TrimSpace(r.URL.Query().Get("page")); raw != "" {
		page, err := strconv.Atoi(raw)
		if err != nil || page < 1 {
			return query, ErrAgentListQueryInvalid
		}
		query.Page = page
	}
	if raw := strings.TrimSpace(r.URL.Query().Get("page_size")); raw != "" {
		size, err := strconv.Atoi(raw)
		if err != nil || size < 1 {
			return query, ErrAgentListQueryInvalid
		}
		query.PageSize = size
	}
	query.OrderID = strings.TrimSpace(r.URL.Query().Get("order_id"))
	if raw := strings.TrimSpace(r.URL.Query().Get("uid")); raw != "" {
		uid, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || uid < 1001 {
			return query, ErrAgentListQueryInvalid
		}
		query.UID = &uid
	}
	return normalizeAgentOrderLookupQuery(query)
}

func parseAuthorizedAgentOrderLookupQuery(canLookup bool, r *http.Request) (AgentOrderLookupQuery, error) {
	if !canLookup {
		return AgentOrderLookupQuery{}, ErrAgentOrderLookupForbidden
	}
	return parseAgentOrderLookupQuery(r)
}

func agentOrderLookupListWindow(query AgentOrderLookupQuery) (page int, limit, offset int64, ok bool) {
	if query.OrderID != "" {
		return 1, 1, 0, true
	}
	if query.Page < 1 || query.PageSize < 1 {
		return query.Page, 0, 0, false
	}
	pageMinusOne := int64(query.Page - 1)
	pageSize := int64(query.PageSize)
	if pageMinusOne > 0 && pageSize > math.MaxInt64/pageMinusOne {
		return query.Page, pageSize, 0, false
	}
	return query.Page, pageSize, pageMinusOne * pageSize, true
}

func agentOrderLookupFilter(query AgentOrderLookupQuery) (string, []any) {
	where := []string{"TRUE"}
	args := []any{}
	if query.OrderID != "" {
		args = append(args, query.OrderID)
		where = append(where, fmt.Sprintf("pickup.public_id=$%d", len(args)))
	}
	if query.UID != nil {
		args = append(args, *query.UID)
		where = append(where, fmt.Sprintf("org.uid=$%d", len(args)))
	}
	return strings.Join(where, " AND "), args
}

func (repository *CustomerRepository) ListAgentPickupOrders(ctx context.Context, principal CustomerPrincipal, query AgentOrderLookupQuery) (AgentPickupOrderListResponse, error) {
	var out AgentPickupOrderListResponse
	out.Orders = make([]AgentPickupOrderView, 0)
	out.LastPage = 1
	if !agentSystemEnabled() {
		return out, ErrAgentDisabled
	}
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return out, errors.New("customer repository is not initialized")
	}
	meta, err := repository.LoadOrganizationAgentPortalMeta(ctx, principal.OrganizationID)
	if err != nil {
		return out, err
	}
	out.CanLookupAllOrders = meta.CanLookupAllOrders
	if !meta.CanLookupAllOrders {
		return out, ErrAgentOrderLookupForbidden
	}
	query, err = normalizeAgentOrderLookupQuery(query)
	if err != nil {
		return out, err
	}
	out.Page = query.Page
	out.PageSize = query.PageSize

	filterSQL, args := agentOrderLookupFilter(query)
	page, limit, offset, windowOK := agentOrderLookupListWindow(query)
	out.Page = page
	if query.OrderID != "" {
		out.LastPage = 1
		views, err := repository.queryAgentPickupOrderViews(ctx, filterSQL, args, limit, offset)
		if err != nil {
			return out, err
		}
		if len(views) == 0 {
			return out, ErrPickupNotFound
		}
		out.Total = 1
		out.Orders = views
		return out, nil
	}

	countSQL := `SELECT COUNT(*) ` + agentOrderLookupBaseFrom + ` WHERE ` + filterSQL
	if err := repository.database.pool.QueryRow(ctx, countSQL, args...).Scan(&out.Total); err != nil {
		return out, err
	}
	out.LastPage = agentListLastPage(out.Total, query.PageSize)
	if out.Total == 0 || !windowOK {
		return out, nil
	}

	views, err := repository.queryAgentPickupOrderViews(ctx, filterSQL, args, limit, offset)
	if err != nil {
		return out, err
	}
	out.Orders = views
	return out, nil
}

func (repository *CustomerRepository) queryAgentPickupOrderViews(ctx context.Context, filterSQL string, args []any, limit, offset int64) ([]AgentPickupOrderView, error) {
	listArgs := append(append([]any{}, args...), limit, offset)
	listSQL := agentOrderLookupSelectColumns + agentOrderLookupBaseFrom + agentOrderLookupOwnerJoin + `
		WHERE ` + filterSQL + `
		ORDER BY pickup.created_at DESC, pickup.public_id DESC
		LIMIT $` + strconv.Itoa(len(args)+1) + ` OFFSET $` + strconv.Itoa(len(args)+2)
	rows, err := repository.database.pool.Query(ctx, listSQL, listArgs...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	type scannedRow struct {
		pickup              CustomerPickupOrder
		view                AgentPickupOrderView
		catalogUnitPriceFen sql.NullInt64
		rateSnapshot        sql.NullFloat64
		completedAt         sql.NullTime
	}
	scanned := make([]scannedRow, 0)
	hydrated := make([]CustomerPickupOrder, 0)
	for rows.Next() {
		var row scannedRow
		var ownerLogin, ownerEmail string
		if err := rows.Scan(
			&row.pickup.InternalID, &row.view.OrderID, &row.view.Product, &row.view.ProductName,
			&row.view.Quantity, &row.view.QuotedTotalFen, &row.view.State,
			&row.view.CreatedAt, &row.view.ReservationExpiresAt,
			&row.view.ChargedFen, &row.view.ReleasedFen, &row.completedAt,
			&row.view.Source, &row.view.DeliveredQuantity, &row.view.OutstandingQuantity,
			&row.view.UnitPriceFen, &row.catalogUnitPriceFen, &row.rateSnapshot,
			&row.view.OwnerUID, &ownerLogin, &ownerEmail, &row.view.OwnerOrganizationName,
		); err != nil {
			return nil, err
		}
		row.view.OwnerAccount = agentOwnerDisplayAccount(ownerLogin, ownerEmail)
		if row.completedAt.Valid {
			completed := row.completedAt.Time
			row.view.CompletedAt = &completed
		}
		if row.catalogUnitPriceFen.Valid {
			catalog := row.catalogUnitPriceFen.Int64
			row.view.CatalogUnitPriceFen = &catalog
		}
		if row.rateSnapshot.Valid {
			rate := row.rateSnapshot.Float64
			row.view.RateSnapshot = &rate
		}
		row.pickup.PublicID = row.view.OrderID
		scanned = append(scanned, row)
		hydrated = append(hydrated, row.pickup)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := repository.hydratePickupOrderStatus(ctx, hydrated); err != nil {
		return nil, err
	}
	out := make([]AgentPickupOrderView, 0, len(scanned))
	for index := range scanned {
		if index < len(hydrated) {
			scanned[index].view.HubPushState = hydrated[index].HubPushState
			scanned[index].view.HubPushSummaries = redactAgentHubPushSummaries(hydrated[index].HubPushSummaries)
			scanned[index].view.AftercareSummary = hydrated[index].AftercareSummary
			scanned[index].view.AftercareTargets = redactAgentAftercareTargets(hydrated[index].AftercareTargets)
		}
		if scanned[index].view.HubPushSummaries == nil {
			scanned[index].view.HubPushSummaries = []CustomerHubPushSummary{}
		}
		if scanned[index].view.AftercareTargets == nil {
			scanned[index].view.AftercareTargets = []CustomerAftercareTarget{}
		}
		if scanned[index].view.AccountEmails == nil {
			scanned[index].view.AccountEmails = []string{}
		}
		scanned[index].view.HasJSONFile = false
		scanned[index].view.CanRefund = agentOrderCanRefund(scanned[index].view.State)
		out = append(out, scanned[index].view)
	}
	if len(out) == 1 {
		emails, hasJSON := repository.agentDeliveredArtifactPreview(ctx, scanned[0].pickup.InternalID)
		out[0].AccountEmails = emails
		out[0].HasJSONFile = hasJSON
	}
	return out, nil
}

func writeAgentOrderLookupError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrAgentOrderLookupForbidden), errors.Is(err, ErrAgentForbidden):
		writeErrorContract(w, errors.New("无权查询全站订单"), http.StatusForbidden, "agent_order_lookup_forbidden", "", nil)
	case errors.Is(err, ErrAgentOrderIDInvalid):
		writeFieldError(w, errors.New("订单号无效"), http.StatusBadRequest, "invalid_order_id", "order_id")
	case errors.Is(err, ErrAgentListQueryInvalid):
		writeError(w, errors.New("分页或查询参数无效"), http.StatusBadRequest)
	case errors.Is(err, ErrPickupNotFound):
		writeError(w, errors.New("订单不存在"), http.StatusNotFound)
	case errors.Is(err, ErrAgentOrderRefundUnavailable):
		writeError(w, errors.New("已交付完成或当前状态不能退款"), http.StatusConflict)
	case errors.Is(err, ErrPickupNotReady):
		writeError(w, errors.New("订单尚未交付，暂不可下载"), http.StatusConflict)
	case errors.Is(err, ErrPickupArtifact), errors.Is(err, ErrPickupPushUnsupported):
		writeError(w, errors.New("该订单没有可用的 JSON 文件"), http.StatusUnprocessableEntity)
	case errors.Is(err, ErrAgentDisabled):
		writeError(w, errors.New("代理功能未启用"), http.StatusServiceUnavailable)
	default:
		writeError(w, errors.New("无法查询订单"), http.StatusServiceUnavailable)
	}
}

func agentPickupOrderViewHasForbiddenJSON(payload []byte) []string {
	text := strings.ToLower(string(payload))
	forbidden := []string{`"download"`, `"artifact"`, `"token"`, `"job_error"`, `"internal_id"`, `"organization_id"`}
	found := make([]string, 0)
	for _, key := range forbidden {
		if strings.Contains(text, key) {
			found = append(found, key)
		}
	}
	return found
}
