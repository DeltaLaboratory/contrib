package sendmail

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net"
	netmail "net/mail"
	"net/smtp"
	"net/textproto"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/DeltaLaboratory/contrib/u22"
	"github.com/google/uuid"
	"golang.org/x/net/idna"
)

// SMTPConfig describes how to reach an SMTP relay. Port selection decides how
// TLS is negotiated:
//
//   - 465: implicit TLS (SMTPS), connection wrapped in TLS from the start.
//   - 587 / other: plain TCP with STARTTLS upgrade if the server advertises
//     it (required when Username is set).
//
// Username/Password, when provided, are sent via AUTH PLAIN after TLS.
type SMTPConfig struct {
	Host     string
	Port     int
	Username string
	Password string
	From     Address
	// SaveSent is accepted for API symmetry with JMAPConfig. SMTP has no
	// server-side storage concept; this field is a no-op for the SMTP backend.
	SaveSent bool
}

type smtpSender struct {
	host     string
	addr     string
	implicit bool
	auth     smtp.Auth
	from     Address
	fromHost string
}

// NewSMTP validates the SMTP configuration and returns a Sender that submits
// via the configured relay on each Send call.
func NewSMTP(config SMTPConfig) (Sender, error) {
	if config.Host == "" {
		return nil, errors.New("sendmail: SMTPConfig.Host is required")
	}
	if config.Port == 0 {
		return nil, errors.New("sendmail: SMTPConfig.Port is required")
	}
	if config.From.Address == "" {
		return nil, errors.New("sendmail: SMTPConfig.From.Address is required")
	}
	if _, err := netmail.ParseAddress(config.From.Address); err != nil {
		return nil, fmt.Errorf("sendmail: invalid From address: %w", err)
	}

	i := strings.LastIndexByte(config.From.Address, '@')
	fromHost, err := asciiFromHost(config.From.Address[i+1:])
	if err != nil {
		return nil, fmt.Errorf("sendmail: From domain not IDNA-convertible: %w", err)
	}

	sender := &smtpSender{
		host:     config.Host,
		addr:     fmt.Sprintf("%s:%d", config.Host, config.Port),
		implicit: config.Port == 465,
		from:     config.From,
		fromHost: fromHost,
	}
	if config.Username != "" {
		sender.auth = smtp.PlainAuth("", config.Username, config.Password, config.Host)
	}
	return sender, nil
}

func (sender *smtpSender) Send(ctx context.Context, message Message) error {
	if err := validateMessage(message); err != nil {
		return err
	}

	body, err := buildMIME(sender.from, sender.fromHost, message)
	if err != nil {
		return err
	}

	conn, err := sender.dial(ctx)
	if err != nil {
		return err
	}

	// Honor ctx cancellation for post-dial I/O by closing the conn, and apply
	// any deadline as a socket deadline so reads/writes don't hang past it.
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-done:
		}
	}()
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}

	sendErr := sender.speak(conn, body, allRecipients(message))
	if sendErr != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fmt.Errorf("sendmail: %w", ctxErr)
		}
		return sendErr
	}
	return nil
}

func (sender *smtpSender) speak(conn net.Conn, body []byte, recipients []string) error {
	client, err := smtp.NewClient(conn, sender.host)
	if err != nil {
		_ = conn.Close()
		return fmt.Errorf("sendmail: new SMTP client: %w", err)
	}
	defer func() { _ = client.Close() }()

	if err := client.Hello(sender.fromHost); err != nil {
		return fmt.Errorf("sendmail: SMTP HELO: %w", err)
	}

	if !sender.implicit {
		if ok, _ := client.Extension("STARTTLS"); ok {
			if err := client.StartTLS(&tls.Config{ServerName: sender.host, MinVersion: tls.VersionTLS12}); err != nil {
				return fmt.Errorf("sendmail: STARTTLS: %w", err)
			}
		} else if sender.auth != nil {
			return errors.New("sendmail: server does not support STARTTLS but credentials are configured")
		}
	}

	if sender.auth != nil {
		if err := client.Auth(sender.auth); err != nil {
			return fmt.Errorf("sendmail: SMTP AUTH: %w", err)
		}
	}

	if err := client.Mail(sender.from.Address); err != nil {
		return fmt.Errorf("sendmail: MAIL FROM: %w", err)
	}
	for _, recipient := range recipients {
		if err := client.Rcpt(recipient); err != nil {
			return fmt.Errorf("sendmail: RCPT TO %s: %w", recipient, err)
		}
	}

	w, err := client.Data()
	if err != nil {
		return fmt.Errorf("sendmail: DATA: %w", err)
	}
	if _, err := w.Write(body); err != nil {
		_ = w.Close()
		return fmt.Errorf("sendmail: write message: %w", err)
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("sendmail: close DATA: %w", err)
	}
	return client.Quit()
}

func (sender *smtpSender) dial(ctx context.Context) (net.Conn, error) {
	dialer := &net.Dialer{Timeout: 30 * time.Second}
	tcp, err := dialer.DialContext(ctx, "tcp", sender.addr)
	if err != nil {
		return nil, fmt.Errorf("sendmail: dial %s: %w", sender.addr, err)
	}
	if !sender.implicit {
		return tcp, nil
	}
	tlsConn := tls.Client(tcp, &tls.Config{ServerName: sender.host, MinVersion: tls.VersionTLS12})
	if err := tlsConn.HandshakeContext(ctx); err != nil {
		_ = tcp.Close()
		return nil, fmt.Errorf("sendmail: TLS handshake: %w", err)
	}
	return tlsConn, nil
}

func validateMessage(message Message) error {
	if len(message.To) == 0 && len(message.CC) == 0 && len(message.BCC) == 0 {
		return errors.New("sendmail: message has no recipients")
	}
	if message.Text == "" && message.HTML == "" {
		return errors.New("sendmail: message has no body")
	}
	hasInline := false
	for _, attachment := range message.Attachments {
		if attachment.Filename == "" {
			return errors.New("sendmail: attachment filename is required")
		}
		if attachment.Inline && attachment.ContentID == "" {
			return errors.New("sendmail: inline attachment requires ContentID")
		}
		if attachment.Inline {
			hasInline = true
		}
	}
	if hasInline && message.HTML == "" {
		return errors.New("sendmail: inline attachment requires HTML body")
	}
	return nil
}

func allRecipients(message Message) []string {
	addresses := slices.Concat(message.To, message.CC, message.BCC)
	recipients := make([]string, len(addresses))
	for i, address := range addresses {
		recipients[i] = address.Address
	}
	return recipients
}

// buildMIME returns a full MIME message, top-level headers included.
func buildMIME(from Address, fromHost string, message Message) ([]byte, error) {
	if err := validateHeaders(from, message); err != nil {
		return nil, err
	}

	top, err := composeTop(message)
	if err != nil {
		return nil, err
	}

	var out bytes.Buffer
	writeHeader(&out, "From", formatAddress(from))
	switch {
	case len(message.To) > 0:
		writeHeader(&out, "To", formatAddressList(message.To))
	case len(message.CC) == 0:
		writeHeader(&out, "To", "undisclosed-recipients:;")
	}
	if len(message.CC) > 0 {
		writeHeader(&out, "Cc", formatAddressList(message.CC))
	}
	if len(message.ReplyTo) > 0 {
		writeHeader(&out, "Reply-To", formatAddressList(message.ReplyTo))
	}
	writeHeader(&out, "Subject", mime.QEncoding.Encode("utf-8", message.Subject))
	writeHeader(&out, "Message-ID", messageIDHeader(message.MessageID, fromHost))
	writeHeader(&out, "Date", time.Now().UTC().Format(time.RFC1123Z))
	writeHeader(&out, "MIME-Version", "1.0")

	for _, header := range message.Headers {
		writeHeader(&out, header.Name, header.Value)
	}

	for _, k := range contentHeaderOrder {
		if v := top.headers.Get(k); v != "" {
			writeHeader(&out, k, v)
		}
	}

	out.WriteString("\r\n")
	out.Write(top.body)
	return out.Bytes(), nil
}

func validateHeaders(from Address, message Message) error {
	if err := validateHeaderSafe(from.Name, from.Address, message.Subject); err != nil {
		return err
	}
	for _, list := range [][]Address{message.To, message.CC, message.BCC, message.ReplyTo} {
		for _, address := range list {
			if address.Address == "" {
				return errors.New("sendmail: recipient address is required")
			}
			if err := validateHeaderSafe(address.Name, address.Address); err != nil {
				return err
			}
		}
	}
	for _, header := range message.Headers {
		if err := validateHeaderSafe(header.Name, header.Value); err != nil {
			return err
		}
		if isReservedHeader(header.Name) {
			return fmt.Errorf("sendmail: custom header %q uses reserved name", header.Name)
		}
	}
	for _, attachment := range message.Attachments {
		if attachment.Inline {
			if err := validateHeaderSafe(attachment.ContentID); err != nil {
				return err
			}
		}
	}
	if message.MessageID != "" {
		if _, err := normalizeMessageID(message.MessageID); err != nil {
			return err
		}
	}
	return nil
}

// normalizeMessageID returns the caller-supplied Message-ID in bare form
// (no surrounding angle brackets). Accepts "<abc@host>" and "abc@host" alike.
// Rejects CR/LF, embedded whitespace, or missing "@".
func normalizeMessageID(id string) (string, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return "", errors.New("sendmail: Message-ID is empty")
	}
	id = strings.TrimPrefix(id, "<")
	id = strings.TrimSuffix(id, ">")
	if strings.ContainsAny(id, " \t\r\n<>") {
		return "", errors.New("sendmail: Message-ID contains invalid characters")
	}
	if !strings.Contains(id, "@") {
		return "", errors.New("sendmail: Message-ID is missing '@' separator")
	}
	return id, nil
}

// bodyRep is a MIME part: a set of part-scoped headers plus the already-encoded
// body. Composed hierarchically to model nested multipart structures.
type bodyRep struct {
	headers textproto.MIMEHeader
	body    []byte
}

var contentHeaderOrder = []string{
	"Content-Type",
	"Content-Transfer-Encoding",
	"Content-Disposition",
	"Content-ID",
}

func composeTop(message Message) (*bodyRep, error) {
	var inlines, files []Attachment
	for _, attachment := range message.Attachments {
		if attachment.Inline {
			inlines = append(inlines, attachment)
		} else {
			files = append(files, attachment)
		}
	}

	content, err := composeContent(message.Text, message.HTML, inlines)
	if err != nil {
		return nil, err
	}

	if len(files) == 0 {
		return content, nil
	}

	parts := []*bodyRep{content}
	for _, attachment := range files {
		parts = append(parts, attachmentPart(attachment))
	}
	return containerPart("mixed", parts), nil
}

func composeContent(text, html string, inlines []Attachment) (*bodyRep, error) {
	var textPart, htmlPart *bodyRep
	if text != "" {
		textPart = quotedPrintablePart("text/plain; charset=utf-8", text)
	}
	if html != "" {
		htmlPart = quotedPrintablePart("text/html; charset=utf-8", html)
		if len(inlines) > 0 {
			parts := []*bodyRep{htmlPart}
			for _, attachment := range inlines {
				parts = append(parts, attachmentPart(attachment))
			}
			htmlPart = containerPart("related", parts)
			htmlPart.headers.Set("Content-Type", htmlPart.headers.Get("Content-Type")+`; type="text/html"`)
		}
	}

	switch {
	case textPart != nil && htmlPart != nil:
		return containerPart("alternative", []*bodyRep{textPart, htmlPart}), nil
	case textPart != nil:
		return textPart, nil
	case htmlPart != nil:
		return htmlPart, nil
	default:
		return nil, errors.New("sendmail: message has no body")
	}
}

func quotedPrintablePart(contentType, body string) *bodyRep {
	var buf bytes.Buffer
	qp := quotedprintable.NewWriter(&buf)
	_, _ = io.WriteString(qp, body)
	_ = qp.Close()
	return &bodyRep{
		headers: textproto.MIMEHeader{
			"Content-Type":              {contentType},
			"Content-Transfer-Encoding": {"quoted-printable"},
		},
		body: buf.Bytes(),
	}
}

func attachmentPart(attachment Attachment) *bodyRep {
	ct := attachment.ContentType
	if ct == "" {
		ct = detectContentType(attachment.Filename)
	}

	var buf bytes.Buffer
	writeBase64(&buf, attachment.Content)

	disposition := "attachment"
	if attachment.Inline {
		disposition = "inline"
	}

	headers := textproto.MIMEHeader{
		"Content-Type":              {mime.FormatMediaType(ct, map[string]string{"name": attachment.Filename})},
		"Content-Transfer-Encoding": {"base64"},
		"Content-Disposition":       {mime.FormatMediaType(disposition, map[string]string{"filename": attachment.Filename})},
	}
	if attachment.Inline {
		headers.Set("Content-ID", "<"+attachment.ContentID+">")
	}
	return &bodyRep{headers: headers, body: buf.Bytes()}
}

func containerPart(kind string, parts []*bodyRep) *bodyRep {
	var buf bytes.Buffer
	multipartWriter := multipart.NewWriter(&buf)
	for _, part := range parts {
		w, err := multipartWriter.CreatePart(part.headers)
		if err != nil {
			// Writing to bytes.Buffer cannot fail; CreatePart only fails on I/O errors.
			// This path is unreachable with bytes.Buffer as the sink.
			continue
		}
		_, _ = w.Write(part.body)
	}
	_ = multipartWriter.Close()
	return &bodyRep{
		headers: textproto.MIMEHeader{
			"Content-Type": {fmt.Sprintf("multipart/%s; boundary=%q", kind, multipartWriter.Boundary())},
		},
		body: buf.Bytes(),
	}
}

func writeBase64(w io.Writer, data []byte) {
	encoded := base64.StdEncoding.EncodeToString(data)
	const lineLen = 76
	for i := 0; i < len(encoded); i += lineLen {
		end := min(i+lineLen, len(encoded))
		_, _ = w.Write([]byte(encoded[i:end]))
		_, _ = w.Write([]byte("\r\n"))
	}
}

func writeHeader(out *bytes.Buffer, name, value string) {
	folded := foldHeader(name, value)
	out.WriteString(name)
	out.WriteString(": ")
	out.WriteString(folded)
	out.WriteString("\r\n")
}

// foldHeader inserts CRLF + SP at whitespace or address-separator boundaries
// so no physical line exceeds 78 chars (RFC 5322 §2.1.1). Address-valued
// headers fold at ", " to avoid splitting quoted display names.
func foldHeader(name, value string) string {
	const soft = 78
	leader := len(name) + 2
	if leader+len(value) <= soft {
		return value
	}
	switch strings.ToLower(name) {
	case "to", "cc", "bcc", "reply-to", "from":
		return foldAddressList(leader, value)
	default:
		return foldWhitespace(leader, value)
	}
}

func foldAddressList(leader int, value string) string {
	const soft = 78
	parts := strings.Split(value, ", ")
	if len(parts) == 1 {
		return foldWhitespace(leader, value)
	}
	var out strings.Builder
	out.WriteString(parts[0])
	lineLen := leader + len(parts[0])
	for _, entry := range parts[1:] {
		if lineLen+2+len(entry) > soft {
			out.WriteString(",\r\n ")
			out.WriteString(entry)
			lineLen = 1 + len(entry)
		} else {
			out.WriteString(", ")
			out.WriteString(entry)
			lineLen += 2 + len(entry)
		}
	}
	return out.String()
}

func foldWhitespace(leader int, value string) string {
	const soft = 78
	tokens := strings.Split(value, " ")
	if len(tokens) == 1 {
		return value
	}
	var out strings.Builder
	out.WriteString(tokens[0])
	lineLen := leader + len(tokens[0])
	for _, t := range tokens[1:] {
		if lineLen+1+len(t) > soft && t != "" {
			out.WriteString("\r\n ")
			out.WriteString(t)
			lineLen = 1 + len(t)
		} else {
			out.WriteString(" ")
			out.WriteString(t)
			lineLen += 1 + len(t)
		}
	}
	return out.String()
}

func formatAddress(address Address) string {
	m := &netmail.Address{Name: address.Name, Address: address.Address}
	return m.String()
}

func formatAddressList(addrs []Address) string {
	parts := make([]string, len(addrs))
	for i, address := range addrs {
		parts[i] = formatAddress(address)
	}
	return strings.Join(parts, ", ")
}

// validateHeaderSafe rejects CR/LF characters in user-controlled header
// material to prevent header-injection attacks. Callers assemble headers by
// string concatenation, so any unvalidated CR/LF would let the caller smuggle
// additional headers.
func validateHeaderSafe(values ...string) error {
	for _, v := range values {
		if strings.ContainsAny(v, "\r\n") {
			return errors.New("sendmail: header value contains CR or LF")
		}
	}
	return nil
}

var reservedHeaderNames = map[string]struct{}{
	"from":                      {},
	"sender":                    {},
	"to":                        {},
	"cc":                        {},
	"bcc":                       {},
	"reply-to":                  {},
	"subject":                   {},
	"date":                      {},
	"message-id":                {},
	"mime-version":              {},
	"content-type":              {},
	"content-transfer-encoding": {},
	"content-disposition":       {},
	"content-id":                {},
	"return-path":               {},
}

func isReservedHeader(name string) bool {
	_, ok := reservedHeaderNames[strings.ToLower(name)]
	return ok
}

func detectContentType(filename string) string {
	if ext := filepath.Ext(filename); ext != "" {
		if ct := mime.TypeByExtension(ext); ct != "" {
			return ct
		}
	}
	return "application/octet-stream"
}

func isASCII(value string) bool {
	for i := range len(value) {
		if value[i] > 127 {
			return false
		}
	}
	return true
}

// asciiFromHost returns the host portion in a form suitable for SMTP HELO
// and Message-ID generation: ASCII, and RFC 5322 id-right compliant.
// Non-ASCII labels are punycode-encoded. IP-literal forms ("[192.0.2.1]")
// are returned unchanged. ASCII hostnames pass through so callers using
// domains with underscores (valid atext per RFC 5322 but STD3-invalid)
// are not blocked.
func asciiFromHost(host string) (string, error) {
	if host == "" {
		return "", errors.New("empty host")
	}
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		return host, nil
	}
	if isASCII(host) {
		return host, nil
	}
	ascii, err := idna.Lookup.ToASCII(host)
	if err != nil {
		return "", err
	}
	return ascii, nil
}

// messageIDHeader returns the Message-ID header value in "<id>" form. When
// caller is empty, a UUIDv7 (u22-encoded) scoped to host is generated;
// UUIDv7 carries a millisecond timestamp prefix so IDs are time-sortable.
// uuid.Must panics only if the OS entropy source is unavailable, which is
// effectively impossible on any system that can open a TCP connection.
func messageIDHeader(caller, host string) string {
	if caller == "" {
		return fmt.Sprintf("<%s@%s>", u22.Encode(uuid.Must(uuid.NewV7())), host)
	}
	bare, _ := normalizeMessageID(caller)
	return "<" + bare + ">"
}
