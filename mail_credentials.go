package main

import (
	"fmt"
	"regexp"
	"strings"
)

var emailLinePattern = regexp.MustCompile(`^[^@\s]+@[^@\s]+\.[^@\s]+$`)

func ParseMailCredentials(input string) ([]MailCredential, error) {
	seen := map[string]bool{}
	var credentials []MailCredential
	for index, raw := range strings.Split(input, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		parts := strings.Split(line, "----")
		if len(parts) < 4 {
			return nil, fmt.Errorf("第 %d 行格式错误，应为 email----password----client_id----mail_refresh_token", index+1)
		}
		email := strings.TrimSpace(parts[0])
		if !emailLinePattern.MatchString(email) {
			return nil, fmt.Errorf("第 %d 行邮箱格式无效", index+1)
		}
		password := strings.TrimSpace(parts[1])
		clientID := strings.TrimSpace(parts[2])
		refreshToken := strings.TrimSpace(strings.Join(parts[3:], "----"))
		if password == "" || clientID == "" || refreshToken == "" {
			return nil, fmt.Errorf("第 %d 行缺少密码、client_id 或邮箱令牌", index+1)
		}
		key := strings.ToLower(email)
		if seen[key] {
			continue
		}
		seen[key] = true
		credentials = append(credentials, MailCredential{
			Email:        email,
			Password:     password,
			ClientID:     clientID,
			RefreshToken: refreshToken,
		})
	}
	if len(credentials) == 0 {
		return nil, fmt.Errorf("没有解析到邮箱令牌数据")
	}
	return credentials, nil
}
