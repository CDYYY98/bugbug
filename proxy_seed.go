package main

import (
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

var (
	kookeeySessionRE = regexp.MustCompile(`(?i)^(.+?)_custom_zone_([A-Za-z]{2})_sid_([^_]+)_time_(\d+)$`)
	lajiaoSessionRE  = regexp.MustCompile(`(?i)^(.+?)-region-([A-Za-z]{2})-sid-([^-]+)-t-(\d+)$`)
	bestgoSessionRE  = regexp.MustCompile(`(?i)^(.+?)-zone-custom-region-([A-Za-z]{2})(?:-session-([A-Za-z0-9]+))?(?:-sessTime-(\d+))?$`)
)

const (
	proxyStyleKookeey = "kookeey"
	proxyStyleLajiao  = "lajiao"
	proxyStyleBestgo  = "bestgo"
	proxyStylePlain   = "plain"
)

type ProxySeed struct {
	ID       int64
	Account  string
	Password string
	Host     string
	Port     int
	Style    string
	Protocol string
	Raw      string
}

type ProxySession struct {
	Seed     ProxySeed
	Region   string
	SID      string
	TTL      int
	Username string
	URL      string
}

func (s ProxySeed) Endpoint() string {
	return net.JoinHostPort(s.Host, strconv.Itoa(s.Port))
}

func (s ProxySeed) CanonicalURL() string {
	protocol := normalizeProxyProtocol(s.Protocol)
	u := url.URL{Scheme: protocol, Host: s.Endpoint()}
	if s.Account != "" {
		if s.Password != "" {
			u.User = url.UserPassword(s.Account, s.Password)
		} else {
			u.User = url.User(s.Account)
		}
	}
	if style := normalizeProxyStyle(s.Style); style != proxyStylePlain {
		q := u.Query()
		q.Set("style", style)
		u.RawQuery = q.Encode()
	}
	return u.String()
}

func CanonicalProxySeedURL(value string) (string, error) {
	seed, err := ParseProxySeed(value)
	if err != nil {
		return "", err
	}
	return seed.CanonicalURL(), nil
}

func ParseProxySeed(value string) (ProxySeed, error) {
	raw := strings.TrimSpace(value)
	if raw == "" {
		return ProxySeed{}, errors.New("proxy seed is empty")
	}
	candidate := raw
	if !strings.Contains(candidate, "://") {
		if !strings.Contains(candidate, "@") {
			parts := strings.SplitN(candidate, ":", 4)
			if len(parts) == 4 {
				host, port, username, password := parts[0], parts[1], parts[2], parts[3]
				candidate = (&url.URL{Scheme: "socks5", Host: net.JoinHostPort(host, port), User: url.UserPassword(username, password)}).String()
			} else {
				candidate = "socks5://" + candidate
			}
		} else {
			candidate = "socks5://" + candidate
		}
	}
	parsed, err := url.Parse(candidate)
	if err != nil || parsed.Hostname() == "" || parsed.Port() == "" {
		return ProxySeed{}, fmt.Errorf("proxy seed endpoint invalid: %s", maskProxyHost(raw))
	}
	port, err := strconv.Atoi(parsed.Port())
	if err != nil || port < 1 || port > 65535 {
		return ProxySeed{}, errors.New("proxy seed port invalid")
	}
	protocol := normalizeProxyProtocol(parsed.Scheme)
	account := ""
	password := ""
	if parsed.User != nil {
		account = parsed.User.Username()
		password, _ = parsed.User.Password()
	}
	base, styleHint, _, ttlHint := stripProxySessionUsername(account)
	style := detectProxySeedStyle(account, parsed.Hostname())
	if styleHint != "" {
		style = styleHint
	}
	if rawStyle := parsed.Query().Get("style"); rawStyle != "" {
		style = normalizeProxyStyle(rawStyle)
	}
	if base != "" {
		account = base
	}
	if account == "" {
		style = proxyStylePlain
	}
	_ = ttlHint // retained in strip return for refresh callers; parse stores only seed.
	return ProxySeed{
		Account:  account,
		Password: password,
		Host:     parsed.Hostname(),
		Port:     port,
		Style:    style,
		Protocol: protocol,
		Raw:      raw,
	}, nil
}

func ParseProxySeedList(input string) ([]string, error) {
	seen := map[string]bool{}
	var result []string
	for index, raw := range strings.Split(input, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		canonical, err := CanonicalProxySeedURL(line)
		if err != nil {
			return nil, fmt.Errorf("第 %d 行 seed 无效: %w", index+1, err)
		}
		if !seen[canonical] {
			seen[canonical] = true
			result = append(result, canonical)
		}
	}
	if len(result) == 0 {
		return nil, errors.New("seed 列表为空")
	}
	return result, nil
}

func ParseProxySeedEntry(entry ProxyEntry) (ProxySeed, error) {
	seed, err := ParseProxySeed(entry.URL)
	if err != nil {
		return ProxySeed{}, err
	}
	seed.ID = entry.ID
	return seed, nil
}

func BuildProxySession(seed ProxySeed, region string, ttl int) (ProxySession, error) {
	if seed.Host == "" || seed.Port < 1 || seed.Port > 65535 {
		return ProxySession{}, errors.New("proxy seed endpoint invalid")
	}
	style := normalizeProxyStyle(seed.Style)
	region = normalizeProxyRegion(region, "JP")
	if ttl < 1 {
		ttl = 10
	}
	sid := NewProxySID(style)
	username := buildProxySessionUsername(seed.Account, style, region, sid, ttl)
	protocol := normalizeProxyProtocol(seed.Protocol)
	u := url.URL{Scheme: protocol, Host: seed.Endpoint()}
	if username != "" {
		if seed.Password != "" {
			u.User = url.UserPassword(username, seed.Password)
		} else {
			u.User = url.User(username)
		}
	}
	return ProxySession{Seed: seed, Region: region, SID: sid, TTL: ttl, Username: username, URL: u.String()}, nil
}

func RefreshProxySession(session ProxySession, region string, ttl int) (ProxySession, error) {
	if region == "" {
		region = session.Region
	}
	if ttl < 1 {
		ttl = session.TTL
	}
	return BuildProxySession(session.Seed, region, ttl)
}

func NewProxySID(style string) string {
	style = normalizeProxyStyle(style)
	switch style {
	case proxyStyleLajiao:
		return randomAlphabetString("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789", 8)
	case proxyStyleBestgo:
		return randomAlphabetString("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789", 10)
	default:
		return randomAlphabetString("0123456789", 8)
	}
}

func buildProxySessionUsername(account, style, region, sid string, ttl int) string {
	if account == "" {
		return ""
	}
	style = normalizeProxyStyle(style)
	region = normalizeProxyRegion(region, "JP")
	if ttl < 1 {
		ttl = 10
	}
	switch style {
	case proxyStyleLajiao:
		return fmt.Sprintf("%s-region-%s-sid-%s-t-%d", account, region, sid, ttl)
	case proxyStyleBestgo:
		return fmt.Sprintf("%s-zone-custom-region-%s-session-%s-sessTime-%d", account, region, sid, ttl)
	case proxyStylePlain:
		return account
	default:
		return fmt.Sprintf("%s_custom_zone_%s_sid_%s_time_%d", account, region, sid, ttl)
	}
}

func stripProxySessionUsername(username string) (base, style, region string, ttl int) {
	username = strings.TrimSpace(username)
	if username == "" {
		return "", "", "", 0
	}
	if match := bestgoSessionRE.FindStringSubmatch(username); match != nil {
		return match[1], proxyStyleBestgo, strings.ToUpper(match[2]), atoiDefault(match[4], 0)
	}
	if match := kookeeySessionRE.FindStringSubmatch(username); match != nil {
		return match[1], proxyStyleKookeey, strings.ToUpper(match[2]), atoiDefault(match[4], 0)
	}
	if match := lajiaoSessionRE.FindStringSubmatch(username); match != nil {
		return match[1], proxyStyleLajiao, strings.ToUpper(match[2]), atoiDefault(match[4], 0)
	}
	return username, "", "", 0
}

func detectProxySeedStyle(username, host string) string {
	text := strings.ToLower(username)
	host = strings.ToLower(host)
	switch {
	case bestgoSessionRE.MatchString(username) || strings.Contains(host, "bestgo") || strings.Contains(host, "rrp.best") || strings.Contains(text, "zone-custom-region-"):
		return proxyStyleBestgo
	case kookeeySessionRE.MatchString(username) || strings.Contains(host, "proxy001") || strings.Contains(host, "kookeey") || strings.Contains(text, "_custom_zone_"):
		return proxyStyleKookeey
	case lajiaoSessionRE.MatchString(username) || strings.Contains(host, "lajiao") || strings.Contains(text, "-region-"):
		return proxyStyleLajiao
	default:
		return proxyStylePlain
	}
}

func normalizeProxyStyle(style string) string {
	switch strings.ToLower(strings.TrimSpace(style)) {
	case proxyStyleKookeey, proxyStyleLajiao, proxyStyleBestgo, proxyStylePlain:
		return strings.ToLower(strings.TrimSpace(style))
	default:
		return proxyStyleKookeey
	}
}

func normalizeProxyProtocol(protocol string) string {
	switch strings.ToLower(strings.TrimSpace(protocol)) {
	case "http", "https", "socks5", "socks5h":
		return strings.ToLower(strings.TrimSpace(protocol))
	case "socks4":
		return "socks5"
	default:
		return "socks5"
	}
}

func normalizeProxyRegion(region, fallback string) string {
	region = strings.ToUpper(strings.TrimSpace(strings.Split(region, ",")[0]))
	if region == "" || region == "AUTO" || region == "ANY" || region == "*" || region == "ZONE" || region == "ZONE_AUTO" {
		region = strings.ToUpper(strings.TrimSpace(fallback))
	}
	if len(region) == 2 && region[0] >= 'A' && region[0] <= 'Z' && region[1] >= 'A' && region[1] <= 'Z' {
		return region
	}
	if fallback != "" {
		return normalizeProxyRegion(fallback, "JP")
	}
	return "JP"
}

func randomAlphabetString(alphabet string, length int) string {
	if length < 1 {
		length = 8
	}
	var b strings.Builder
	b.Grow(length)
	max := big.NewInt(int64(len(alphabet)))
	for b.Len() < length {
		n, err := rand.Int(rand.Reader, max)
		if err != nil {
			b.WriteByte(alphabet[b.Len()%len(alphabet)])
			continue
		}
		b.WriteByte(alphabet[n.Int64()])
	}
	return b.String()
}

func atoiDefault(value string, fallback int) int {
	if value == "" {
		return fallback
	}
	n, err := strconv.Atoi(value)
	if err != nil {
		return fallback
	}
	return n
}
