package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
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

func TestSupplyUploadHTTPContractAllows64MiBPayloadPlusMultipartOverhead(t *testing.T) {
	if maxSupplyUploadPayloadBytes < 64<<20 || maxSupplyUploadBytes < 64<<20 {
		t.Fatalf("supply upload payload limit = %d, want at least 64 MiB", maxSupplyUploadPayloadBytes)
	}
	if maxSupplyUploadRequestBytes <= maxSupplyUploadPayloadBytes {
		t.Fatalf("HTTP body limit %d must exceed file limit %d for multipart overhead", maxSupplyUploadRequestBytes, maxSupplyUploadPayloadBytes)
	}
	if defaultSupplyUploadMultipartLimits.payloadBytes != maxSupplyUploadPayloadBytes ||
		defaultSupplyUploadMultipartLimits.requestBytes != maxSupplyUploadRequestBytes {
		t.Fatalf("default multipart limits drifted: %#v", defaultSupplyUploadMultipartLimits)
	}
}

func TestParseSupplyUploadHTTPRequestAcceptsPayloadAboveLegacy16MiB(t *testing.T) {
	now := time.Now().UTC()
	email := "large-http-upload@example.test"
	payload := supplyUploadTestPayload(t, []map[string]any{{
		"credentials": map[string]any{
			"access_token": supplyUploadTestJWT(t, map[string]any{
				"email":                       email,
				"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": "workspace-large-http-upload"},
			}),
			"email": email,
		},
	}})
	targetSize := (16 << 20) + 4096
	if len(payload) >= targetSize {
		t.Fatalf("fixture unexpectedly has %d bytes", len(payload))
	}
	payload = append(payload, bytes.Repeat([]byte(" "), targetSize-len(payload))...)
	request := newSupplyUploadMultipartRequest(t, payload, now.Add(time.Hour), map[string]string{"dry_run": "true"})
	response := httptest.NewRecorder()

	input, err := parseSupplyUploadHTTPRequest(response, request, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(input.Payload) != targetSize {
		t.Fatalf("parsed payload bytes = %d, want %d", len(input.Payload), targetSize)
	}
	if !input.DryRun || input.ProductCode != "team_1h" || input.SourceFilename != "team-sub2.json" {
		t.Fatalf("parsed upload metadata dry_run=%v product=%q filename=%q", input.DryRun, input.ProductCode, input.SourceFilename)
	}
}

func TestParseSupplyUploadHTTPRequestHonorsFileLimitWithoutChargingMultipartOverhead(t *testing.T) {
	now := time.Now().UTC()
	email := "boundary-upload@example.test"
	basePayload := supplyUploadTestPayload(t, []map[string]any{{
		"credentials": map[string]any{
			"access_token": supplyUploadTestJWT(t, map[string]any{
				"email":                       email,
				"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": "workspace-boundary-upload"},
			}),
			"email": email,
		},
	}})
	payloadLimit := int64(len(basePayload) + 1024)
	limits := supplyUploadMultipartLimits{
		payloadBytes: payloadLimit,
		requestBytes: payloadLimit + 4096,
		memoryBytes:  512,
	}
	exactPayload := append(append([]byte(nil), basePayload...), bytes.Repeat([]byte(" "), int(payloadLimit)-len(basePayload))...)
	exactRequest := newSupplyUploadMultipartRequest(t, exactPayload, now.Add(time.Hour), nil)
	if _, err := parseSupplyUploadHTTPRequestWithLimits(httptest.NewRecorder(), exactRequest, now, limits); err != nil {
		t.Fatalf("exact file limit was rejected because of multipart overhead: %v", err)
	}

	oversizedPayload := append(exactPayload, ' ')
	oversizedRequest := newSupplyUploadMultipartRequest(t, oversizedPayload, now.Add(time.Hour), nil)
	_, err := parseSupplyUploadHTTPRequestWithLimits(httptest.NewRecorder(), oversizedRequest, now, limits)
	if !errors.Is(err, ErrSupplyUploadPayloadTooLarge) {
		t.Fatalf("oversized file error = %v, want %v", err, ErrSupplyUploadPayloadTooLarge)
	}
}

func TestWriteSupplyUploadClientErrorUsesStableMachineCodes(t *testing.T) {
	tests := []struct {
		name       string
		err        error
		wantStatus int
		wantCode   string
		wantError  string
	}{
		{name: "bytes", err: ErrSupplyUploadPayloadTooLarge, wantStatus: http.StatusRequestEntityTooLarge, wantCode: supplyUploadCodePayloadTooLarge, wantError: "team-sub2 文件超过 64 MiB"},
		{name: "accounts", err: ErrSupplyUploadTooManyAccounts, wantStatus: http.StatusBadRequest, wantCode: supplyUploadCodeTooManyAccounts, wantError: "team-sub2 文件最多包含 10000 个账号"},
		{name: "owner", err: ErrSupplyUploadOperatorMismatch, wantStatus: http.StatusForbidden, wantCode: supplyUploadCodeOperatorMismatch, wantError: "账号已绑定其他首次供货员；请使用原 operator 处理，不能抢占归属"},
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
			if body.Code != test.wantCode || body.Error != test.wantError || body.Status != test.wantStatus ||
				body.Field != "file" || len(body.Fields) != 1 || body.Fields[0] != "file" {
				t.Fatalf("error response = %#v", body)
			}
		})
	}
}

func newSupplyUploadMultipartRequest(t *testing.T, payload []byte, expiresAt time.Time, fields map[string]string) *http.Request {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	if err := writer.WriteField("product_code", "team_1h"); err != nil {
		t.Fatal(err)
	}
	if err := writer.WriteField("service_expires_at", expiresAt.UTC().Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	for name, value := range fields {
		if err := writer.WriteField(name, value); err != nil {
			t.Fatal(err)
		}
	}
	part, err := writer.CreateFormFile("file", "team-sub2.json")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/api/supplier/v1/uploads", &body)
	request.Header.Set("Content-Type", writer.FormDataContentType())
	return request
}
