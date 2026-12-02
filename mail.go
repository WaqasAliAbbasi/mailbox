package main

// iCloud Mail over IMAP. Each tool call opens its own connection, does its work, and logs out: nothing is kept between
// calls. Reads select the folder read-only and fetch with BODY.PEEK, so reading never marks a message as read.

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"mime"
	"net"
	"slices"
	"strings"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-message/charset"
	"github.com/emersion/go-message/mail"
)

const (
	imapTimeout     = 30 * time.Second
	maxMessageBytes = 25 << 20 // larger is mostly attachments, which aren't read anyway
	maxFolders      = 100
	// iCloud publishes no limit, but reportedly allows only about 5 connections per account, and Mail on each of the
	// owner's devices holds some: Claude's parallel tool calls must not take them all.
	maxConnections = 2
)

type mailer struct {
	dial     func() (*imapclient.Client, error)
	username string
	password string
	from     *mail.Address // the From of drafts
	location *time.Location
	now      func() time.Time
	slots    chan struct{} // one per open connection
	wait     time.Duration // how long a call waits for a slot
}

func newMailer(c *config) *mailer {
	host, _, _ := net.SplitHostPort(c.imapAddr)
	return &mailer{
		dial: func() (*imapclient.Client, error) {
			return imapclient.DialTLS(c.imapAddr, &imapclient.Options{
				TLSConfig: &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12},
				Dialer:    &net.Dialer{Timeout: 10 * time.Second},
				// Subjects and names in search results come from the server's ENVELOPE, still RFC 2047-encoded: decode
				// every charset mail_read can (go-imap alone knows only UTF-8 and Latin-1, so ISO-2022-JP stayed =?…?=).
				WordDecoder: &mime.WordDecoder{CharsetReader: charset.Reader},
			})
		},
		username: c.username,
		password: c.password,
		from:     c.from,
		location: c.location,
		now:      time.Now,
		slots:    make(chan struct{}, maxConnections),
		wait:     imapTimeout,
	}
}

// session runs fn on a fresh, logged-in connection, closed when fn returns or the call times out.
func (m *mailer) session(ctx context.Context, fn func(*imapclient.Client) error) error {
	select {
	case m.slots <- struct{}{}:
		defer func() { <-m.slots }()
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(m.wait):
		return errors.New("mailbox is busy with other requests; try again")
	}
	ctx, cancel := context.WithTimeout(ctx, imapTimeout)
	defer cancel()
	c, err := m.dial()
	if err != nil {
		return fmt.Errorf("couldn't reach iCloud Mail: %w", err)
	}
	stop := context.AfterFunc(ctx, func() { c.Close() }) // a stuck server can't hold the call open
	defer stop()
	defer c.Close()
	if err := c.Login(m.username, m.password).Wait(); err != nil {
		return fmt.Errorf("iCloud Mail refused the login (IMAP_PASSWORD must be an app-specific password): %w", err)
	}
	// iCloud announces UIDPLUS, LIST-STATUS and SORT only after login; this refreshes what c.Caps() reports.
	if _, err := c.Capability().Wait(); err != nil {
		return err
	}
	err = fn(c)
	_ = c.Logout().Wait()
	if ctx.Err() != nil {
		return errors.New("iCloud Mail took too long to answer; try again")
	}
	return err
}

// open selects id's folder and checks the id still means the same message.
func open(c *imapclient.Client, id msgID, readOnly bool) error {
	data, err := c.Select(id.folder, &imap.SelectOptions{ReadOnly: readOnly}).Wait()
	if err != nil {
		return fmt.Errorf("couldn't open folder %q: %w", id.folder, err)
	}
	if data.UIDValidity != id.validity {
		return errors.New("that message id is out of date (the folder was renumbered); search again")
	}
	return nil
}

type folderInfo struct {
	Name     string `json:"name"`
	Role     string `json:"role,omitempty"`
	Messages uint32 `json:"messages"`
	Unread   uint32 `json:"unread"`
}

var roles = map[imap.MailboxAttr]string{
	imap.MailboxAttrDrafts: "drafts", imap.MailboxAttrSent: "sent", imap.MailboxAttrTrash: "trash",
	imap.MailboxAttrJunk: "junk", imap.MailboxAttrArchive: "archive",
}

// listFolders lists the folders that can hold messages, with their counts if withStatus: in the LIST itself where the
// server has LIST-STATUS (iCloud does: one round trip instead of one per folder), else one STATUS each.
func listFolders(c *imapclient.Client, withStatus bool) ([]*imap.ListData, error) {
	var opts *imap.ListOptions
	status := &imap.StatusOptions{NumMessages: true, NumUnseen: true}
	if withStatus && c.Caps().Has(imap.CapListStatus) {
		opts = &imap.ListOptions{ReturnStatus: status}
	}
	list, err := c.List("", "*", opts).Collect()
	if err != nil {
		return nil, err
	}
	list = slices.DeleteFunc(list, func(l *imap.ListData) bool { return slices.Contains(l.Attrs, imap.MailboxAttrNoSelect) })
	list = list[:min(len(list), maxFolders)]
	for _, l := range list {
		if withStatus && l.Status == nil {
			if l.Status, err = c.Status(l.Mailbox, status).Wait(); err != nil {
				return nil, err
			}
		}
	}
	return list, nil
}

// iCloud marks only Trash and Sent with special-use attributes (and has no SPECIAL-USE to ask for more): the other
// roles go by their standard names, at the top level.
var roleNames = map[string]string{"Drafts": "drafts", "Junk": "junk", "Archive": "archive"}

func roleOf(l *imap.ListData) string {
	for _, a := range l.Attrs {
		if r, ok := roles[a]; ok {
			return r
		}
	}
	return roleNames[l.Mailbox]
}

func (m *mailer) folders(ctx context.Context) ([]folderInfo, error) {
	var out []folderInfo
	err := m.session(ctx, func(c *imapclient.Client) error {
		list, err := listFolders(c, true)
		if err != nil {
			return err
		}
		for _, l := range list {
			out = append(out, folderInfo{Name: l.Mailbox, Role: roleOf(l), Messages: deref(l.Status.NumMessages), Unread: deref(l.Status.NumUnseen)})
		}
		return nil
	})
	return out, err
}

func deref(p *uint32) uint32 {
	if p == nil {
		return 0
	}
	return *p
}

type searchQuery struct {
	folder, text, from, to, subject string
	allFolders                      bool
	since, before                   time.Time
	unreadOnly, flaggedOnly         bool
	limit                           int
}

func (q searchQuery) dated() bool { return !q.since.IsZero() || !q.before.IsZero() }

// inRange reports whether a message received at t falls in the user's days.
func (q searchQuery) inRange(t time.Time) bool {
	return (q.since.IsZero() || !t.Before(q.since)) && (q.before.IsZero() || t.Before(q.before))
}

type summary struct {
	ID       string    `json:"id"`
	Folder   string    `json:"folder"`
	Date     string    `json:"date"`
	From     string    `json:"from"`
	Subject  string    `json:"subject"`
	Unread   bool      `json:"unread,omitempty"`
	Flagged  bool      `json:"flagged,omitempty"`
	SizeKB   int64     `json:"size_kb"`
	received time.Time // INTERNALDATE: the order of results, within and across folders
}

type searchResult struct {
	messages []summary
	total    int
	byFolder map[string]int // matches per folder, when searching them all
}

// criteria is what IMAP is asked. Its SINCE and BEFORE are whole days, and iCloud takes them as UTC days, while the user
// means days in their own zone: so IMAP gets a day more each way, and inRange then keeps the exact span.
func (q searchQuery) criteria() *imap.SearchCriteria {
	criteria := &imap.SearchCriteria{}
	if !q.since.IsZero() {
		y, mo, d := q.since.Date()
		criteria.Since = time.Date(y, mo, d-1, 0, 0, 0, 0, time.UTC)
	}
	if !q.before.IsZero() {
		y, mo, d := q.before.Date()
		criteria.Before = time.Date(y, mo, d+1, 0, 0, 0, 0, time.UTC)
	}
	if q.text != "" {
		criteria.Text = []string{q.text}
	}
	for key, value := range map[string]string{"From": q.from, "To": q.to, "Subject": q.subject} {
		if value != "" {
			criteria.Header = append(criteria.Header, imap.SearchCriteriaHeaderField{Key: key, Value: value})
		}
	}
	if q.unreadOnly {
		criteria.NotFlag = []imap.Flag{imap.FlagSeen}
	}
	if q.flaggedOnly {
		criteria.Flag = []imap.Flag{imap.FlagFlagged}
	}
	return criteria
}

// search returns the `limit` matches received last, newest first, and how many matched in all.
// With allFolders it searches every folder holding mail except Trash and Junk, one after the other on one connection.
func (m *mailer) search(ctx context.Context, q searchQuery) (searchResult, error) {
	var res searchResult
	err := m.session(ctx, func(c *imapclient.Client) error {
		folders := []string{q.folder}
		if q.allFolders {
			list, err := listFolders(c, true)
			if err != nil {
				return err
			}
			folders = nil
			for _, l := range list {
				if r := roleOf(l); r != "trash" && r != "junk" && deref(l.Status.NumMessages) > 0 {
					folders = append(folders, l.Mailbox)
				}
			}
			res.byFolder = map[string]int{}
		}
		for _, folder := range folders {
			found, total, err := m.searchFolder(c, folder, q)
			if err != nil {
				return err
			}
			res.messages = append(res.messages, found...)
			res.total += total
			if res.byFolder != nil && total > 0 {
				res.byFolder[folder] = total
			}
		}
		return nil
	})
	if q.allFolders {
		slices.SortStableFunc(res.messages, func(a, b summary) int { return b.received.Compare(a.received) })
		res.messages = res.messages[:min(len(res.messages), q.limit)]
	}
	return res, err
}

// searchFolder finds the `limit` matches in one folder received last (INTERNALDATE). Not by UID, which is the order
// mail arrived in this folder (for imported mail, the order of the import), and not by SORT: iCloud advertises it but
// ignores the sort key. INTERNALDATE is cheap to fetch for every match (iCloud: ~2 s for 7,500, five times faster than
// the Date header) and iCloud keeps the original one on imported mail. Past maxDateSort matches, the highest UIDs
// stand in.
// With a date range, the INTERNALDATEs also trim IMAP's day-wider matches to the user's exact days.
func (m *mailer) searchFolder(c *imapclient.Client, folder string, q searchQuery) ([]summary, int, error) {
	sel, err := c.Select(folder, &imap.SelectOptions{ReadOnly: true}).Wait()
	if err != nil {
		return nil, 0, fmt.Errorf("couldn't open folder %q (see mail_folders): %w", folder, err)
	}
	data, err := c.UIDSearch(q.criteria(), nil).Wait()
	if err != nil {
		return nil, 0, err
	}
	uids := data.AllUIDs()
	total := len(uids)
	if total == 0 {
		return nil, 0, nil
	}
	slices.Sort(uids)
	uids = uids[max(0, len(uids)-maxDateSort):]
	if len(uids) > q.limit || q.dated() {
		var outside int
		if uids, outside, err = latestReceived(c, uids, q); err != nil {
			return nil, 0, err
		}
		total -= outside
		if len(uids) == 0 {
			return nil, total, nil
		}
	}
	msgs, err := c.Fetch(imap.UIDSetNum(uids...), &imap.FetchOptions{UID: true, Envelope: true, Flags: true, RFC822Size: true, InternalDate: true}).Collect()
	if err != nil {
		return nil, 0, err
	}
	out := make([]summary, 0, len(msgs))
	for _, msg := range msgs {
		s := summary{ID: msgID{folder, sel.UIDValidity, msg.UID}.String(), Folder: folder, SizeKB: (msg.RFC822Size + 1023) / 1024, received: msg.InternalDate}
		sent := msg.InternalDate
		if e := msg.Envelope; e != nil {
			s.Subject, s.From = e.Subject, formatAddresses(e.From)
			if !e.Date.IsZero() {
				sent = e.Date
			}
		}
		if !sent.IsZero() {
			s.Date = sent.In(m.location).Format(time.RFC3339)
		}
		s.Unread = !slices.Contains(msg.Flags, imap.FlagSeen)
		s.Flagged = slices.Contains(msg.Flags, imap.FlagFlagged)
		out = append(out, s)
	}
	slices.SortStableFunc(out, func(a, b summary) int { return b.received.Compare(a.received) })
	return out, total, nil
}

const maxDateSort = 20_000 // more wouldn't fit in the call's time

// latestReceived returns the q.limit UIDs among uids received last within q's days, and how many fell outside them.
func latestReceived(c *imapclient.Client, uids []imap.UID, q searchQuery) ([]imap.UID, int, error) {
	msgs, err := c.Fetch(imap.UIDSetNum(uids...), &imap.FetchOptions{UID: true, InternalDate: true}).Collect()
	if err != nil {
		return nil, 0, err
	}
	n := len(msgs)
	msgs = slices.DeleteFunc(msgs, func(m *imapclient.FetchMessageBuffer) bool { return !q.inRange(m.InternalDate) })
	slices.SortStableFunc(msgs, func(a, b *imapclient.FetchMessageBuffer) int { return b.InternalDate.Compare(a.InternalDate) })
	out := make([]imap.UID, 0, q.limit)
	for _, msg := range msgs[:min(len(msgs), q.limit)] {
		out = append(out, msg.UID)
	}
	return out, n - len(msgs), nil
}

func formatAddresses(list []imap.Address) string {
	out := make([]string, 0, len(list))
	for _, a := range list {
		addr := (&mail.Address{Name: a.Name, Address: a.Addr()}).String()
		out = append(out, addr)
	}
	return strings.Join(out, ", ")
}

func (m *mailer) read(ctx context.Context, id msgID, maxChars int) (*parsedMessage, error) {
	var msg *parsedMessage
	err := m.session(ctx, func(c *imapclient.Client) error {
		raw, err := fetchRaw(c, id)
		if err != nil {
			return err
		}
		msg, err = parseMessage(raw, maxChars, m.location)
		return err
	})
	return msg, err
}

// attachment fetches a message and returns its attachment number index, decoded.
func (m *mailer) attachment(ctx context.Context, id msgID, index int) (*attachment, error) {
	var a *attachment
	err := m.session(ctx, func(c *imapclient.Client) error {
		raw, err := fetchRaw(c, id)
		if err != nil {
			return err
		}
		a, err = attachmentAt(raw, index)
		return err
	})
	return a, err
}

// fetchRaw opens id's folder read-only and fetches the whole message with BODY.PEEK (so it stays unread).
func fetchRaw(c *imapclient.Client, id msgID) ([]byte, error) {
	if err := open(c, id, true); err != nil {
		return nil, err
	}
	set := imap.UIDSetNum(id.uid)
	sized, err := c.Fetch(set, &imap.FetchOptions{RFC822Size: true}).Collect()
	if err != nil {
		return nil, err
	}
	if len(sized) == 0 {
		return nil, errors.New("no such message (it may have been moved or deleted); search again")
	}
	if sized[0].RFC822Size > maxMessageBytes {
		return nil, fmt.Errorf("that message is %d MB, too large to read here", sized[0].RFC822Size>>20)
	}
	whole := &imap.FetchItemBodySection{Peek: true}
	msgs, err := c.Fetch(set, &imap.FetchOptions{BodySection: []*imap.FetchItemBodySection{whole}}).Collect()
	if err != nil {
		return nil, err
	}
	if len(msgs) == 0 {
		return nil, errors.New("no such message; search again")
	}
	return msgs[0].FindBodySection(whole), nil
}

// saveDraft appends d to the Drafts folder. Nothing is sent: the user sends it from Mail.
// For a reply it fills in what Mail would: recipients when none were given, their names, the subject and the quote.
func (m *mailer) saveDraft(ctx context.Context, d *draft, replyTo *msgID) (string, string, error) {
	var id, folder string
	err := m.session(ctx, func(c *imapclient.Client) error {
		if replyTo != nil {
			raw, err := fetchRaw(c, *replyTo)
			if err != nil {
				return err
			}
			orig, err := parseMessage(raw, maxMaxChars, m.location)
			if err != nil {
				return err
			}
			if orig.messageID == "" {
				return errors.New("the message being answered has no Message-ID, so a reply can't be threaded; draft it without reply_to")
			}
			d.inReplyTo, d.references = orig.messageID, orig.references
			if len(d.references) == 0 && orig.inReplyTo != "" {
				d.references = []string{orig.inReplyTo} // RFC 5322 3.6.4: the parent's In-Reply-To stands in
			}
			if len(d.to) == 0 {
				d.to = replyRecipients(orig, m.from.Address)
				if len(d.to) == 0 {
					return errors.New("the message being answered has no sender address to reply to; give to")
				}
			}
			nameFrom(d.to, orig)
			nameFrom(d.cc, orig)
			d.body = quoteReply(d.body, orig)
			if d.subject == "" {
				d.subject = orig.Subject
				if !strings.HasPrefix(strings.ToLower(d.subject), "re:") {
					d.subject = "Re: " + d.subject
				}
			}
		}
		raw, err := compose(*d, m.now().In(m.location))
		if err != nil {
			return err
		}
		list, err := listFolders(c, false)
		if err != nil {
			return err
		}
		folder = "Drafts"
		for _, l := range list {
			if roleOf(l) == "drafts" {
				folder = l.Mailbox
			}
		}
		cmd := c.Append(folder, int64(len(raw)), &imap.AppendOptions{Flags: []imap.Flag{imap.FlagDraft, imap.FlagSeen}, Time: m.now()})
		if _, err := cmd.Write(raw); err != nil {
			return err
		}
		if err := cmd.Close(); err != nil {
			return err
		}
		data, err := cmd.Wait()
		if err != nil {
			return err
		}
		if data != nil && data.UID != 0 {
			id = msgID{folder, data.UIDValidity, data.UID}.String()
		}
		return nil
	})
	return id, folder, err
}

// move uses MOVE where the server has it. iCloud doesn't, so there it is COPY, then \Deleted and UID EXPUNGE on that
// one UID, each step only once the one before succeeded. Not go-imap's own fallback: it pipelines all three, so a
// failed COPY would still delete the message, and it picks plain EXPUNGE (which also removes anything else already
// marked deleted in the folder) when the capabilities it cached before login don't list UIDPLUS.
func (m *mailer) move(ctx context.Context, id msgID, to string) error {
	if to == id.folder {
		return errors.New("it's already in that folder")
	}
	return m.session(ctx, func(c *imapclient.Client) error {
		caps := c.Caps()
		if !caps.Has(imap.CapMove) && !caps.Has(imap.CapUIDPlus) {
			return errors.New("this mail server can't move a single message safely (no MOVE or UIDPLUS), so mailbox won't")
		}
		list, err := listFolders(c, false)
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(list, func(l *imap.ListData) bool { return l.Mailbox == to }) {
			return fmt.Errorf("there's no folder %q (see mail_folders)", to)
		}
		if err := open(c, id, false); err != nil {
			return err
		}
		uid := imap.UIDSetNum(id.uid)
		if caps.Has(imap.CapMove) {
			_, err = c.Move(uid, to).Wait()
			return err
		}
		if _, err := c.Copy(uid, to).Wait(); err != nil {
			return fmt.Errorf("couldn't copy it to %q, so it was left where it was: %w", to, err)
		}
		deleted := &imap.StoreFlags{Op: imap.StoreFlagsAdd, Silent: true, Flags: []imap.Flag{imap.FlagDeleted}}
		if err := c.Store(uid, deleted, nil).Close(); err != nil {
			return fmt.Errorf("copied to %q, but couldn't remove the original: %w", to, err)
		}
		if err := c.UIDExpunge(uid).Close(); err != nil {
			return fmt.Errorf("copied to %q, but couldn't remove the original: %w", to, err)
		}
		return nil
	})
}

func (m *mailer) flag(ctx context.Context, id msgID, read, flagged *bool) error {
	return m.session(ctx, func(c *imapclient.Client) error {
		if err := open(c, id, false); err != nil {
			return err
		}
		for _, change := range []struct {
			set  *bool
			flag imap.Flag
		}{{read, imap.FlagSeen}, {flagged, imap.FlagFlagged}} {
			if change.set == nil {
				continue
			}
			op := imap.StoreFlagsDel
			if *change.set {
				op = imap.StoreFlagsAdd
			}
			store := &imap.StoreFlags{Op: op, Silent: true, Flags: []imap.Flag{change.flag}}
			if err := c.Store(imap.UIDSetNum(id.uid), store, nil).Close(); err != nil {
				return err
			}
		}
		return nil
	})
}
