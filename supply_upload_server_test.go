package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"
)

func TestParseSupplyServiceExpiry(t *testing.T) {
	now := time.Date(2026, 7, 31, 12, 0, 0, 0, time.UTC)
	parsed, err := parseSupplyServiceExpiry("2026-07-31T13:00:00Z", now)
	if err != nil {
		t.Fatal(err)
	}
	if !parsed.Equal(now.Add(time.Hour)) {
		t.Fatalf("parsed expiry = %s", parsed)
	}
	if _, err := parseSupplyServiceExpiry("", now); err == nil {
		t.Fatal("missing service_expires_at must fail")
	}
	if _, err := parseSupplyServiceExpiry("2026-07-31T11:59:59Z", now); err == nil {
		t.Fatal("expired service_expires_at must fail")
	}
}

func TestParseSupplyServiceExpiryNaiveUsesShanghai(t *testing.T) {
	now := time.Date(2026, 8, 15, 17, 30, 0, 0, time.UTC) // 01:30 Beijing on Aug 16
	parsed, err := parseSupplyServiceExpiry("2026-08-16T09:00", now)
	if err != nil {
		t.Fatal(err)
	}
	want := time.Date(2026, 8, 16, 9, 0, 0, 0, shelfLocation).UTC()
	if !parsed.Equal(want) {
		t.Fatalf("naive expiry = %s, want Shanghai %s", parsed, want)
	}
	if parsed.Equal(time.Date(2026, 8, 16, 9, 0, 0, 0, time.UTC)) {
		t.Fatal("naive YYYY-MM-DDTHH:mm must not be treated as UTC")
	}
}

func TestSupplyUploadHTTPContractAllows256MiBPayload(t *testing.T) {
	if maxSupplyUploadPayloadBytes < 256<<20 || maxSupplyUploadBytes < 256<<20 {
		t.Fatalf("supply upload payload limit = %d, want at least 256 MiB", maxSupplyUploadPayloadBytes)
	}
}

func TestParseParallelSupplyUploadRequestRejectsMultipart(t *testing.T) {
	now := time.Now().UTC()
	request := httptest.NewRequest(http.MethodPost, "/admin/api/supply/uploads?product_code=team_1h&service_expires_at="+now.Add(time.Hour).Format(time.RFC3339), bytes.NewReader(nil))
	request.Header.Set("Content-Type", "multipart/form-data")
	request.Header.Set("Idempotency-Key", "k1")
	request.Header.Set("X-Declared-Count", "1")
	request.Header.Set("X-Declared-Bytes", "10")
	_, err := parseParallelSupplyUploadRequest(httptest.NewRecorder(), request, now)
	if !errors.Is(err, ErrSupplyUploadProtocolUpgrade) {
		t.Fatalf("error = %v, want protocol upgrade", err)
	}
}

func TestParseParallelSupplyUploadRequestAcceptsNDJSON(t *testing.T) {
	now := time.Now().UTC()
	email := "ndjson-http-upload@example.test"
	line, err := json.Marshal(map[string]any{
		"credentials": map[string]any{
			"access_token": supplyUploadTestJWT(t, map[string]any{
				"email":                       email,
				"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": "workspace-ndjson-http-upload"},
			}),
			"email": email,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	body := append(line, '\n')
	expires := now.Add(time.Hour).Format(time.RFC3339)
	request := httptest.NewRequest(http.MethodPost, "/admin/api/supply/uploads?product_code=team_1h&service_expires_at="+expires+"&source_filename=team-sub2.ndjson", bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/x-ndjson")
	request.Header.Set("Idempotency-Key", "idem-ndjson-1")
	request.Header.Set("X-Declared-Count", "1")
	request.Header.Set("X-Declared-Bytes", strconv.Itoa(len(body)))
	request.Header.Set("X-Content-SHA256", contentHashHex(body))
	input, err := parseParallelSupplyUploadRequest(httptest.NewRecorder(), request, now)
	if err != nil {
		t.Fatal(err)
	}
	if input.ProductCode != "team_1h" || input.DeclaredCount != 1 || input.DeclaredBytes != int64(len(body)) ||
		input.ContentLength != int64(len(body)) || input.ContentSHA256 != contentHashHex(body) ||
		input.IdempotencyKey != "idem-ndjson-1" {
		t.Fatalf("parsed input = %#v", input)
	}
}

func TestWriteSupplyUploadClientErrorMapsInfrastructureFailureTo503(t *testing.T) {
	response := httptest.NewRecorder()
	writeSupplyUploadClientError(response, errors.New("database connection failed"))
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want %d", response.Code, http.StatusServiceUnavailable)
	}
}

func TestWriteSupplyUploadClientErrorUsesStableMachineCodes(t *testing.T) {
	tests := []struct {
		name       string
		err        error
		wantStatus int
		wantCode   string
		wantError  string
		wantField  string
	}{
		{name: "bytes", err: ErrSupplyUploadPayloadTooLarge, wantStatus: http.StatusRequestEntityTooLarge, wantCode: supplyUploadCodePayloadTooLarge, wantError: "team-sub2 文件超过 256 MiB", wantField: "body"},
		{name: "accounts", err: ErrSupplyUploadTooManyAccounts, wantStatus: http.StatusBadRequest, wantCode: supplyUploadCodeTooManyAccounts, wantError: "team-sub2 文件最多包含 10000 个账号", wantField: "X-Declared-Count"},
		{name: "owner", err: ErrSupplyUploadOperatorMismatch, wantStatus: http.StatusForbidden, wantCode: supplyUploadCodeOperatorMismatch, wantError: "账号已绑定其他首次供货员；请使用原 operator 处理，不能抢占归属", wantField: "body"},
		{name: "protocol", err: ErrSupplyUploadProtocolUpgrade, wantStatus: http.StatusUnsupportedMediaType, wantCode: supplyUploadCodeProtocolUpgrade, wantError: "供货上传已切换为 application/x-ndjson 流式协议，请升级客户端", wantField: ""},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			response := httptest.NewRecorder()
			writeSupplyUploadClientError(response, invalidSupplyUploadInput(test.err))
			if response.Code != test.wantStatus {
				t.Fatalf("status = %d, want %d", response.Code, test.wantStatus)
			}
			var body struct {
				Error  string   `json:"error"`
				Code   string   `json:"code"`
				Status int      `json:"status"`
				Field  string   `json:"field"`
				Fields []string `json:"fields"`
			}
			if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if body.Code != test.wantCode || body.Error != test.wantError || body.Status != test.wantStatus {
				t.Fatalf("error response = %#v", body)
			}
			if test.wantField != "" && (body.Field != test.wantField || len(body.Fields) != 1 || body.Fields[0] != test.wantField) {
				t.Fatalf("error field = %#v", body)
			}
		})
	}
}
