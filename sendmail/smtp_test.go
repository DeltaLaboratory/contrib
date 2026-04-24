package sendmail

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net"
	netmail "net/mail"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBuildMIME_RoundTrip(t *testing.T) {
	body, err := buildMIME(
		Address{Name: "Example", Address: "from@example.com"},
		"example.com",
		Message{
			To:      []Address{{Name: "User", Address: "user@example.net"}},
			Subject: "hello",
			Text:    "plain body",
			HTML:    "<p>html body</p>",
		},
	)
	require.NoError(t, err)

	parsed, err := netmail.ReadMessage(bytes.NewReader(body))
	require.NoError(t, err)

	assert.Equal(t, `"Example" <from@example.com>`, parsed.Header.Get("From"))
	assert.Equal(t, `"User" <user@example.net>`, parsed.Header.Get("To"))

	messageID := parsed.Header.Get("Message-ID")
	assert.True(t, strings.HasPrefix(messageID, "<"), "Message-ID = %q", messageID)
	assert.True(t, strings.HasSuffix(messageID, "@example.com>"), "Message-ID = %q", messageID)

	assert.True(t, strings.HasPrefix(parsed.Header.Get("Content-Type"), "multipart/alternative"))

	raw, err := io.ReadAll(parsed.Body)
	require.NoError(t, err)
	assert.Contains(t, string(raw), "plain body")
	assert.Contains(t, string(raw), "html body")
}

func TestBuildMIME_BCCOnly_UsesUndisclosedRecipients(t *testing.T) {
	body, err := buildMIME(
		Address{Address: "from@example.com"},
		"example.com",
		Message{
			BCC:     []Address{{Address: "a@example.net"}, {Address: "b@example.net"}},
			Subject: "batch",
			Text:    "x",
			HTML:    "<p>x</p>",
		},
	)
	require.NoError(t, err)

	assert.Contains(t, string(body), "To: undisclosed-recipients:;\r\n")
	assert.NotContains(t, string(body), "a@example.net")
	assert.NotContains(t, string(body), "b@example.net")
}

func TestBuildMIME_RejectsHeaderInjection(t *testing.T) {
	tests := []struct {
		name    string
		from    Address
		message Message
	}{
		{
			name:    "subject CRLF",
			from:    Address{Address: "from@example.com"},
			message: Message{To: []Address{{Address: "u@example.net"}}, Subject: "ok\r\nBcc: attacker@evil.com", Text: "t", HTML: "h"},
		},
		{
			name:    "from name newline",
			from:    Address{Name: "Foo\nBar", Address: "from@example.com"},
			message: Message{To: []Address{{Address: "u@example.net"}}, Subject: "s", Text: "t", HTML: "h"},
		},
		{
			name:    "to address CR",
			from:    Address{Address: "from@example.com"},
			message: Message{To: []Address{{Address: "u@example.net\rEvil: x"}}, Subject: "s", Text: "t", HTML: "h"},
		},
		{
			name: "custom header CRLF",
			from: Address{Address: "from@example.com"},
			message: Message{
				To:      []Address{{Address: "u@example.net"}},
				Subject: "s", Text: "t", HTML: "h",
				Headers: []Header{{Name: "X-Foo", Value: "ok\r\nBcc: attacker@evil"}},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := buildMIME(tt.from, "example.com", tt.message)
			assert.Error(t, err)
		})
	}
}

func TestBuildMIME_TextOnly_SinglePart(t *testing.T) {
	body, err := buildMIME(
		Address{Address: "from@example.com"},
		"example.com",
		Message{To: []Address{{Address: "u@example.net"}}, Subject: "t", Text: "plain only"},
	)
	require.NoError(t, err)

	parsed, err := netmail.ReadMessage(bytes.NewReader(body))
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(parsed.Header.Get("Content-Type"), "text/plain"),
		"Content-Type = %q", parsed.Header.Get("Content-Type"))
	assert.Equal(t, "quoted-printable", parsed.Header.Get("Content-Transfer-Encoding"))
	raw, _ := io.ReadAll(parsed.Body)
	assert.Contains(t, string(raw), "plain only")
}

func TestBuildMIME_HTMLOnly_SinglePart(t *testing.T) {
	body, err := buildMIME(
		Address{Address: "from@example.com"},
		"example.com",
		Message{To: []Address{{Address: "u@example.net"}}, Subject: "t", HTML: "<p>html only</p>"},
	)
	require.NoError(t, err)

	parsed, err := netmail.ReadMessage(bytes.NewReader(body))
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(parsed.Header.Get("Content-Type"), "text/html"),
		"Content-Type = %q", parsed.Header.Get("Content-Type"))
}

func TestBuildMIME_Attachment(t *testing.T) {
	attachmentContent := []byte("hello attachment content")
	body, err := buildMIME(
		Address{Address: "from@example.com"},
		"example.com",
		Message{
			To: []Address{{Address: "u@example.net"}}, Subject: "s",
			Text: "body",
			Attachments: []Attachment{{
				Filename:    "report.txt",
				ContentType: "text/plain",
				Content:     attachmentContent,
			}},
		},
	)
	require.NoError(t, err)

	parsed, err := netmail.ReadMessage(bytes.NewReader(body))
	require.NoError(t, err)

	mediaType, params, err := mime.ParseMediaType(parsed.Header.Get("Content-Type"))
	require.NoError(t, err)
	assert.Equal(t, "multipart/mixed", mediaType)

	mpr := multipart.NewReader(parsed.Body, params["boundary"])
	foundBody := false
	foundAttachment := false
	for {
		part, err := mpr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		require.NoError(t, err)
		ct := part.Header.Get("Content-Type")
		switch {
		case strings.HasPrefix(ct, "text/plain") && part.Header.Get("Content-Disposition") == "":
			foundBody = true
		case strings.Contains(ct, "text/plain") && strings.Contains(part.Header.Get("Content-Disposition"), "attachment"):
			foundAttachment = true
			assert.Equal(t, "base64", part.Header.Get("Content-Transfer-Encoding"))
			raw, _ := io.ReadAll(part)
			decoded, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(strings.ReplaceAll(string(raw), "\r\n", ""), "\n", ""))
			require.NoError(t, err)
			assert.Equal(t, attachmentContent, decoded)
		}
	}
	assert.True(t, foundBody, "body part missing")
	assert.True(t, foundAttachment, "attachment part missing")
}

func TestBuildMIME_InlineImage(t *testing.T) {
	body, err := buildMIME(
		Address{Address: "from@example.com"},
		"example.com",
		Message{
			To: []Address{{Address: "u@example.net"}}, Subject: "s",
			HTML: `<img src="cid:logo">`,
			Attachments: []Attachment{{
				Filename:    "logo.png",
				ContentType: "image/png",
				Content:     []byte{0x89, 0x50, 0x4E, 0x47},
				Inline:      true,
				ContentID:   "logo",
			}},
		},
	)
	require.NoError(t, err)

	s := string(body)
	assert.Contains(t, s, "multipart/related")
	// Go's textproto canonicalizes to "Content-Id"; mail clients are case-insensitive.
	assert.True(t,
		strings.Contains(s, "Content-ID: <logo>") || strings.Contains(s, "Content-Id: <logo>"),
		"missing Content-ID header: %s", s)
	assert.Contains(t, s, "inline")
}

func TestBuildMIME_FoldsLongSubject(t *testing.T) {
	long := strings.Repeat("word ", 40) + "end"
	body, err := buildMIME(
		Address{Address: "from@example.com"},
		"example.com",
		Message{To: []Address{{Address: "u@example.net"}}, Subject: long, Text: "x"},
	)
	require.NoError(t, err)

	parsed, err := netmail.ReadMessage(bytes.NewReader(body))
	require.NoError(t, err)
	// netmail unfolds; verify original bytes contain CRLF+SP fold inside the Subject line.
	idx := bytes.Index(body, []byte("Subject:"))
	require.Greater(t, idx, 0)
	end := bytes.Index(body[idx:], []byte("\r\n\r\n"))
	require.Greater(t, end, 0)
	subjBlock := string(body[idx : idx+end])
	assert.Contains(t, subjBlock, "\r\n ", "subject was not folded: %q", subjBlock)

	// Round-tripped subject still round-trips to the original (whitespace-normalized).
	assert.Equal(t, long, parsed.Header.Get("Subject"))
}

func TestBuildMIME_CustomHeaders(t *testing.T) {
	body, err := buildMIME(
		Address{Address: "from@example.com"},
		"example.com",
		Message{
			To: []Address{{Address: "u@example.net"}}, Subject: "s",
			Text: "x",
			Headers: []Header{
				{Name: "List-Unsubscribe", Value: "<mailto:unsub@example.com>, <https://example.com/unsub>"},
				{Name: "List-Unsubscribe-Post", Value: "List-Unsubscribe=One-Click"},
				{Name: "Auto-Submitted", Value: "auto-generated"},
			},
		},
	)
	require.NoError(t, err)

	s := string(body)
	assert.Contains(t, s, "List-Unsubscribe:")
	assert.Contains(t, s, "List-Unsubscribe-Post: List-Unsubscribe=One-Click")
	assert.Contains(t, s, "Auto-Submitted: auto-generated")
}

func TestBuildMIME_RejectsReservedHeaders(t *testing.T) {
	for _, name := range []string{"From", "To", "Subject", "Content-Type", "Message-ID"} {
		t.Run(name, func(t *testing.T) {
			_, err := buildMIME(
				Address{Address: "from@example.com"},
				"example.com",
				Message{
					To: []Address{{Address: "u@example.net"}}, Subject: "s",
					Text:    "x",
					Headers: []Header{{Name: name, Value: "anything"}},
				},
			)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "reserved")
		})
	}
}

func TestBuildMIME_CC_ReplyTo(t *testing.T) {
	body, err := buildMIME(
		Address{Address: "from@example.com"},
		"example.com",
		Message{
			To:      []Address{{Address: "u@example.net"}},
			CC:      []Address{{Name: "Copy", Address: "cc@example.net"}},
			ReplyTo: []Address{{Address: "noreply@example.com"}},
			Subject: "s", Text: "x",
		},
	)
	require.NoError(t, err)

	parsed, err := netmail.ReadMessage(bytes.NewReader(body))
	require.NoError(t, err)
	assert.Equal(t, `"Copy" <cc@example.net>`, parsed.Header.Get("Cc"))
	assert.Equal(t, `<noreply@example.com>`, parsed.Header.Get("Reply-To"))
}

func TestBuildMIME_NoBody_Rejected(t *testing.T) {
	_, err := buildMIME(
		Address{Address: "from@example.com"},
		"example.com",
		Message{To: []Address{{Address: "u@example.net"}}, Subject: "s"},
	)
	require.Error(t, err)
}

func TestBuildMIME_EmptyRecipientAddress_Rejected(t *testing.T) {
	_, err := buildMIME(
		Address{Address: "from@example.com"},
		"example.com",
		Message{To: []Address{{Name: "Ghost"}}, Subject: "s", Text: "x"},
	)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "recipient address")
}

func TestBuildMIME_NameOnlyOmitted(t *testing.T) {
	body, err := buildMIME(
		Address{Address: "from@example.com"},
		"example.com",
		Message{To: []Address{{Address: "u@example.net"}}, Subject: "s", Text: "x"},
	)
	require.NoError(t, err)
	parsed, err := netmail.ReadMessage(bytes.NewReader(body))
	require.NoError(t, err)
	assert.Equal(t, `<from@example.com>`, parsed.Header.Get("From"))
	assert.Equal(t, `<u@example.net>`, parsed.Header.Get("To"))
}

func TestBuildMIME_InlineWithoutHTML_Rejected(t *testing.T) {
	err := validateMessage(Message{
		To:   []Address{{Address: "u@example.net"}},
		Text: "plain body only",
		Attachments: []Attachment{{
			Filename: "logo.png", Content: []byte{0x89}, Inline: true, ContentID: "logo",
		}},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "HTML body")
}

func TestBuildMIME_CustomMessageID(t *testing.T) {
	tests := []struct {
		name   string
		input  string
		expect string
	}{
		{"with brackets", "<tx-12345@service.example.com>", "<tx-12345@service.example.com>"},
		{"without brackets", "tx-12345@service.example.com", "<tx-12345@service.example.com>"},
		{"whitespace trimmed", "  <x@y>  ", "<x@y>"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body, err := buildMIME(
				Address{Address: "from@example.com"},
				"example.com",
				Message{
					To: []Address{{Address: "u@example.net"}}, Subject: "s", Text: "x",
					MessageID: tt.input,
				},
			)
			require.NoError(t, err)
			parsed, err := netmail.ReadMessage(bytes.NewReader(body))
			require.NoError(t, err)
			assert.Equal(t, tt.expect, parsed.Header.Get("Message-ID"))
		})
	}
}

func TestBuildMIME_InvalidMessageID_Rejected(t *testing.T) {
	tests := []struct {
		name string
		id   string
	}{
		{"no at", "noatsign"},
		{"CR", "a\r@b"},
		{"LF", "a\n@b"},
		{"whitespace", "a b@c"},
		{"empty", ""},
	}
	// empty should NOT reject — means "auto-generate"
	ok := Message{To: []Address{{Address: "u@example.net"}}, Subject: "s", Text: "x"}
	_, err := buildMIME(Address{Address: "from@example.com"}, "example.com", ok)
	require.NoError(t, err)

	for _, tt := range tests[:4] {
		t.Run(tt.name, func(t *testing.T) {
			bad := ok
			bad.MessageID = tt.id
			_, err := buildMIME(Address{Address: "from@example.com"}, "example.com", bad)
			require.Error(t, err)
		})
	}
}

func TestAsciiFromHost_IDN(t *testing.T) {
	tests := []struct {
		in   string
		want string
		ok   bool
	}{
		{"example.com", "example.com", true},
		{"sub.example.com", "sub.example.com", true},
		{"[192.0.2.1]", "[192.0.2.1]", true},
		{"xn--3e0b707e.com", "xn--3e0b707e.com", true},
		{"한국.com", "xn--3e0b707e.com", true},
		{"host_with_underscore.com", "host_with_underscore.com", true},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			got, err := asciiFromHost(tt.in)
			if tt.ok {
				require.NoError(t, err)
				assert.Equal(t, tt.want, got)
				assert.True(t, isASCII(got), "result must be ASCII: %q", got)
			} else {
				require.Error(t, err)
			}
		})
	}
}

func TestNewSMTP_IDNFrom_PunycodesForMessageID(t *testing.T) {
	sender, err := NewSMTP(SMTPConfig{
		Host: "smtp.example.com", Port: 587,
		From: Address{Address: "foo@한국.com"},
	})
	require.NoError(t, err)

	smtp := sender.(*smtpSender)
	assert.Equal(t, "xn--3e0b707e.com", smtp.fromHost,
		"fromHost must be punycode-converted for HELO and Message-ID")

	body, err := buildMIME(
		Address{Address: "foo@한국.com"},
		smtp.fromHost,
		Message{To: []Address{{Address: "u@example.net"}}, Subject: "s", Text: "x"},
	)
	require.NoError(t, err)

	parsed, err := netmail.ReadMessage(bytes.NewReader(body))
	require.NoError(t, err)
	msgID := parsed.Header.Get("Message-ID")
	assert.Contains(t, msgID, "@xn--3e0b707e.com>",
		"Message-ID must use punycode domain: %s", msgID)
	assert.True(t, isASCII(msgID), "Message-ID must be ASCII: %s", msgID)
}

// TestSMTPSender_CtxCancel_AfterDial verifies ctx cancellation interrupts
// post-dial I/O. A local listener accepts the connection but never responds,
// so the client would hang waiting for the server greeting. Cancelling ctx
// must unblock it.
func TestSMTPSender_CtxCancel_AfterDial(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = ln.Close() }()

	accepted := make(chan net.Conn, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		accepted <- c
		// Never write. Client will block waiting for the SMTP greeting.
	}()

	addr := ln.Addr().(*net.TCPAddr)
	sender, err := NewSMTP(SMTPConfig{
		Host: "127.0.0.1",
		Port: addr.Port,
		From: Address{Address: "from@example.com"},
	})
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(t.Context())
	go func() {
		time.Sleep(100 * time.Millisecond)
		cancel()
	}()

	start := time.Now()
	err = sender.Send(ctx, Message{
		To: []Address{{Address: "u@example.net"}}, Subject: "s", Text: "x",
	})
	elapsed := time.Since(start)

	require.Error(t, err)
	assert.Less(t, elapsed, 2*time.Second, "Send did not honor ctx cancel (%s)", elapsed)

	select {
	case c := <-accepted:
		_ = c.Close()
	default:
	}
}

func TestFoldHeader_AddressList(t *testing.T) {
	value := strings.Repeat(`"Name" <a@example.com>, `, 5)
	value = strings.TrimSuffix(value, ", ")
	folded := foldHeader("To", value)
	for line := range strings.SplitSeq(folded, "\r\n") {
		assert.LessOrEqual(t, len("To: ")+len(line), 120, "line too long: %q", line)
	}
}

func TestBuildMIME_NonASCIIAttachmentFilename_UsesRFC2231(t *testing.T) {
	body, err := buildMIME(
		Address{Address: "from@example.com"},
		"example.com",
		Message{
			To: []Address{{Address: "u@example.net"}}, Subject: "s", Text: "x",
			Attachments: []Attachment{{
				Filename:    "보고서.pdf",
				ContentType: "application/pdf",
				Content:     []byte{0x25, 0x50, 0x44, 0x46},
			}},
		},
	)
	require.NoError(t, err)

	s := string(body)
	assert.Contains(t, s, "filename*=utf-8''")
	assert.Contains(t, s, "name*=utf-8''")
}
