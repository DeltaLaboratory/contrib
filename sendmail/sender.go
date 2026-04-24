// Package sendmail ships a transport-agnostic mail sender with JMAP and SMTP
// backends. Callers render their own message bodies (text and/or HTML, either
// is optional as long as one is present) and hand a Message to a Sender;
// the backend handles submission.
package sendmail

import "context"

// Address identifies a mail participant.
type Address struct {
	Name    string
	Address string
}

// Header is an arbitrary extra header line. Reserved headers managed by the
// library itself (From, To, Cc, Bcc, Reply-To, Subject, Date, Message-ID,
// MIME-Version, Content-*) cannot be set this way — Send will return an error.
//
// Use Headers for bulk-sender compliance (List-Unsubscribe,
// List-Unsubscribe-Post) and for transactional markers (Auto-Submitted,
// Precedence), as well as for threading (In-Reply-To, References).
type Header struct {
	Name  string
	Value string
}

// Attachment is a file carried alongside the message body.
//
// Filename is required and is what recipients see. ContentType defaults to a
// guess from the filename extension (application/octet-stream if unknown).
//
// Inline attachments are referenced from HTML bodies via cid:<ContentID>;
// ContentID is therefore required when Inline is true.
type Attachment struct {
	Filename    string
	ContentType string
	Content     []byte
	Inline      bool
	ContentID   string
}

// Message is a pre-rendered mail ready for submission.
//
// At least one of Text / HTML must be non-empty, and at least one of
// To / CC / BCC must contain a recipient. Callers that need a batch send
// with hidden recipients put them all in BCC; those that need a visible
// single recipient put it in To.
//
// MessageID, if set, is used as the message identifier (the <id-left@id-right>
// portion of the Message-ID header). Angle brackets are optional; callers may
// pass either "abc@host" or "<abc@host>". Useful for idempotent sends,
// recipient-side de-duplication, or tying the mail back to a producer-side
// record (e.g. a transaction ID).
//
// When empty:
//   - SMTP: the client generates a random ID scoped to the sender's domain,
//     because SMTP submission behavior varies (some relays add one, some
//     don't) and the protocol does not report the assigned value back.
//   - JMAP: the field is left unset so the JMAP server assigns one per
//     RFC 8621 §4.1.2.3.
//
// Inline attachments (Attachment.Inline=true) require HTML to be non-empty
// and are referenced from the HTML body via cid:<ContentID>; Send returns
// an error if an inline attachment is present without an HTML body.
type Message struct {
	To          []Address
	CC          []Address
	BCC         []Address
	ReplyTo     []Address
	Subject     string
	Text        string
	HTML        string
	Attachments []Attachment
	Headers     []Header
	MessageID   string
}

// Sender submits pre-rendered messages to a mail transport.
type Sender interface {
	Send(ctx context.Context, message Message) error
}
