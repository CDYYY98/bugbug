package main

import (
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"net/http"
	"strings"
)

// BrowserIdentity is a single Chrome-shaped client profile.
// UA and Client Hints MUST stay generated from the same identity (D-F1 / D-F6).
type BrowserIdentity struct {
	UserAgent              string
	SecChUA                string
	SecChUAFullVersion     string
	SecChUAFullVersionList string
	SecChUAPlatform        string
	SecChUAPlatformVersion string
	SecChUAArch            string
	SecChUABitness         string
	SecChUAMobile          string
	AcceptLanguage         string
	OAILanguage            string
}

// FingerprintOptions controls optional L1 extras. Sentinel is intentionally absent.
type FingerprintOptions struct {
	Identity         BrowserIdentity
	Datadog          bool
	SyncOAIDidCookie bool
}

// BrowserHeaderInput is the per-request overlay on top of BrowserIdentity.
type BrowserHeaderInput struct {
	Base        string
	Token       string
	DeviceID    string
	Accept      string
	ContentType string
	FetchDest   string
	FetchMode   string
	FetchSite   string
	// Navigation marks document-style warm/probe fetches.
	Navigation bool
	// Extra optional headers (never used for openai-sentinel-token on join by default).
	Extra map[string]string
}

// defaultBrowserIdentity mirrors a stable Chrome/Windows desktop profile.
// FullVersion is kept in lockstep with User-Agent and sec-ch-ua*.
func defaultBrowserIdentity() BrowserIdentity {
	const full = "131.0.6778.139"
	return BrowserIdentity{
		UserAgent:              "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/" + full + " Safari/537.36",
		SecChUA:                `"Google Chrome";v="131", "Chromium";v="131", "Not_A Brand";v="24"`,
		SecChUAFullVersion:     full,
		SecChUAFullVersionList: `"Google Chrome";v="` + full + `", "Chromium";v="` + full + `", "Not_A Brand";v="10.0.2.4"`,
		SecChUAPlatform:        `"Windows"`,
		SecChUAPlatformVersion: `"15.0.0"`,
		SecChUAArch:            `"x86"`,
		SecChUABitness:         `"64"`,
		SecChUAMobile:          "?0",
		AcceptLanguage:         "zh-CN,zh;q=0.9,en;q=0.8",
		OAILanguage:            "zh-CN",
	}
}

func defaultFingerprintOptions() FingerprintOptions {
	return FingerprintOptions{
		Identity:         defaultBrowserIdentity(),
		Datadog:          true,
		SyncOAIDidCookie: true,
	}
}

// package-level options so tests can flip datadog without rewriting every caller.
var activeFingerprint = defaultFingerprintOptions()

func fingerprintOptions() FingerprintOptions {
	return activeFingerprint
}

// BuildBrowserHeaders constructs Register-aligned browser XHR/navigation headers.
// It does NOT set openai-sentinel-token (join L3 default off).
func BuildBrowserHeaders(in BrowserHeaderInput) http.Header {
	opts := fingerprintOptions()
	id := opts.Identity
	if id.UserAgent == "" {
		id = defaultBrowserIdentity()
	}

	h := make(http.Header, 24)
	ua := id.UserAgent
	h.Set("User-Agent", ua)
	if id.AcceptLanguage != "" {
		h.Set("Accept-Language", id.AcceptLanguage)
	}
	if id.SecChUA != "" {
		h.Set("sec-ch-ua", id.SecChUA)
	}
	h.Set("sec-ch-ua-mobile", orDefault(id.SecChUAMobile, "?0"))
	if id.SecChUAPlatform != "" {
		h.Set("sec-ch-ua-platform", id.SecChUAPlatform)
	}
	if id.SecChUAArch != "" {
		h.Set("sec-ch-ua-arch", id.SecChUAArch)
	}
	if id.SecChUABitness != "" {
		h.Set("sec-ch-ua-bitness", id.SecChUABitness)
	}
	if id.SecChUAFullVersion != "" {
		h.Set("sec-ch-ua-full-version", `"`+id.SecChUAFullVersion+`"`)
	}
	if id.SecChUAPlatformVersion != "" {
		h.Set("sec-ch-ua-platform-version", id.SecChUAPlatformVersion)
	}
	if id.SecChUAFullVersionList != "" {
		h.Set("sec-ch-ua-full-version-list", id.SecChUAFullVersionList)
	}

	accept := in.Accept
	if accept == "" {
		if in.Navigation {
			accept = "text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,*/*;q=0.8"
		} else {
			accept = "*/*"
		}
	}
	h.Set("Accept", accept)

	if in.ContentType != "" {
		h.Set("Content-Type", in.ContentType)
	}
	if id.OAILanguage != "" {
		h.Set("oai-language", id.OAILanguage)
	}

	base := strings.TrimRight(in.Base, "/")
	if base != "" {
		h.Set("Origin", base)
		h.Set("Referer", base+"/")
	}

	if in.Navigation {
		h.Set("Sec-Fetch-Dest", orDefault(in.FetchDest, "document"))
		h.Set("Sec-Fetch-Mode", orDefault(in.FetchMode, "navigate"))
		h.Set("Sec-Fetch-Site", orDefault(in.FetchSite, "none"))
		h.Set("Sec-Fetch-User", "?1")
		h.Set("Upgrade-Insecure-Requests", "1")
	} else {
		h.Set("Sec-Fetch-Dest", orDefault(in.FetchDest, "empty"))
		h.Set("Sec-Fetch-Mode", orDefault(in.FetchMode, "cors"))
		h.Set("Sec-Fetch-Site", orDefault(in.FetchSite, "same-origin"))
	}

	if strings.TrimSpace(in.Token) != "" {
		h.Set("Authorization", "Bearer "+strings.TrimSpace(in.Token))
	}
	if deviceID := strings.TrimSpace(in.DeviceID); deviceID != "" {
		h.Set("oai-device-id", deviceID)
		if opts.SyncOAIDidCookie {
			h.Set("Cookie", "oai-did="+deviceID)
		}
	}

	if opts.Datadog {
		for k, v := range generateDatadogTraceHeaders() {
			h.Set(k, v)
		}
	}

	for k, v := range in.Extra {
		if strings.TrimSpace(k) == "" || v == "" {
			continue
		}
		// Hard guard: join path must not smuggle sentinel via Extra by accident in tests only is fine;
		// production callers should not set these on invites/request unless L3 evidence gate opens.
		h.Set(k, v)
	}
	return h
}

// applyBrowserHeaders copies BuildBrowserHeaders onto req.
func applyBrowserHeaders(req *http.Request, in BrowserHeaderInput) {
	if req == nil {
		return
	}
	h := BuildBrowserHeaders(in)
	for k, values := range h {
		for i, v := range values {
			if i == 0 {
				req.Header.Set(k, v)
			} else {
				req.Header.Add(k, v)
			}
		}
	}
}

func generateDatadogTraceHeaders() map[string]string {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		// Extremely unlikely; fall back to zeros rather than panic on header build.
		return map[string]string{}
	}
	traceID := binary.BigEndian.Uint64(buf[0:8])
	parentID := binary.BigEndian.Uint64(buf[8:16])
	if traceID == 0 {
		traceID = 1
	}
	if parentID == 0 {
		parentID = 1
	}
	traceHex := fmt.Sprintf("%016x", traceID)
	parentHex := fmt.Sprintf("%016x", parentID)
	return map[string]string{
		"traceparent":                 fmt.Sprintf("00-0000000000000000%s-%s-01", traceHex, parentHex),
		"tracestate":                  "dd=s:1;o:rum",
		"x-datadog-origin":            "rum",
		"x-datadog-parent-id":         fmt.Sprintf("%d", parentID),
		"x-datadog-sampling-priority": "1",
		"x-datadog-trace-id":          fmt.Sprintf("%d", traceID),
	}
}

func orDefault(v, fallback string) string {
	if strings.TrimSpace(v) == "" {
		return fallback
	}
	return v
}

// chromeFullVersionFromUA extracts "131.0.6778.139" from a Chrome UA; empty if absent.
func chromeFullVersionFromUA(ua string) string {
	const marker = "Chrome/"
	idx := strings.Index(ua, marker)
	if idx < 0 {
		return ""
	}
	rest := ua[idx+len(marker):]
	end := strings.IndexAny(rest, " \t")
	if end < 0 {
		return rest
	}
	return rest[:end]
}
