package sendmail

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	netmail "net/mail"
	"strings"
	"sync"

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

// jmapSender is safe for concurrent use. The accountID/identityID and mailbox
// IDs are cached from NewJMAP and rotated by reauthenticate when the server
// returns 401/403; mu serializes writers and lets Send callers snapshot a
// consistent view for the duration of one request.
type jmapSender struct {
	client   *jmap.Client
	from     Address
	saveSent bool

	mu         sync.RWMutex
	accountID  jmap.ID
	identityID jmap.ID
	draftsID   jmap.ID
	sentID     jmap.ID
}

type jmapState struct {
	accountID  jmap.ID
	identityID jmap.ID
	draftsID   jmap.ID
	sentID     jmap.ID
}

func (sender *jmapSender) state() jmapState {
	sender.mu.RLock()
	defer sender.mu.RUnlock()
	return jmapState{
		accountID:  sender.accountID,
		identityID: sender.identityID,
		draftsID:   sender.draftsID,
		sentID:     sender.sentID,
	}
}

// NewJMAP authenticates against the JMAP server, resolves the drafts mailbox
// (and the sent mailbox when SaveSent is true), and the identity matching
// config.From.Address. ctx governs the post-Authenticate resolve calls; the
// library's Authenticate step itself is not ctx-aware (upstream limitation),
// so HTTP client timeout is the only guard on that leg.
//
// The returned Sender is safe for concurrent use and self-recovers from
// 401/403 by re-authenticating and re-resolving the identity and account.
// Mailbox resolution is not retried — drafts/sent are considered stable for
// the Sender's lifetime. Identity deletion or recreation surfaces as a
// forbiddenFrom SetError from Send and requires a fresh Sender.
//
// Identity matching is case-insensitive and IDN-normalized (punycode) on the
// domain; server-side aliases and wildcard identities (email = "*@domain")
// are not supported.
func NewJMAP(ctx context.Context, config JMAPConfig) (Sender, error) {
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
	if accountID == "" {
		return nil, errors.New("sendmail: JMAP session has no primary mail account")
	}

	draftsID, err := resolveMailboxByRole(ctx, client, accountID, mailbox.RoleDrafts)
	if err != nil {
		return nil, fmt.Errorf("sendmail: resolve drafts mailbox: %w", err)
	}

	var sentID jmap.ID
	if config.SaveSent {
		sentID, err = resolveMailboxByRole(ctx, client, accountID, mailbox.RoleSent)
		if err != nil {
			return nil, fmt.Errorf("sendmail: resolve sent mailbox: %w", err)
		}
	}

	identityID, err := resolveIdentity(ctx, client, accountID, config.From.Address)
	if err != nil {
		return nil, err
	}

	return &jmapSender{
		client:     client,
		from:       config.From,
		saveSent:   config.SaveSent,
		accountID:  accountID,
		identityID: identityID,
		draftsID:   draftsID,
		sentID:     sentID,
	}, nil
}

func resolveMailboxByRole(ctx context.Context, client *jmap.Client, accountID jmap.ID, role mailbox.Role) (jmap.ID, error) {
	req := &jmap.Request{Context: ctx}
	req.Invoke(&mailbox.Get{
		Account:    accountID,
		Properties: []string{"id", "role"},
	})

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

func resolveIdentity(ctx context.Context, client *jmap.Client, accountID jmap.ID, fromAddress string) (jmap.ID, error) {
	req := &jmap.Request{Context: ctx}
	req.Invoke(&identity.Get{Account: accountID})

	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("sendmail: get identities: %w", err)
	}

	wanted := normalizeEmailForMatch(fromAddress)

	for _, inv := range resp.Responses {
		typed, ok := inv.Args.(*identity.GetResponse)
		if !ok {
			continue
		}
		for _, id := range typed.List {
			if strings.EqualFold(normalizeEmailForMatch(id.Email), wanted) {
				return id.ID, nil
			}
		}
	}

	return "", fmt.Errorf("sendmail: no JMAP identity matches From address %q", fromAddress)
}

// normalizeEmailForMatch punycodes the domain portion so IDN addresses compare
// equally whether the server stored "foo@한국.com" or "foo@xn--3e0b707e.com".
// Unparseable or punycode-failing domains pass through unchanged so callers
// can still fall back to a literal EqualFold compare.
func normalizeEmailForMatch(addr string) string {
	at := strings.LastIndex(addr, "@")
	if at < 0 || at+1 >= len(addr) {
		return addr
	}
	host, err := asciiFromHost(addr[at+1:])
	if err != nil {
		return addr
	}
	return addr[:at+1] + host
}

// do executes a JMAP request and, on a 401/403 RequestError, re-authenticates
// the underlying client once and retries. Other errors pass through.
func (sender *jmapSender) do(ctx context.Context, req *jmap.Request) (*jmap.Response, error) {
	resp, err := sender.client.Do(req)
	if err == nil {
		return resp, nil
	}
	var reqErr *jmap.RequestError
	if !errors.As(err, &reqErr) || (reqErr.Status != 401 && reqErr.Status != 403) {
		return resp, err
	}
	if reauthErr := sender.reauthenticate(ctx); reauthErr != nil {
		return resp, err
	}
	return sender.client.Do(req)
}

// reauthenticate re-runs JMAP Authenticate and re-resolves the accountID and
// identityID. Mailbox IDs are assumed stable for the lifetime of the Sender
// and are not re-resolved.
func (sender *jmapSender) reauthenticate(ctx context.Context) error {
	sender.mu.Lock()
	defer sender.mu.Unlock()

	if err := sender.client.Authenticate(); err != nil {
		return fmt.Errorf("sendmail: re-authenticate JMAP: %w", err)
	}

	accountID := sender.client.Session.PrimaryAccounts[jmapmail.URI]
	if accountID == "" {
		return errors.New("sendmail: JMAP session has no primary mail account after re-authentication")
	}

	identityID, err := resolveIdentity(ctx, sender.client, accountID, sender.from.Address)
	if err != nil {
		return fmt.Errorf("sendmail: re-resolve identity: %w", err)
	}

	sender.accountID = accountID
	sender.identityID = identityID
	return nil
}

func (sender *jmapSender) Send(ctx context.Context, message Message) error {
	if err := validateMessage(message); err != nil {
		return err
	}
	if err := validateHeaders(sender.from, message); err != nil {
		return err
	}

	state := sender.state()

	draft, err := sender.buildDraft(ctx, state, message)
	if err != nil {
		return err
	}

	req := &jmap.Request{Context: ctx}
	req.Invoke(&email.Set{
		Account: state.accountID,
		Create:  map[jmap.ID]*email.Email{"draft": draft},
	})

	submission := &emailsubmission.Set{
		Account: state.accountID,
		Create: map[jmap.ID]*emailsubmission.EmailSubmission{
			"send": {IdentityID: state.identityID, EmailID: "#draft"},
		},
	}
	if sender.saveSent {
		submission.OnSuccessUpdateEmail = map[jmap.ID]jmap.Patch{
			"#send": {
				"mailboxIds/" + jmapPtrEscape(string(state.draftsID)): nil,
				"mailboxIds/" + jmapPtrEscape(string(state.sentID)):   true,
				"keywords/$draft": nil,
				"keywords/$seen":  true,
			},
		}
	} else {
		submission.OnSuccessDestroyEmail = []jmap.ID{"#send"}
	}
	req.Invoke(submission)

	resp, err := sender.do(ctx, req)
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

func (sender *jmapSender) buildDraft(ctx context.Context, state jmapState, message Message) (*email.Email, error) {
	draft := &email.Email{
		MailboxIDs: map[jmap.ID]bool{state.draftsID: true},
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
		part, err := sender.uploadAttachment(ctx, state.accountID, attachment)
		if err != nil {
			return nil, err
		}
		draft.Attachments = append(draft.Attachments, part)
	}

	return draft, nil
}

func (sender *jmapSender) uploadAttachment(ctx context.Context, accountID jmap.ID, attachment Attachment) (*email.BodyPart, error) {
	resp, err := sender.client.UploadWithContext(ctx, accountID, bytes.NewReader(attachment.Content))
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
