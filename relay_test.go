package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/mail"
	"net/textproto"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
)

func testRelay(t *testing.T, cfg *appConfig, transport roundTripFunc) string {
	t.Helper()
	h := &graphMailHandler{config: cfg, timeout: time.Second, client: &http.Client{Transport: transport},
		cred: tokenCredentialFunc(func(context.Context, policy.TokenRequestOptions) (azcore.AccessToken, error) {
			return azcore.AccessToken{Token: "test-token"}, nil
		})}
	server := newSMTPServer(&smtpBackend{config: cfg, ctx: context.Background(), handler: h}, cfg)
	l := testListener(t)
	done := make(chan error, 1)
	go func() { done <- server.Serve(l) }()
	t.Cleanup(func() { server.Close(); <-done })
	return l.Addr().String()
}

func TestRelayTransactions(t *testing.T) {
	cfg := testServerConfig()
	cfg.MaxRecipients = 1
	cfg.MaxMessageBytes = 256
	messages := make(chan string, 2)
	addr := testRelay(t, cfg, func(req *http.Request) (*http.Response, error) {
		raw, err := io.ReadAll(base64.NewDecoder(base64.StdEncoding, req.Body))
		if err != nil {
			return nil, err
		}
		select {
		case messages <- string(raw):
		default:
			t.Error("unexpected Graph submission")
		}
		return graphResponse(req, 202, ""), nil
	})
	conn, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(4 * time.Second))
	c := textproto.NewConn(conn)
	command := func(code int, line string) {
		t.Helper()
		if line != "" {
			if err := c.PrintfLine("%s", line); err != nil {
				t.Fatal(err)
			}
		}
		if _, _, err := c.ReadResponse(code); err != nil {
			t.Fatalf("%q: %v", line, err)
		}
	}
	command(220, "")
	command(250, "EHLO localhost")
	auth := func(password string) string {
		return "AUTH PLAIN " + base64.StdEncoding.EncodeToString([]byte("\x00"+cfg.SenderEmail+"\x00"+password))
	}
	command(454, auth("wrong"))
	command(530, "MAIL FROM:<sender@example.com>")
	command(235, auth(cfg.SenderPassword))
	command(552, "MAIL FROM:<sender@example.com> SIZE=257")
	begin := func(recipient string) {
		command(250, "MAIL FROM:<sender@example.com>")
		command(250, "RCPT TO:<"+recipient+"@example.com>")
	}
	command(502, "BDAT 6 LAST\r\nNOOP")
	begin("large")
	command(552, "BDAT 257 LAST\r\n"+strings.Repeat("x", 255))
	begin("malformed")
	command(354, "DATA")
	if err := c.PrintfLine("Subject : Test\r\n\r\nbody\r\n."); err != nil {
		t.Fatal(err)
	}
	if _, reply, err := c.ReadResponse(554); err != nil || !strings.HasPrefix(reply, "5.6.0 ") {
		t.Fatalf("invalid MIME reply: %q, %v", reply, err)
	}
	begin("stale")
	command(250, "RSET")
	begin("visible")
	command(452, "RCPT TO:<extra@example.com>")
	command(354, "DATA")
	command(250, "To: extra@example.com\r\nTo: visible@example.com\r\nCc: visible@example.com\r\nBcc: extra@example.com\r\nResent-To: extra@example.com\r\n\r\nbody\r\n.")
	begin("hidden")
	command(354, "DATA")
	command(250, "plain body\r\n.")
	command(221, "QUIT")
	if len(messages) != 2 {
		t.Fatalf("got %d requests", len(messages))
	}
	first, second := <-messages, <-messages
	if strings.Contains(first, "extra") || strings.Contains(first, "stale") || strings.Count(first, "visible@example.com") != 1 || !strings.Contains(first, "To: <visible@example.com>") {
		t.Fatal(first)
	}
	if strings.Contains(second, "To:") || strings.Contains(second, "visible") || !strings.Contains(second, "Bcc: <hidden@example.com>") {
		t.Fatal(second)
	}
}

func TestRelayResponses(t *testing.T) {
	for _, tc := range []struct {
		status int
		code   string
		want   int
	}{
		{400, "ErrorInvalidRecipients", 550},
		{400, "ErrorInvalidMimeContent", 554},
		{400, "ErrorMimeContentInvalidBase64String", 554},
		{400, "ErrorMessageSizeExceeded", 552},
		{400, "unknown", 451},
		{401, "", 451},
		{403, "", 451},
		{413, "", 552},
		{429, "", 451},
		{503, "", 451},
	} {
		t.Run(fmt.Sprint(tc.status, tc.code), func(t *testing.T) {
			var logs bytes.Buffer
			old := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
			defer slog.SetDefault(old)
			cfg := testServerConfig()
			addr := testRelay(t, cfg, func(req *http.Request) (*http.Response, error) {
				resp := graphResponse(req, tc.status, fmt.Sprintf(`{"error":{"code":"%s","message":"private"}}`, tc.code))
				resp.Header.Set("Retry-After", "60")
				return resp, nil
			})
			err := sendTestMessage(addr, cfg)
			if err == nil || !strings.Contains(err.Error(), fmt.Sprint(tc.want)) {
				t.Fatalf("got %v, want %d", err, tc.want)
			}
			for _, secret := range []string{"private", "example.com", "test-token", "Hello", "password"} {
				if strings.Contains(logs.String()+err.Error(), secret) {
					t.Fatalf("leaked %q", secret)
				}
			}
			if !strings.Contains(logs.String(), fmt.Sprintf(`"graph_status":%d`, tc.status)) {
				t.Fatal(logs.String())
			}
			if tc.status == 429 && !strings.Contains(logs.String(), `"retry_at"`) {
				t.Fatal(logs.String())
			}
		})
	}
}

func TestThrottleOnlyAffectsRejectedSubmission(t *testing.T) {
	cfg := testServerConfig()
	var calls atomic.Int32
	addr := testRelay(t, cfg, func(req *http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			resp := graphResponse(req, http.StatusTooManyRequests, "")
			resp.Header.Set("Retry-After", "60")
			return resp, nil
		}
		return graphResponse(req, http.StatusAccepted, ""), nil
	})
	if err := sendTestMessage(addr, cfg); err == nil || !strings.Contains(err.Error(), "451") {
		t.Fatalf("expected temporary rejection, got %v", err)
	}
	if err := sendTestMessage(addr, cfg); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 {
		t.Fatalf("got %d requests, want one per submission", calls.Load())
	}
}

func TestRetryDeadline(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	for value, want := range map[string]time.Time{"60": now.Add(time.Minute), "invalid": {}, "": {}, now.Add(time.Hour).Format(http.TimeFormat): now.Add(time.Hour)} {
		if got := retryDeadline(value, now); !got.Equal(want) {
			t.Errorf("%s: %v", value, got)
		}
	}
}

func FuzzRecipients(f *testing.F) {
	f.Add("To: hidden@example.com\r\nCc: other@example.com\r\n\r\nbody")
	f.Add("plain")
	f.Fuzz(func(t *testing.T, raw string) {
		msg, err := parseMessage([]byte(raw), nil, []mail.Address{{Address: "hidden@example.com"}, {Address: "hidden@example.com"}})
		if err != nil {
			return
		}
		count := 0
		for _, field := range []string{"To", "Cc", "Bcc"} {
			for _, value := range msg.Header[field] {
				list, err := mail.ParseAddressList(value)
				if err != nil {
					t.Fatal(err)
				}
				for _, a := range list {
					if a.Address != "hidden@example.com" {
						t.Fatal(a)
					}
					count++
				}
			}
		}
		if count != 1 {
			t.Fatal(msg.Header)
		}
	})
}

type interruptedHandler struct{}

func (interruptedHandler) handleMessage(context.Context, *mail.Message) error { panic("private") }

func TestInterruptedSubmissionLog(t *testing.T) {
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	defer slog.SetDefault(old)
	s := newTestSessionWithT(t)
	s.auth = true
	s.sender = mustAddress(t, "sender@example.com")
	s.recipients = []mail.Address{*mustAddress(t, "recipient@example.com")}
	s.handler = interruptedHandler{}
	before := activeSubmissions.Load()
	defer func() {
		if recover() != "private" {
			t.Fatal("handler panic did not propagate")
		}
		if activeSubmissions.Load() != before || !strings.Contains(logs.String(), "submission interrupted") || strings.Contains(logs.String(), "status") || strings.Contains(logs.String(), "private") {
			t.Fatal(logs.String())
		}
	}()
	_ = s.Data(strings.NewReader("plain"))
}

func TestMergedRecipientLines(t *testing.T) {
	var raw strings.Builder
	var recipients []mail.Address
	for i := range 50 {
		addr := mail.Address{Address: fmt.Sprintf("recipient-%02d@a-long-domain.example.com", i)}
		recipients = append(recipients, addr)
		if i < 25 {
			fmt.Fprintf(&raw, "To: \"Last, First\" <%s>\r\n", addr.Address)
		}
	}
	raw.WriteString("\r\nbody")
	msg, err := parseMessage([]byte(raw.String()), nil, recipients)
	if err != nil {
		t.Fatal(err)
	}
	wire, err := encodeMailMessage(msg)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range bytes.Split(wire, []byte("\r\n")) {
		if len(line) > 998 {
			t.Fatalf("line is %d bytes", len(line))
		}
	}
	parsed, err := mail.ReadMessage(bytes.NewReader(wire))
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"To", "Bcc"} {
		if got := addressList(t, parsed, field); len(got) != 25 {
			t.Fatalf("%s: got %d addresses", field, len(got))
		}
	}
}
