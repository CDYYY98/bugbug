package main

import (
	"crypto/tls"
	"fmt"
	"net"
	"net/smtp"
	"os"
	"strconv"
	"strings"
	"time"
)

type SMTPMailerConfig struct {
	Enabled  bool
	Host     string
	Port     int
	Username string
	Password string
	From     string
	FromName string
	SSL      bool
	StartTLS bool
}

func loadSMTPMailerConfig() SMTPMailerConfig {
	port, _ := strconv.Atoi(strings.TrimSpace(os.Getenv("CODEXFLOW_SMTP_PORT")))
	if port == 0 {
		port = 465
	}
	enabled := strings.TrimSpace(os.Getenv("CODEXFLOW_SMTP_ENABLED"))
	cfg := SMTPMailerConfig{
		Enabled:  enabled == "1" || strings.EqualFold(enabled, "true"),
		Host:     strings.TrimSpace(os.Getenv("CODEXFLOW_SMTP_HOST")),
		Port:     port,
		Username: strings.TrimSpace(os.Getenv("CODEXFLOW_SMTP_USERNAME")),
		Password: strings.TrimSpace(os.Getenv("CODEXFLOW_SMTP_PASSWORD")),
		From:     strings.TrimSpace(os.Getenv("CODEXFLOW_SMTP_FROM")),
		FromName: strings.TrimSpace(os.Getenv("CODEXFLOW_SMTP_FROM_NAME")),
		SSL:      envBoolDefault("CODEXFLOW_SMTP_SSL", true),
		StartTLS: envBoolDefault("CODEXFLOW_SMTP_STARTTLS", false),
	}
	if cfg.From == "" {
		cfg.From = "noreply@akkkkk.top"
	}
	if cfg.FromName == "" {
		cfg.FromName = "BugTeam"
	}
	return cfg
}

func envBoolDefault(key string, fallback bool) bool {
	value := strings.TrimSpace(os.Getenv(key))
	if value == "" {
		return fallback
	}
	return value == "1" || strings.EqualFold(value, "true")
}

type SMTPMailer struct {
	config SMTPMailerConfig
	sendFn func(to, subject, plainBody string) error
}

func NewSMTPMailerFromEnv() *SMTPMailer {
	return &SMTPMailer{config: loadSMTPMailerConfig()}
}

func (mailer *SMTPMailer) Enabled() bool {
	return mailer != nil && mailer.config.Enabled && mailer.config.Host != "" && mailer.config.From != ""
}

func (mailer *SMTPMailer) Send(to, subject, plainBody string) error {
	if mailer == nil || !mailer.Enabled() {
		return fmt.Errorf("smtp mailer is disabled")
	}
	to = strings.TrimSpace(to)
	if to == "" {
		return fmt.Errorf("smtp recipient is required")
	}
	if mailer.sendFn != nil {
		return mailer.sendFn(to, subject, plainBody)
	}
	fromHeader := mailer.config.From
	if mailer.config.FromName != "" {
		fromHeader = fmt.Sprintf("%s <%s>", mailer.config.FromName, mailer.config.From)
	}
	message := strings.Join([]string{
		"From: " + fromHeader,
		"To: " + to,
		"Subject: " + subject,
		"MIME-Version: 1.0",
		"Content-Type: text/plain; charset=UTF-8",
		"",
		plainBody,
	}, "\r\n")
	addr := fmt.Sprintf("%s:%d", mailer.config.Host, mailer.config.Port)
	auth := smtp.PlainAuth("", mailer.config.Username, mailer.config.Password, mailer.config.Host)
	if mailer.config.SSL {
		return sendMailSSL(addr, mailer.config.Host, auth, mailer.config.From, []string{to}, []byte(message))
	}
	if mailer.config.StartTLS {
		return sendMailStartTLS(addr, mailer.config.Host, auth, mailer.config.From, []string{to}, []byte(message))
	}
	return smtp.SendMail(addr, auth, mailer.config.From, []string{to}, []byte(message))
}

func sendMailSSL(addr, host string, auth smtp.Auth, from string, to []string, msg []byte) error {
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 20 * time.Second}, "tcp", addr, &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12})
	if err != nil {
		return err
	}
	defer conn.Close()
	client, err := smtp.NewClient(conn, host)
	if err != nil {
		return err
	}
	defer client.Close()
	if auth != nil {
		if err := client.Auth(auth); err != nil {
			return err
		}
	}
	if err := client.Mail(from); err != nil {
		return err
	}
	for _, recipient := range to {
		if err := client.Rcpt(recipient); err != nil {
			return err
		}
	}
	writer, err := client.Data()
	if err != nil {
		return err
	}
	if _, err := writer.Write(msg); err != nil {
		_ = writer.Close()
		return err
	}
	if err := writer.Close(); err != nil {
		return err
	}
	return client.Quit()
}

func sendMailStartTLS(addr, host string, auth smtp.Auth, from string, to []string, msg []byte) error {
	conn, err := net.DialTimeout("tcp", addr, 20*time.Second)
	if err != nil {
		return err
	}
	client, err := smtp.NewClient(conn, host)
	if err != nil {
		_ = conn.Close()
		return err
	}
	defer client.Close()
	if ok, _ := client.Extension("STARTTLS"); !ok {
		return fmt.Errorf("smtp server does not support STARTTLS")
	}
	if err := client.StartTLS(&tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}); err != nil {
		return err
	}
	if auth != nil {
		if err := client.Auth(auth); err != nil {
			return err
		}
	}
	if err := client.Mail(from); err != nil {
		return err
	}
	for _, recipient := range to {
		if err := client.Rcpt(recipient); err != nil {
			return err
		}
	}
	writer, err := client.Data()
	if err != nil {
		return err
	}
	if _, err := writer.Write(msg); err != nil {
		_ = writer.Close()
		return err
	}
	if err := writer.Close(); err != nil {
		return err
	}
	return client.Quit()
}
