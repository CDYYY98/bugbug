package main

import (
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

type customerOrderQueryError struct {
	Code    string
	Field   string
	Message string
}

func parseCustomerOrderIntQuery(query url.Values, name string, fallback, minimum, maximum int, code string) (int, *customerOrderQueryError) {
	values, exists := query[name]
	if !exists {
		return fallback, nil
	}
	if len(values) != 1 || !isUnsignedDecimal(values[0]) {
		return 0, &customerOrderQueryError{Code: code, Field: name, Message: name + " 参数无效"}
	}
	parsed, err := strconv.ParseInt(values[0], 10, 32)
	if err != nil || parsed < int64(minimum) || parsed > int64(maximum) {
		return 0, &customerOrderQueryError{Code: code, Field: name, Message: name + " 参数无效"}
	}
	return int(parsed), nil
}

func isUnsignedDecimal(value string) bool {
	if value == "" {
		return false
	}
	for _, char := range value {
		if char < '0' || char > '9' {
			return false
		}
	}
	return true
}

func parseCustomerOrderFlagQuery(query url.Values, name, code string) (bool, *customerOrderQueryError) {
	values, exists := query[name]
	if !exists {
		return false, nil
	}
	if len(values) != 1 || (values[0] != "0" && values[0] != "1") {
		return false, &customerOrderQueryError{Code: code, Field: name, Message: name + " 参数无效"}
	}
	return values[0] == "1", nil
}

func parseCustomerOrderSnapshot(query url.Values) (*int64, *customerOrderQueryError) {
	values, exists := query["snapshot"]
	if !exists {
		return nil, nil
	}
	if len(values) != 1 || !isUnsignedDecimal(values[0]) {
		return nil, &customerOrderQueryError{Code: "invalid_order_snapshot", Field: "snapshot", Message: "snapshot 参数无效"}
	}
	parsed, err := strconv.ParseInt(values[0], 10, 64)
	if err != nil || parsed < 0 {
		return nil, &customerOrderQueryError{Code: "invalid_order_snapshot", Field: "snapshot", Message: "snapshot 参数无效"}
	}
	return &parsed, nil
}

func parseCustomerOrderCursor(query url.Values) (string, *customerOrderQueryError) {
	values, exists := query["cursor"]
	if !exists {
		return "", nil
	}
	if len(values) != 1 {
		return "", &customerOrderQueryError{Code: "invalid_order_cursor", Field: "cursor", Message: "cursor 参数无效"}
	}
	cursor := values[0]
	if cursor == "" {
		return "", nil
	}
	if cursor != strings.TrimSpace(cursor) {
		return "", &customerOrderQueryError{Code: "invalid_order_cursor", Field: "cursor", Message: "cursor 参数无效"}
	}
	if _, _, valid := parseCreatedCursor(cursor); !valid {
		return "", &customerOrderQueryError{Code: "invalid_order_cursor", Field: "cursor", Message: "cursor 参数无效"}
	}
	return cursor, nil
}

func validCustomerOrderPublicID(value string) bool {
	if len(value) != 20 || !strings.HasPrefix(value, "cus_") {
		return false
	}
	for _, char := range value[4:] {
		if (char >= 'a' && char <= 'z') || (char >= '0' && char <= '9') || char == '-' || char == '_' {
			continue
		}
		return false
	}
	return true
}

func parseCustomerOrderStatusIDs(query url.Values) ([]string, *customerOrderQueryError) {
	values, exists := query["ids"]
	if !exists || len(values) != 1 || strings.TrimSpace(values[0]) == "" {
		return nil, &customerOrderQueryError{Code: "invalid_order_ids", Field: "ids", Message: "ids 参数无效"}
	}
	parts := strings.Split(values[0], ",")
	if len(parts) > 50 {
		return nil, &customerOrderQueryError{Code: "invalid_order_ids", Field: "ids", Message: "ids 最多包含 50 个订单号"}
	}
	ids := make([]string, 0, len(parts))
	seen := make(map[string]struct{}, len(parts))
	for _, part := range parts {
		id := strings.TrimSpace(part)
		if !validCustomerOrderPublicID(id) {
			return nil, &customerOrderQueryError{Code: "invalid_order_ids", Field: "ids", Message: "ids 包含无效订单号"}
		}
		if _, exists := seen[id]; exists {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return nil, &customerOrderQueryError{Code: "invalid_order_ids", Field: "ids", Message: "ids 参数无效"}
	}
	return ids, nil
}

func writeCustomerOrderQueryError(w http.ResponseWriter, queryErr *customerOrderQueryError) {
	writeFieldError(w, errors.New(queryErr.Message), http.StatusBadRequest, queryErr.Code, queryErr.Field)
}

func writeCustomerOrderPageOutOfRange(w http.ResponseWriter, totalPages int) {
	writeJSON(w, map[string]any{
		"error":       "订单页码超出范围",
		"code":        "order_page_out_of_range",
		"status":      http.StatusBadRequest,
		"fields":      []string{"page"},
		"field":       "page",
		"total_pages": totalPages,
	}, http.StatusBadRequest)
}

func (s *Server) customerListOrderHistory(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requireCustomerSession(w, r)
	if !ok {
		return
	}
	page, queryErr := parseCustomerOrderIntQuery(r.URL.Query(), "page", 1, 1, int(^uint32(0)>>1), "invalid_order_page")
	if queryErr != nil {
		writeCustomerOrderQueryError(w, queryErr)
		return
	}
	pageSize, queryErr := parseCustomerOrderIntQuery(r.URL.Query(), "page_size", 20, 1, 100, "invalid_order_page_size")
	if queryErr != nil {
		writeCustomerOrderQueryError(w, queryErr)
		return
	}
	snapshot, queryErr := parseCustomerOrderSnapshot(r.URL.Query())
	if queryErr != nil {
		writeCustomerOrderQueryError(w, queryErr)
		return
	}
	downloadableOnly, queryErr := parseCustomerOrderFlagQuery(r.URL.Query(), "downloadable", "invalid_order_downloadable")
	if queryErr != nil {
		writeCustomerOrderQueryError(w, queryErr)
		return
	}
	result, err := s.customers.listCustomerOrderHistory(r.Context(), principal, customerOrderHistoryQuery{
		Page: page, PageSize: pageSize, Snapshot: snapshot, DownloadableOnly: downloadableOnly,
	})
	var pageErr *CustomerOrderPageOutOfRangeError
	switch {
	case errors.As(err, &pageErr):
		writeCustomerOrderPageOutOfRange(w, pageErr.TotalPages)
	case errors.Is(err, ErrOrderSnapshotOutOfRange):
		writeFieldError(w, errors.New("snapshot 参数无效"), http.StatusBadRequest, "invalid_order_snapshot", "snapshot")
	case err != nil:
		writeError(w, errors.New("订单历史暂不可用"), http.StatusServiceUnavailable)
	default:
		writeJSON(w, result, http.StatusOK)
	}
}

func (s *Server) customerListAttentionOrders(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requireCustomerSession(w, r)
	if !ok {
		return
	}
	page, queryErr := parseCustomerOrderIntQuery(r.URL.Query(), "page", 1, 1, int(^uint32(0)>>1), "invalid_order_page")
	if queryErr != nil {
		writeCustomerOrderQueryError(w, queryErr)
		return
	}
	pageSize, queryErr := parseCustomerOrderIntQuery(r.URL.Query(), "page_size", 5, 1, 100, "invalid_order_page_size")
	if queryErr != nil {
		writeCustomerOrderQueryError(w, queryErr)
		return
	}
	result, err := s.customers.ListAttentionPickupOrders(r.Context(), principal, page, pageSize)
	var pageErr *CustomerOrderPageOutOfRangeError
	switch {
	case errors.As(err, &pageErr):
		writeCustomerOrderPageOutOfRange(w, pageErr.TotalPages)
	case err != nil:
		writeError(w, errors.New("待处理订单暂不可用"), http.StatusServiceUnavailable)
	default:
		writeJSON(w, result, http.StatusOK)
	}
}

func (s *Server) customerPickupOrderStatuses(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requireCustomerSession(w, r)
	if !ok {
		return
	}
	ids, queryErr := parseCustomerOrderStatusIDs(r.URL.Query())
	if queryErr != nil {
		writeCustomerOrderQueryError(w, queryErr)
		return
	}
	result, err := s.customers.PickupOrderStatuses(r.Context(), principal, ids)
	if errors.Is(err, ErrPickupNotFound) {
		writeFieldError(w, errors.New("订单不存在"), http.StatusNotFound, "order_not_found", "ids")
		return
	}
	if err != nil {
		writeError(w, errors.New("订单状态暂不可用"), http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, result, http.StatusOK)
}
