package sendmail

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	netmail "net/mail"
	"strings"

	"git.sr.ht/~rockorager/go-jmap"
	jmapmail "git.sr.ht/~rockorager/go-jmap/mail"
	"git.sr.ht/~rockorager/go-jmap/mail/email"
	"git.sr.ht/~rockorager/go-jmap/mail/emailsubmission"
	"git.sr.ht/~rockorager/go-jmap/mail/identity"
	"git.sr.ht/~rockorager/go-jmap/mail/mailbox"
)

// JMAPConfig describes how to reach a JMAP server and which identity to send
// as. Provide either AccessToken OR Username+Password.
type JMAPConfig struct {
	SessionEndpoint string
	AccessToken     string
	Username        string
	Password        string
	From            Address
	// SaveSent controls what happens to the submitted message after the JMAP
	// server accepts it.
	//
	//   true  → move the email from Drafts to Sent and remove $draft (default
	//           for most mail clients: a user-visible send).
	//   false → destroy the email record after successful submission, so the
	//           server keeps no trace. Suitable for transactional senders
	//           that don't want a "Sent" pile-up per message.
	SaveSent bool
}

type jmapSender struct {
	client     *jmap.Client
	from       Address
	accountID  jmap.ID
	draftsID   jmap.ID
	sentID     jmap.ID
	identityID jmap.ID
	saveSent   bool
}

// NewJMAP authenticates against the JMAP server, resolves the drafts mailbox
// and the identity matching config.From.Address, and returns a Sender ready to
// submit messages.
//
// When SaveSent is true, the Sent mailbox is also resolved up front; absence
// of either mailbox is a fatal configuration error. Identity resolution
// matches the configured From address case-insensitively; no match is an
// error rather than a silent fallback.
func NewJMAP(config JMAPConfig) (Sender, error) {
	if config.SessionEndpoint == "" {
		return nil, errors.New("sendmail: JMAPConfig.SessionEndpoint is required")
	}
	if config.From.Address == "" {
		return nil, errors.New("sendmail: JMAPConfig.From.Address is required")
	}
	if _, err := netmail.ParseAddress(config.From.Address); err != nil {
		return nil, fmt.Errorf("sendmail: invalid From address: %w", err)
	}
	if config.AccessToken == "" && config.Username == "" {
		return nil, errors.New("sendmail: JMAPConfig requires AccessToken or Username+Password")
	}

	client := &jmap.Client{SessionEndpoint: config.SessionEndpoint}
	if config.Username != "" {
		client.WithBasicAuth(config.Username, config.Password)
	} else {
		client.WithAccessToken(config.AccessToken)
	}

	if err := client.Authenticate(); err != nil {
		return nil, fmt.Errorf("sendmail: authenticate JMAP: %w", err)
	}

	accountID := client.Session.PrimaryAccounts[jmapmail.URI]

	draftsID, err := resolveMailboxByRole(client, accountID, mailbox.RoleDrafts)
	if err != nil {
		return nil, fmt.Errorf("sendmail: resolve drafts mailbox: %w", err)
	}

	var sentID jmap.ID
	if config.SaveSent {
		sentID, err = resolveMailboxByRole(client, accountID, mailbox.RoleSent)
		if err != nil {
			return nil, fmt.Errorf("sendmail: resolve sent mailbox: %w", err)
		}
	}

	identityID, err := resolveIdentity(client, accountID, config.From.Address)
	if err != nil {
		return nil, err
	}

	return &jmapSender{
		client:     client,
		from:       config.From,
		accountID:  accountID,
		draftsID:   draftsID,
		sentID:     sentID,
		identityID: identityID,
		saveSent:   config.SaveSent,
	}, nil
}

func resolveMailboxByRole(client *jmap.Client, accountID jmap.ID, role mailbox.Role) (jmap.ID, error) {
	req := &jmap.Request{}
	req.Invoke(&mailbox.Get{Account: accountID})

	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("get mailboxes: %w", err)
	}

	for _, inv := range resp.Responses {
		typed, ok := inv.Args.(*mailbox.GetResponse)
		if !ok {
			continue
		}
		for _, entry := range typed.List {
			if entry.Role == role {
				return entry.ID, nil
			}
		}
	}

	return "", fmt.Errorf("no mailbox with role %q", role)
}

func resolveIdentity(client *jmap.Client, accountID jmap.ID, fromAddress string) (jmap.ID, error) {
	req := &jmap.Request{}
	req.Invoke(&identity.Get{Account: accountID})

	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("sendmail: get identities: %w", err)
	}

	for _, inv := range resp.Responses {
		typed, ok := inv.Args.(*identity.GetResponse)
		if !ok {
			continue
		}
		for _, id := range typed.List {
			if strings.EqualFold(id.Email, fromAddress) {
				return id.ID, nil
			}
		}
	}

	return "", fmt.Errorf("sendmail: no JMAP identity matches From address %q", fromAddress)
}

func (sender *jmapSender) Send(ctx context.Context, message Message) error {
	if err := validateMessage(message); err != nil {
		return err
	}
	if err := validateHeaders(sender.from, message); err != nil {
		return err
	}

	draft, err := sender.buildDraft(ctx, message)
	if err != nil {
		return err
	}

	req := &jmap.Request{Context: ctx}
	req.Invoke(&email.Set{
		Account: sender.accountID,
		Create:  map[jmap.ID]*email.Email{"draft": draft},
	})

	submission := &emailsubmission.Set{
		Account: sender.accountID,
		Create: map[jmap.ID]*emailsubmission.EmailSubmission{
			"send": {IdentityID: sender.identityID, EmailID: "#draft"},
		},
	}
	if sender.saveSent {
		submission.OnSuccessUpdateEmail = map[jmap.ID]jmap.Patch{
			"#send": {
				"mailboxIds/" + jmapPtrEscape(string(sender.draftsID)): nil,
				"mailboxIds/" + jmapPtrEscape(string(sender.sentID)):   true,
				"keywords/$draft": nil,
				"keywords/$seen":  true,
			},
		}
	} else {
		submission.OnSuccessDestroyEmail = []jmap.ID{"#send"}
	}
	req.Invoke(submission)

	resp, err := sender.client.Do(req)
	if err != nil {
		return fmt.Errorf("sendmail: submit via JMAP: %w", err)
	}

	for _, inv := range resp.Responses {
		if typed, ok := inv.Args.(*email.SetResponse); ok && typed.NotCreated != nil {
			for id, setErr := range typed.NotCreated {
				return fmt.Errorf("sendmail: create email %s: %s", id, jmapSetErrorDescription(setErr))
			}
		}
		if typed, ok := inv.Args.(*emailsubmission.SetResponse); ok && typed.NotCreated != nil {
			for id, setErr := range typed.NotCreated {
				return fmt.Errorf("sendmail: submit email %s: %s", id, jmapSetErrorDescription(setErr))
			}
		}
	}

	return nil
}

func (sender *jmapSender) buildDraft(ctx context.Context, message Message) (*email.Email, error) {
	draft := &email.Email{
		MailboxIDs: map[jmap.ID]bool{sender.draftsID: true},
		Keywords:   map[string]bool{"$draft": true},
		From: []*jmapmail.Address{
			{Name: sender.from.Name, Email: sender.from.Address},
		},
		Subject: message.Subject,
	}

	if message.MessageID != "" {
		bare, err := normalizeMessageID(message.MessageID)
		if err != nil {
			return nil, err
		}
		draft.MessageID = []string{bare}
	}

	if len(message.To) > 0 {
		draft.To = toJMAPAddresses(message.To)
	}
	if len(message.CC) > 0 {
		draft.CC = toJMAPAddresses(message.CC)
	}
	if len(message.BCC) > 0 {
		draft.BCC = toJMAPAddresses(message.BCC)
	}
	if len(message.ReplyTo) > 0 {
		draft.ReplyTo = toJMAPAddresses(message.ReplyTo)
	}

	for _, header := range message.Headers {
		draft.Headers = append(draft.Headers, &email.Header{Name: header.Name, Value: header.Value})
	}

	bodyValues := map[string]*email.BodyValue{}
	if message.Text != "" {
		bodyValues["text"] = &email.BodyValue{Value: message.Text}
		draft.TextBody = []*email.BodyPart{{PartID: "text", Type: "text/plain"}}
	}
	if message.HTML != "" {
		bodyValues["html"] = &email.BodyValue{Value: message.HTML}
		draft.HTMLBody = []*email.BodyPart{{PartID: "html", Type: "text/html"}}
	}
	if len(bodyValues) > 0 {
		draft.BodyValues = bodyValues
	}

	for _, attachment := range message.Attachments {
		part, err := sender.uploadAttachment(ctx, attachment)
		if err != nil {
			return nil, err
		}
		draft.Attachments = append(draft.Attachments, part)
	}

	return draft, nil
}

func (sender *jmapSender) uploadAttachment(ctx context.Context, attachment Attachment) (*email.BodyPart, error) {
	resp, err := sender.client.UploadWithContext(ctx, sender.accountID, bytes.NewReader(attachment.Content))
	if err != nil {
		return nil, fmt.Errorf("sendmail: upload attachment %q: %w", attachment.Filename, err)
	}
	ct := attachment.ContentType
	if ct == "" {
		ct = detectContentType(attachment.Filename)
	}
	disposition := "attachment"
	if attachment.Inline {
		disposition = "inline"
	}
	part := &email.BodyPart{
		BlobID:      resp.ID,
		Type:        ct,
		Name:        attachment.Filename,
		Disposition: disposition,
	}
	if attachment.Inline {
		part.CID = attachment.ContentID
	}
	return part, nil
}

func toJMAPAddresses(addrs []Address) []*jmapmail.Address {
	out := make([]*jmapmail.Address, 0, len(addrs))
	for _, address := range addrs {
		out = append(out, &jmapmail.Address{Name: address.Name, Email: address.Address})
	}
	return out
}

func jmapSetErrorDescription(err *jmap.SetError) string {
	if err.Description != nil {
		return *err.Description
	}
	return err.Type
}

// jmapPtrEscape applies RFC 6901 JSON Pointer escaping for use as a key in a
// JMAP patch path (e.g. "mailboxIds/<escaped-id>").
func jmapPtrEscape(segment string) string {
	segment = strings.ReplaceAll(segment, "~", "~0")
	segment = strings.ReplaceAll(segment, "/", "~1")
	return segment
}
