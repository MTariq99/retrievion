package notifications

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mtariq99/retrievion/models"
)

func newTestEmailService(t *testing.T, addr string) *EmailService {
	t.Helper()

	host, portText, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}

	port, err := strconv.Atoi(portText)
	if err != nil {
		t.Fatal(err)
	}

	return &EmailService{
		host:     host,
		port:     port,
		username: "test-user",
		from:     "sender@example.com",
		auth:     nil, // The test server does not require authentication.
	}
}

func startSMTPTestServer(
	t *testing.T,
	handler func(net.Conn),
) string {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		_ = listener.Close()
	})

	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go handler(conn)
		}
	}()

	return listener.Addr().String()
}

func smtpReply(conn net.Conn, code int, message string) error {
	_, err := fmt.Fprintf(conn, "%d %s\r\n", code, message)
	return err
}

func smtpCommand(
	reader *bufio.Reader,
	conn net.Conn,
	expected string,
	code int,
	message string,
) error {
	line, err := reader.ReadString('\n')
	if err != nil {
		return err
	}

	if !strings.HasPrefix(strings.ToUpper(strings.TrimSpace(line)), expected) {
		return fmt.Errorf("expected %q, got %q", expected, line)
	}

	return smtpReply(conn, code, message)
}

func TestSendUserInvitationSMTP(t *testing.T) {
	var received atomic.Bool

	addr := startSMTPTestServer(t, func(conn net.Conn) {
		defer conn.Close()

		reader := bufio.NewReader(conn)

		if smtpReply(conn, 220, "test SMTP ready") != nil {
			return
		}

		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				return
			}

			command := strings.ToUpper(strings.TrimSpace(line))

			switch {
			case strings.HasPrefix(command, "EHLO "):
				_, _ = fmt.Fprint(conn, "250-test.local\r\n250 AUTH PLAIN\r\n")

			case strings.HasPrefix(command, "AUTH "):
				_ = smtpReply(conn, 235, "authenticated")

			case strings.HasPrefix(command, "MAIL FROM:"):
				_ = smtpReply(conn, 250, "sender accepted")

			case strings.HasPrefix(command, "RCPT TO:"):
				_ = smtpReply(conn, 250, "recipient accepted")

			case command == "DATA":
				_ = smtpReply(conn, 354, "send message")

				for {
					dataLine, err := reader.ReadString('\n')
					if err != nil {
						return
					}
					if dataLine == ".\r\n" {
						break
					}
				}

				received.Store(true)
				_ = smtpReply(conn, 250, "message accepted")

			case command == "QUIT":
				_ = smtpReply(conn, 221, "bye")
				return

			default:
				_ = smtpReply(conn, 250, "ok")
			}
		}
	})

	service := newTestEmailService(t, addr)
	service.auth = nil

	data := models.UserInvitationTemplateData{
		Name:          "Test User",
		Email:         "test@example.com",
		Title:         "Invitation",
		Message:       "You have been invited.",
		WorkspaceName: "Test Workspace",
		Role:          "Member",
		InvitationURL: "https://example.com/invite",
		Expiry:        "24 hours",
		Year:          2026,
	}

	if err := service.SendUserInvitation(
		context.Background(),
		data.Email,
		data,
	); err != nil {
		t.Fatalf("SendUserInvitation() error = %v", err)
	}

	if !received.Load() {
		t.Fatal("SMTP server did not receive message")
	}
}

func TestSendUserInvitationCancelledBeforeConnect(t *testing.T) {
	service := &EmailService{
		host: "127.0.0.1",
		port: 1,
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := service.SendUserInvitation(
		ctx,
		"test@example.com",
		models.UserInvitationTemplateData{},
	)

	if err == nil {
		t.Fatal("expected cancellation error")
	}
}

func TestSendUserInvitationSMTPConnectionFailure(t *testing.T) {
	service := &EmailService{
		host: "127.0.0.1",
		port: 1,
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	err := service.SendUserInvitation(
		ctx,
		"test@example.com",
		models.UserInvitationTemplateData{},
	)

	if err == nil {
		t.Fatal("expected SMTP connection error")
	}
}

func startStalledSMTPServer(t *testing.T) (
	*EmailService,
	<-chan struct{},
	<-chan error,
) {
	t.Helper()

	mailReceived := make(chan struct{})
	connectionClosed := make(chan error, 1)

	addr := startSMTPTestServer(t, func(conn net.Conn) {
		defer conn.Close()

		reader := bufio.NewReader(conn)

		if err := smtpReply(conn, 220, "test SMTP ready"); err != nil {
			connectionClosed <- err
			return
		}

		// Receive EHLO.
		line, err := reader.ReadString('\n')
		if err != nil {
			connectionClosed <- err
			return
		}

		if !strings.HasPrefix(strings.ToUpper(line), "EHLO ") {
			connectionClosed <- fmt.Errorf("expected EHLO, got %q", line)
			return
		}

		if _, err := fmt.Fprint(conn, "250 test.local\r\n"); err != nil {
			connectionClosed <- err
			return
		}

		// Receive MAIL FROM, but deliberately do not respond.
		line, err = reader.ReadString('\n')
		if err != nil {
			connectionClosed <- err
			return
		}

		if !strings.HasPrefix(strings.ToUpper(line), "MAIL FROM:") {
			connectionClosed <- fmt.Errorf("expected MAIL FROM, got %q", line)
			return
		}

		close(mailReceived)

		// The client is waiting for the MAIL FROM response.
		// Wait until cancellation closes the TCP connection.
		var buffer [1]byte
		_, err = conn.Read(buffer[:])
		connectionClosed <- err
	})

	return newTestEmailService(t, addr), mailReceived, connectionClosed
}

func TestSendUserInvitationCancelledDuringSMTP(t *testing.T) {
	service, mailReceived, connectionClosed := startStalledSMTPServer(t)

	ctx, cancel := context.WithCancel(context.Background())

	result := make(chan error, 1)

	go func() {
		result <- service.SendUserInvitation(
			ctx,
			"test@example.com",
			models.UserInvitationTemplateData{},
		)
	}()

	// Ensure the SMTP server has received MAIL FROM.
	select {
	case <-mailReceived:
	case <-time.After(2 * time.Second):
		cancel()
		t.Fatal("SMTP server did not receive MAIL FROM")
	}

	// Cancel while the SMTP client is waiting for the server response.
	cancel()

	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("SMTP operation did not stop after cancellation")
	}

	// Verify that cancellation actually closed the TCP connection.
	select {
	case err := <-connectionClosed:
		if err == nil {
			t.Fatal("expected connection to close with an error")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("SMTP server did not observe connection closure")
	}
}

func TestSendUserInvitationDeadlineDuringSMTP(t *testing.T) {
	service, mailReceived, connectionClosed := startStalledSMTPServer(t)

	ctx, cancel := context.WithTimeout(
		context.Background(),
		200*time.Millisecond,
	)
	defer cancel()

	result := make(chan error, 1)

	go func() {
		result <- service.SendUserInvitation(
			ctx,
			"test@example.com",
			models.UserInvitationTemplateData{},
		)
	}()

	select {
	case <-mailReceived:
	case <-time.After(2 * time.Second):
		t.Fatal("SMTP server did not receive MAIL FROM")
	}

	select {
	case err := <-result:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected context.DeadlineExceeded, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("SMTP operation did not stop after deadline")
	}

	select {
	case err := <-connectionClosed:
		if err == nil {
			t.Fatal("expected connection to close after deadline")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("SMTP server did not observe connection closure")
	}
}

func TestNewEmailServiceRejectsMissingConfiguration(t *testing.T) {
	tests := []struct {
		name   string
		config *models.Config
	}{
		{
			name:   "nil config",
			config: nil,
		},
		{
			name: "missing host",
			config: &models.Config{
				SMTP: models.SMTPConfig{
					Port:     587,
					Username: "user",
					Password: "password",
					From:     "sender@example.com",
				},
			},
		},
		{
			name: "invalid port",
			config: &models.Config{
				SMTP: models.SMTPConfig{
					Host:     "smtp.example.com",
					Port:     0,
					Username: "user",
					Password: "password",
					From:     "sender@example.com",
				},
			},
		},
		{
			name: "missing username",
			config: &models.Config{
				SMTP: models.SMTPConfig{
					Host:     "smtp.example.com",
					Port:     587,
					Password: "password",
					From:     "sender@example.com",
				},
			},
		},
		{
			name: "missing password",
			config: &models.Config{
				SMTP: models.SMTPConfig{
					Host:     "smtp.example.com",
					Port:     587,
					Username: "user",
					From:     "sender@example.com",
				},
			},
		},
		{
			name: "missing sender",
			config: &models.Config{
				SMTP: models.SMTPConfig{
					Host:     "smtp.example.com",
					Port:     587,
					Username: "user",
					Password: "password",
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			service, err := NewEmailService(tt.config)

			if err == nil {
				t.Fatal("expected configuration error")
			}
			if service != nil {
				t.Fatal("expected nil email service on configuration error")
			}
		})
	}
}

func TestNewEmailServiceAcceptsValidConfiguration(t *testing.T) {
	cfg := &models.Config{
		SMTP: models.SMTPConfig{
			Host:     "smtp.example.com",
			Port:     587,
			Username: "user",
			Password: "password",
			From:     "sender@example.com",
		},
	}

	service, err := NewEmailService(cfg)
	if err != nil {
		t.Fatalf("NewEmailService() error = %v", err)
	}

	if service == nil {
		t.Fatal("expected initialized email service")
	}
	if service.host != cfg.SMTP.Host {
		t.Errorf("host = %q, want %q", service.host, cfg.SMTP.Host)
	}
	if service.port != cfg.SMTP.Port {
		t.Errorf("port = %d, want %d", service.port, cfg.SMTP.Port)
	}
}
