package notifications

import (
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"html/template"
	"net"
	"net/smtp"
	"strings"
	"time"

	"github.com/mtariq99/retrievion/models"
)

const emailSendTimeout = 20 * time.Second

type EmailService struct {
	host     string
	port     int
	username string
	password string
	from     string
	auth     smtp.Auth
}

func NewEmailService(cfg *models.Config) (*EmailService, error) {
	if cfg == nil {
		return nil, fmt.Errorf("SMTP configuration is missing")
	}

	if strings.TrimSpace(cfg.SMTP.Host) == "" {
		return nil, fmt.Errorf("SMTP_HOST is required but not set")
	}
	if cfg.SMTP.Port < 1 || cfg.SMTP.Port > 65535 {
		return nil, fmt.Errorf("SMTP_PORT must be between 1 and 65535")
	}
	if strings.TrimSpace(cfg.SMTP.Username) == "" {
		return nil, fmt.Errorf("SMTP_USERNAME is required but not set")
	}
	if strings.TrimSpace(cfg.SMTP.Password) == "" {
		return nil, fmt.Errorf("SMTP_PASSWORD is required but not set")
	}
	if strings.TrimSpace(cfg.SMTP.From) == "" {
		return nil, fmt.Errorf("SMTP_FROM is required but not set")
	}

	auth := smtp.PlainAuth(
		"",
		cfg.SMTP.Username,
		cfg.SMTP.Password,
		cfg.SMTP.Host,
	)

	return &EmailService{
		host:     cfg.SMTP.Host,
		port:     cfg.SMTP.Port,
		username: cfg.SMTP.Username,
		password: cfg.SMTP.Password,
		from:     cfg.SMTP.From,
		auth:     auth,
	}, nil
}

func (e *EmailService) SendEmailVerificationOTP(to, name, otp string) error {
	body, err := e.renderTemplate(emailVerificationTemplate, OTPTemplateData{
		OTP:     otp,
		Title:   "Verify Your Email Address",
		Message: "To complete your Retrievion registration, use the one-time code below. Do not share this code with anyone.",
		Name:    name,
		Year:    time.Now().Year(),
	})
	if err != nil {
		return fmt.Errorf("failed to render verification template: %w", err)
	}

	return e.send(to, "Verify your Retrievion account", body)
}

func (e *EmailService) SendForgotPasswordOTP(to, name, otp string) error {
	body, err := e.renderTemplate(emailVerificationTemplate, OTPTemplateData{
		OTP:     otp,
		Title:   "Reset Your Password",
		Message: "We received a request to reset your Retrievion password. Use the one-time code below to proceed.",
		Name:    name,
		Year:    time.Now().Year(),
	})
	if err != nil {
		return fmt.Errorf("failed to render forgot password template: %w", err)
	}

	return e.send(to, "Reset your Retrievion password", body)
}

func (e *EmailService) SendUserInvitation(ctx context.Context, to string, data models.UserInvitationTemplateData) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	body, err := e.renderTemplate(userInvitationTemplate, data)
	if err != nil {
		return fmt.Errorf("failed to render user invitation template: %w", err)
	}

	return e.sendContext(ctx, to, "You're invited to join Retrievion", body)
}

func (e *EmailService) send(to, subject, htmlBody string) error {
	ctx, cancel := context.WithTimeout(context.Background(), emailSendTimeout)
	defer cancel()

	return e.sendContext(ctx, to, subject, htmlBody)
}

func (e *EmailService) sendContext(ctx context.Context, to string, subject string, htmlBody string) error {
	if e == nil {
		return fmt.Errorf("email service is not initialized")
	}
	if ctx == nil {
		return fmt.Errorf("SMTP context is nil")
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	addr := net.JoinHostPort(e.host, fmt.Sprintf("%d", e.port))

	dialer := net.Dialer{}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fmt.Errorf("connect to SMTP server: %w", ctxErr)
		}
		return fmt.Errorf("connect to SMTP server: %w", err)
	}
	defer conn.Close()

	// Closing the connection interrupts SMTP operations when the
	// context is cancelled, even if it has no deadline.
	stopCancellation := context.AfterFunc(ctx, func() {
		_ = conn.Close()
	})
	defer stopCancellation()

	if deadline, ok := ctx.Deadline(); ok {
		if err := conn.SetDeadline(deadline); err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return fmt.Errorf("set SMTP connection deadline: %w", ctxErr)
			}
			return fmt.Errorf("set SMTP connection deadline: %w", err)
		}
	}

	client, err := smtp.NewClient(conn, e.host)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fmt.Errorf("create SMTP client: %w", ctxErr)
		}
		return fmt.Errorf("create SMTP client: %w", err)
	}
	defer client.Close()

	// Upgrade to TLS when the SMTP server supports STARTTLS.
	if ok, _ := client.Extension("STARTTLS"); ok {
		tlsConfig := &tls.Config{
			ServerName: e.host,
			MinVersion: tls.VersionTLS12,
		}
		if err := client.StartTLS(tlsConfig); err != nil {
			return smtpOperationError(ctx, "start SMTP TLS", err)
		}
	}

	if e.auth != nil {
		if err := client.Auth(e.auth); err != nil {
			return smtpOperationError(ctx, "authenticate SMTP client", err)
		}
	}

	if err := client.Mail(e.username); err != nil {
		return smtpOperationError(ctx, "set SMTP sender", err)
	}

	if err := client.Rcpt(to); err != nil {
		return smtpOperationError(ctx, "set SMTP recipient", err)
	}

	writer, err := client.Data()
	if err != nil {
		return smtpOperationError(ctx, "start SMTP message data", err)
	}

	headers := fmt.Sprintf(
		"From: %s\r\nTo: %s\r\nSubject: %s\r\nMIME-Version: 1.0\r\nContent-Type: text/html; charset=UTF-8\r\n\r\n",
		e.from,
		to,
		subject,
	)

	if _, err := fmt.Fprintf(writer, "%s%s", headers, htmlBody); err != nil {
		_ = writer.Close()
		return smtpOperationError(ctx, "write SMTP message ", err)
	}

	if err := writer.Close(); err != nil {
		return smtpOperationError(ctx, "finish SMTP message ", err)
	}

	// A successful DATA response means the SMTP server accepted the message.
	// QUIT is session cleanup; its failure must not trigger a message retry.
	_ = client.Quit()

	return nil
}

func smtpOperationError(ctx context.Context, operation string, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return fmt.Errorf("%s: %w", operation, ctxErr)
	}

	// The network deadline can fire just before the context timer
	// updates ctx.Err(). Normalize that timing window.
	if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
		return fmt.Errorf("%s: %w", operation, context.DeadlineExceeded)
	}

	return fmt.Errorf("%s: %w", operation, err)
}

type OTPTemplateData struct {
	OTP     string
	Title   string
	Message string
	Name    string
	Year    int
}

func (e *EmailService) renderTemplate(tmpl string, data any) (string, error) {
	t, err := template.New("email").Parse(tmpl)
	if err != nil {
		return "", fmt.Errorf("failed to parse template: %w", err)
	}

	var buf bytes.Buffer
	if err := t.Execute(&buf, data); err != nil {
		return "", fmt.Errorf("failed to execute template: %w", err)
	}

	return buf.String(), nil
}

const emailVerificationTemplate = `
<!DOCTYPE html>
<html lang="en">
<head>
  <meta charset="UTF-8">
  <meta name="viewport" content="width=device-width, initial-scale=1.0">
  <title>{{.Title}}</title>
  <style>
    * { margin: 0; padding: 0; box-sizing: border-box; }

    body {
      font-family: -apple-system, BlinkMacSystemFont, 'Segoe UI', Roboto, 'Helvetica Neue', Arial, sans-serif;
      background-color: #f0f2f5;
      color: #1a1a1a;
    }

    .wrapper {
      width: 100%;
      padding: 48px 16px;
    }

    .container {
      max-width: 520px;
      margin: 0 auto;
      background: #ffffff;
      border-radius: 12px;
      overflow: hidden;
      box-shadow: 0 2px 8px rgba(0,0,0,0.06);
    }

    /* Header */
    .header {
      background: #0f0f0f;
      padding: 28px 40px;
      display: flex;
      align-items: center;
      gap: 10px;
    }

    .logo-mark {
      width: 32px;
      height: 32px;
      background: #ffffff;
      border-radius: 8px;
      display: inline-flex;
      align-items: center;
      justify-content: center;
      font-size: 16px;
      font-weight: 800;
      color: #0f0f0f;
      letter-spacing: -1px;
    }

    .logo-name {
      font-size: 20px;
      font-weight: 700;
      color: #ffffff;
      letter-spacing: -0.3px;
    }

    /* Body */
    .body {
      padding: 40px 40px 32px;
    }

    .greeting {
      font-size: 15px;
      color: #555;
      margin-bottom: 6px;
    }

    .title {
      font-size: 24px;
      font-weight: 700;
      color: #0f0f0f;
      margin-bottom: 16px;
      letter-spacing: -0.4px;
    }

    .message {
      font-size: 15px;
      line-height: 1.6;
      color: #555;
      margin-bottom: 32px;
    }

    /* OTP Box */
    .otp-label {
      font-size: 11px;
      font-weight: 600;
      letter-spacing: 1.2px;
      text-transform: uppercase;
      color: #999;
      margin-bottom: 10px;
    }

    .otp-box {
      background: #f7f7f7;
      border: 1px solid #e8e8e8;
      border-radius: 10px;
      padding: 24px;
      text-align: center;
      margin-bottom: 24px;
    }

    .otp-code {
      font-size: 40px;
      font-weight: 800;
      letter-spacing: 14px;
      color: #0f0f0f;
      font-variant-numeric: tabular-nums;
    }

    .otp-expiry {
      margin-top: 10px;
      font-size: 13px;
      color: #999;
    }

    .otp-expiry span {
      color: #e05c2a;
      font-weight: 600;
    }

    /* Warning */
    .warning {
      background: #fffbf0;
      border: 1px solid #fde68a;
      border-radius: 8px;
      padding: 14px 16px;
      font-size: 13px;
      color: #92710a;
      line-height: 1.5;
      margin-bottom: 32px;
    }

    .warning strong {
      color: #78590a;
    }

    .divider {
      border: none;
      border-top: 1px solid #f0f0f0;
      margin-bottom: 24px;
    }

    .ignore-note {
      font-size: 13px;
      color: #aaa;
      line-height: 1.5;
    }

    /* Footer */
    .footer {
      background: #fafafa;
      border-top: 1px solid #f0f0f0;
      padding: 24px 40px;
      text-align: center;
    }

    .footer-brand {
      font-size: 13px;
      font-weight: 600;
      color: #0f0f0f;
      margin-bottom: 6px;
    }

    .footer-links {
      font-size: 12px;
      color: #bbb;
      margin-bottom: 8px;
    }

    .footer-links a {
      color: #bbb;
      text-decoration: none;
      margin: 0 8px;
    }

    .footer-links a:hover {
      color: #888;
    }

    .footer-copy {
      font-size: 11px;
      color: #ccc;
    }
  </style>
</head>
<body>
  <div class="wrapper">
    <div class="container">

      <!-- Header -->
      <div class="header">
        <div class="logo-mark">V</div>
        <div class="logo-name">Retrievion</div>
      </div>

      <!-- Body -->
      <div class="body">
        <div class="greeting">Hello, {{.Name}}</div>
        <div class="title">{{.Title}}</div>
        <div class="message">{{.Message}}</div>

        <div class="otp-label">Your one-time code</div>
        <div class="otp-box">
          <div class="otp-code">{{.OTP}}</div>
          <div class="otp-expiry">Expires in <span>10 minutes</span></div>
        </div>

        <div class="warning">
          <strong>Never share this code.</strong> Retrievion will never ask for your OTP via phone, chat, or email.
        </div>

        <hr class="divider">

        <div class="ignore-note">
          If you didn't request this, you can safely ignore this email.
          Someone may have entered your email address by mistake.
        </div>
      </div>

      <!-- Footer -->
      <div class="footer">
        <div class="footer-brand">Retrievion</div>
        <div class="footer-links">
          <a href="#">Privacy Policy</a>
          <a href="#">Terms of Service</a>
          <a href="#">Support</a>
        </div>
        <div class="footer-copy">&copy; {{.Year}} Retrievion. All rights reserved.</div>
      </div>

    </div>
  </div>
</body>
</html>
`

const userInvitationTemplate = `
<!DOCTYPE html>
<html lang="en">
<head>
  <meta charset="UTF-8">
  <meta name="viewport" content="width=device-width, initial-scale=1.0">
  <title>{{.Title}}</title>
  <style>
    * { margin: 0; padding: 0; box-sizing: border-box; }

    body {
      font-family: -apple-system, BlinkMacSystemFont, 'Segoe UI', Roboto, 'Helvetica Neue', Arial, sans-serif;
      background-color: #f0f2f5;
      color: #1a1a1a;
    }

    .wrapper {
      width: 100%;
      padding: 48px 16px;
    }

    .container {
      max-width: 520px;
      margin: 0 auto;
      background: #ffffff;
      border-radius: 12px;
      overflow: hidden;
      box-shadow: 0 2px 8px rgba(0,0,0,0.06);
    }

    /* Header */
    .header {
      background: #0f0f0f;
      padding: 28px 40px;
    }

    .logo-mark {
      display: inline-block;
      width: 32px;
      height: 32px;
      line-height: 32px;
      background: #ffffff;
      border-radius: 8px;
      text-align: center;
      font-size: 16px;
      font-weight: 800;
      color: #0f0f0f;
      vertical-align: middle;
    }

    .logo-name {
      display: inline-block;
      margin-left: 10px;
      font-size: 20px;
      line-height: 32px;
      font-weight: 700;
      color: #ffffff;
      vertical-align: middle;
    }

    /* Body */
    .body {
      padding: 40px 40px 32px;
    }

    .greeting {
      font-size: 15px;
      color: #555555;
      margin-bottom: 12px;
    }

    .title {
      font-size: 24px;
      line-height: 1.35;
      font-weight: 700;
      color: #0f0f0f;
      margin-bottom: 16px;
      letter-spacing: -0.4px;
    }

    .message {
      font-size: 15px;
      line-height: 1.7;
      color: #555555;
      margin-bottom: 28px;
    }

    /* Invitation details */
    .invitation-box {
      background: #f7f7f7;
      border: 1px solid #e8e8e8;
      border-radius: 10px;
      padding: 24px;
      margin-bottom: 28px;
    }

    .detail-label {
      font-size: 11px;
      font-weight: 600;
      letter-spacing: 1.2px;
      text-transform: uppercase;
      color: #999999;
      margin-bottom: 8px;
    }

    .workspace-name {
      font-size: 18px;
      font-weight: 700;
      color: #0f0f0f;
      margin-bottom: 20px;
      overflow-wrap: anywhere;
    }

    .role-row {
      border-top: 1px solid #e8e8e8;
      padding-top: 16px;
    }

    .role-value {
      display: inline-block;
      font-size: 13px;
      font-weight: 600;
      color: #333333;
      background: #ffffff;
      border: 1px solid #e0e0e0;
      border-radius: 6px;
      padding: 6px 10px;
      overflow-wrap: anywhere;
    }

    /* Invitation button */
    .button-wrapper {
      text-align: center;
      margin-bottom: 24px;
    }

    .button {
      display: inline-block;
      background: #0f0f0f;
      color: #ffffff !important;
      text-decoration: none;
      font-size: 14px;
      font-weight: 600;
      padding: 15px 28px;
      border-radius: 8px;
    }

    .expiry-note {
      font-size: 13px;
      line-height: 1.6;
      color: #777777;
      text-align: center;
      margin-bottom: 28px;
    }

    .warning {
      background: #fffbf0;
      border: 1px solid #fde68a;
      border-radius: 8px;
      padding: 14px 16px;
      font-size: 13px;
      color: #92710a;
      line-height: 1.6;
      margin-bottom: 28px;
    }

    .warning strong {
      color: #78590a;
    }

    .divider {
      border: none;
      border-top: 1px solid #f0f0f0;
      margin-bottom: 24px;
    }

    .ignore-note {
      font-size: 13px;
      color: #999999;
      line-height: 1.6;
    }

    .footer {
      background: #fafafa;
      border-top: 1px solid #f0f0f0;
      padding: 24px 40px;
      text-align: center;
    }

    .footer-brand {
      font-size: 13px;
      font-weight: 600;
      color: #0f0f0f;
      margin-bottom: 10px;
    }

    .footer-links {
      font-size: 12px;
      color: #999999;
      margin-bottom: 10px;
    }

    .footer-links a {
      display: inline-block;
      color: #888888;
      text-decoration: none;
      margin: 0 6px;
    }

    .footer-copy {
      font-size: 11px;
      color: #aaaaaa;
    }

    @media screen and (max-width: 480px) {
      .wrapper {
        padding: 20px 10px;
      }

      .header {
        padding: 24px;
      }

      .body {
        padding: 30px 24px;
      }

      .footer {
        padding: 24px;
      }

      .title {
        font-size: 22px;
      }

      .invitation-box {
        padding: 20px;
      }

      .button {
        display: block;
        text-align: center;
      }
    }
  </style>
</head>
<body>
  <div class="wrapper">
    <div class="container">

      <!-- Header -->
      <div class="header">
        <div class="logo-mark">R</div>
        <div class="logo-name">Retrievion</div>
      </div>

      <!-- Invitation body -->
      <div class="body">
        <div class="greeting">Hello, {{.Name}}</div>

        <div class="title">{{.Title}}</div>

        <div class="message">{{.Message}}</div>

        <!-- Workspace details -->
        <div class="invitation-box">
          <div class="detail-label">Workspace</div>
          <div class="workspace-name">{{.WorkspaceName}}</div>

          <div class="role-row">
            <div class="detail-label">Your assigned role</div>
            <div class="role-value">{{.Role}}</div>
          </div>
        </div>

        <!-- Accept invitation -->
        <div class="button-wrapper">
          <a class="button" href="{{.InvitationURL}}">
            Accept Invitation
          </a>
        </div>

        <div class="expiry-note">
          This invitation expires in <strong>{{.Expiry}}</strong>.
          Please accept it before it expires.
        </div>

        <div class="warning">
          <strong>Security notice:</strong>
          This invitation was sent to {{.Email}}.
          If you were not expecting it, you can safely ignore this email.
        </div>

        <hr class="divider">

        <div class="ignore-note">
          If the button above doesn't work, copy and paste the following link
          into your browser:<br>
          {{.InvitationURL}}
        </div>
      </div>

      <!-- Footer -->
      <div class="footer">
        <div class="footer-brand">Retrievion</div>
        <div class="footer-links">
          <a href="{{.PrivacyURL}}">Privacy Policy</a>
          <a href="{{.TermsURL}}">Terms of Service</a>
          <a href="{{.SupportURL}}">Support</a>
        </div>
        <div class="footer-copy">
          &copy; {{.Year}} Retrievion. All rights reserved.
        </div>
      </div>

    </div>
  </div>
</body>
</html>
`
