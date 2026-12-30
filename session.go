package main

import (
	"bytes"
	"context"
	"crypto/subtle"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/mail"
	"strings"
	"sync/atomic"
	"time"

	"github.com/emersion/go-sasl"
	"github.com/emersion/go-smtp"
)

// messageHandler defines the interface for processing SMTP messages.
type messageHandler interface {
	handleMessage(ctx context.Context, msg *mail.Message) error
}

// smtpSession manages SMTP session state and implements SMTP command handlers.
type smtpSession struct {
	config  *appConfig
	ctx     context.Context
	handler messageHandler

	auth       bool
	sender     *mail.Address
	recipients []mail.Address
}

// AuthMechanisms returns the supported authentication mechanisms. Only PLAIN is supported.
func (s *smtpSession) AuthMechanisms() []string {
	return []string{sasl.Plain}
}

func (s *smtpSession) Auth(mech string) (sasl.Server, error) {
	return sasl.NewPlainServer(func(identity, username, password string) error {
		usernameMatch := subtle.ConstantTimeCompare([]byte(username), []byte(s.config.SenderEmail)) == 1
		passwordMatch := subtle.ConstantTimeCompare([]byte(password), []byte(s.config.SenderPassword)) == 1
		if !usernameMatch || !passwordMatch {
			return errors.New("invalid username or password")
		}

		s.auth = true
		return nil
	}), nil
}

func (s *smtpSession) Mail(from string, opts *smtp.MailOptions) error {
	if !s.auth {
		err := newSMTPError(530, smtp.EnhancedCode{5, 7, 0}, "authentication required")
		return err
	}

	// Only allow one sender per SMTP transaction; MAIL FROM must be first.
	if s.sender != nil {
		err := newSMTPError(503, smtp.EnhancedCode{5, 5, 1}, "sender already specified")
		return err
	}
	if len(s.recipients) > 0 {
		err := newSMTPError(503, smtp.EnhancedCode{5, 5, 1}, "bad sequence of commands: MAIL FROM after RCPT TO")
		return err
	}

	addr, err := mail.ParseAddress(from)
	if err != nil {
		smtpErr := newSMTPError(550, smtp.EnhancedCode{5, 1, 7}, "invalid sender address")
		return smtpErr
	}
	s.sender = addr

	return nil
}

func (s *smtpSession) Rcpt(to string, opts *smtp.RcptOptions) error {
	if !s.auth {
		err := newSMTPError(530, smtp.EnhancedCode{5, 7, 0}, "authentication required")
		return err
	}

	// RCPT TO is not allowed before MAIL FROM.
	if s.sender == nil {
		err := newSMTPError(503, smtp.EnhancedCode{5, 5, 1}, "bad sequence of commands: RCPT TO before MAIL FROM")
		return err
	}
	// Validate recipient address before accepting.
	addr, err := mail.ParseAddress(to)
	if err != nil {
		smtpErr := newSMTPError(550, smtp.EnhancedCode{5, 1, 3}, "invalid recipient address")
		return smtpErr
	}

	s.recipients = append(s.recipients, *addr)

	return nil
}

type submissionKey struct{}

var submissionID, activeSubmissions atomic.Int64

func (s *smtpSession) Data(r io.Reader) (result error) {
	if !s.auth {
		err := newSMTPError(530, smtp.EnhancedCode{5, 7, 0}, "authentication required")
		return err
	}
	if s.sender == nil {
		err := newSMTPError(503, smtp.EnhancedCode{5, 5, 1}, "sender not specified")
		return err
	}
	if len(s.recipients) == 0 {
		err := newSMTPError(503, smtp.EnhancedCode{5, 5, 1}, "no recipients specified")
		return err
	}

	start := time.Now()
	id := submissionID.Add(1)
	activeSubmissions.Add(1)
	accepted := false
	var deliveryErr error
	var size int
	defer func() {
		activeSubmissions.Add(-1)
		if !accepted && result == nil {
			slog.ErrorContext(s.ctx, "submission interrupted", "id", id, "elapsed", time.Since(start), "active", activeSubmissions.Load())
			return
		}
		logSubmission(s.ctx, id, size, len(s.recipients), time.Since(start), result, deliveryErr)
	}()
	b, err := io.ReadAll(r)
	size = len(b)
	if err != nil {
		var smtpErr *smtp.SMTPError
		if errors.As(err, &smtpErr) {
			return smtpErr
		}
		reportError(s.ctx, errors.New("SMTP read failed"))
		return newSMTPError(451, smtp.EnhancedCode{4, 3, 0}, "unable to read message data")
	}

	msg, err := parseMessage(b, s.sender, s.recipients)
	if err != nil {
		return invalidMessageReply()
	}

	deliveryErr = s.handler.handleMessage(context.WithValue(s.ctx, submissionKey{}, id), msg)
	if deliveryErr == nil {
		accepted = true
		return nil
	}
	reply := deliveryReply(deliveryErr)
	if reply.Code == 451 && !errors.Is(deliveryErr, context.Canceled) {
		var failure *graphError
		if !errors.As(deliveryErr, &failure) {
			reportError(s.ctx, errors.New("upstream submission failed"))
		} else if failure.status != http.StatusTooManyRequests {
			reportError(s.ctx, failure)
		}
	}
	return reply
}

func logSubmission(ctx context.Context, id int64, size, recipients int, elapsed time.Duration, result, deliveryErr error) {
	status := 250
	var reply *smtp.SMTPError
	if errors.As(result, &reply) {
		status = reply.Code
	}
	level := slog.LevelInfo
	if result != nil {
		level = slog.LevelWarn
	}
	logger := slog.With("id", id, "bytes", size, "recipients", recipients, "elapsed", elapsed, "active", activeSubmissions.Load(), "smtp_status", status)
	var failure *graphError
	switch {
	case result == nil:
		logger = logger.With("graph_status", http.StatusAccepted)
	case errors.As(deliveryErr, &failure):
		logger = logger.With("graph_status", failure.status)
		if !failure.retryAt.IsZero() {
			logger = logger.With("retry_at", failure.retryAt)
		}
	case errors.Is(deliveryErr, context.DeadlineExceeded):
		logger = logger.With("outcome", "timeout")
	case deliveryErr != nil:
		logger = logger.With("outcome", "upstream_failure")
	}
	logger.Log(ctx, level, "submission")
}

func (s *smtpSession) Reset() {
	s.sender = nil
	s.recipients = nil
}

func (s *smtpSession) Logout() error {
	return nil
}

func parseMessage(raw []byte, sender *mail.Address, recipients []mail.Address) (*mail.Message, error) {
	msg, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		msg = &mail.Message{Header: mail.Header{"Subject": {"(no subject)"}, "Content-Type": {"text/plain; charset=utf-8"}}, Body: bytes.NewReader(raw)}
	}
	if sender != nil && !headerContainsAddress(msg.Header, "From", sender.Address) {
		msg.Header["From"] = []string{sender.String()}
	}
	if err := reconcileRecipients(msg.Header, recipients); err != nil {
		return nil, err
	}
	return msg, nil
}

// Reserve the longest recipient prefix ("Bcc: ") and a trailing comma.
const maxMailboxBytes = 998 - len("Bcc: ") - 1

// The envelope controls delivery. Headers only choose visibility and display names.
func reconcileRecipients(header mail.Header, recipients []mail.Address) error {
	remaining := make(map[string]bool, len(recipients))
	for _, addr := range recipients {
		if len(addr.String()) > maxMailboxBytes {
			return errors.New("recipient address too long")
		}
		remaining[addr.Address] = true
	}
	for key, values := range header {
		if strings.TrimSpace(key) != key || strings.ContainsAny(key, "\r\n") {
			return errors.New("invalid header name")
		}
		for _, value := range values {
			if strings.ContainsAny(value, "\r\n") {
				return errors.New("invalid header value")
			}
		}
	}
	for _, field := range []string{"To", "Cc"} {
		values := header[field]
		delete(header, field)
		var kept []string
		for _, value := range values {
			list, err := mail.ParseAddressList(value)
			if err != nil {
				continue
			}
			for _, addr := range list {
				if remaining[addr.Address] {
					if len(addr.String()) > maxMailboxBytes {
						addr.Name = ""
					}
					kept = append(kept, addr.String())
					delete(remaining, addr.Address)
				}
			}
		}
		if len(kept) > 0 {
			header[field] = []string{foldRecipients(kept)}
		}
	}
	for _, field := range []string{"Bcc", "Resent-To", "Resent-Cc", "Resent-Bcc"} {
		delete(header, field)
	}
	var hidden []string
	for _, addr := range recipients {
		if remaining[addr.Address] {
			hidden = append(hidden, addr.String())
			delete(remaining, addr.Address)
		}
	}
	if len(hidden) > 0 {
		header["Bcc"] = []string{foldRecipients(hidden)}
	}
	return nil
}

// Fold only between complete mailboxes, preserving quoted display names.
func foldRecipients(addresses []string) string {
	value := strings.Join(addresses, ", ")
	if len(value)+len("Bcc: ") <= 998 {
		return value
	}
	return strings.Join(addresses, ",\r\n ")
}

func headerContainsAddress(header mail.Header, field, address string) bool {
	addrs, err := header.AddressList(field)
	if err != nil {
		return false
	}
	for _, addr := range addrs {
		if addr.Address == address {
			return true
		}
	}
	return false
}

// newSMTPError creates a new smtp.SMTPError with the given code, enhanced code, and message.
func newSMTPError(code int, enhanced smtp.EnhancedCode, message string) *smtp.SMTPError {
	return &smtp.SMTPError{
		Code:         code,
		EnhancedCode: enhanced,
		Message:      message,
	}
}

func invalidMessageReply() *smtp.SMTPError {
	return newSMTPError(554, smtp.EnhancedCode{5, 6, 0}, "invalid message format")
}

// Unknown errors remain temporary so that configuration failures do not bounce mail.
func deliveryReply(err error) *smtp.SMTPError {
	var failure *graphError
	if errors.As(err, &failure) {
		switch {
		case failure.status == http.StatusRequestEntityTooLarge || failure.code == "ErrorMessageSizeExceeded":
			return newSMTPError(552, smtp.EnhancedCode{5, 3, 4}, "message too large")
		case failure.code == "ErrorInvalidRecipients":
			return newSMTPError(550, smtp.EnhancedCode{5, 1, 3}, "invalid recipients")
		case failure.code == "ErrorInvalidMimeContent" || failure.code == "ErrorMimeContentInvalidBase64String":
			return invalidMessageReply()
		case failure.status == http.StatusTooManyRequests:
			return newSMTPError(451, smtp.EnhancedCode{4, 7, 0}, "temporarily throttled")
		}
	}
	return newSMTPError(451, smtp.EnhancedCode{4, 3, 0}, "message delivery failed")
}
