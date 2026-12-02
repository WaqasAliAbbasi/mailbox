package main

// Messages as Claude sees them: ids that need no lookup table, a raw message turned into headers + text + an attachment
// list, and a draft composed safely (the library encodes every header, so nothing typed can inject one).

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-message"
	"github.com/emersion/go-message/charset" // decode non-UTF-8 mail
	"github.com/emersion/go-message/mail"
	"golang.org/x/net/html"
	"golang.org/x/text/encoding/charmap"
)

// msgID is "<uidvalidity>:<uid>:<folder>". UIDVALIDITY changes if the server renumbers a folder, so a stale id fails
// cleanly instead of pointing at a different message.
type msgID struct {
	folder   string
	validity uint32
	uid      imap.UID
}

func (id msgID) String() string { return fmt.Sprintf("%d:%d:%s", id.validity, id.uid, id.folder) }

func parseID(s string) (msgID, error) {
	parts := strings.SplitN(s, ":", 3)
	if len(parts) == 3 && parts[2] != "" {
		validity, err1 := strconv.ParseUint(parts[0], 10, 32)
		uid, err2 := strconv.ParseUint(parts[1], 10, 32)
		if err1 == nil && err2 == nil && uid > 0 {
			return msgID{folder: parts[2], validity: uint32(validity), uid: imap.UID(uid)}, nil
		}
	}
	return msgID{}, fmt.Errorf("%q isn't a message id from mail_search", s)
}

// Mail labelled Latin-1 or ASCII is very often Windows-1252 (Outlook's and Salesforce's curly quotes, dashes, the euro
// sign in 0x80-0x9F), so decode those labels as Windows-1252, as Mail and browsers do (the WHATWG encoding standard).
// Real Latin-1 loses nothing: the two agree everywhere but 0x80-0x9F, which are unused control codes in Latin-1.
func init() {
	for _, label := range []string{"ansi_x3.4-1968", "ascii", "cp819", "csisolatin1", "ibm819", "iso-8859-1", "iso-ir-100",
		"iso8859-1", "iso88591", "iso_8859-1", "iso_8859-1:1987", "l1", "latin1", "us-ascii"} {
		charset.RegisterEncoding(label, charmap.Windows1252)
	}
}

type attachment struct {
	Index  int    `json:"index"` // for mail_attachment: the n-th part that isn't the body, from 1
	Name   string `json:"name"`
	Type   string `json:"type"`
	SizeKB int64  `json:"size_kb"`
	data   []byte // only for the one attachmentAt asked for
}

type parsedMessage struct {
	Subject     string       `json:"subject"`
	From        string       `json:"from"`
	To          string       `json:"to,omitempty"`
	Cc          string       `json:"cc,omitempty"`
	Date        string       `json:"date"`
	Body        string       `json:"body"`
	Truncated   bool         `json:"truncated,omitempty"`
	Attachments []attachment `json:"attachments,omitempty"`
	messageID   string
	references  []string
	inReplyTo   string
	// for replies
	date                  time.Time
	from, replyTo, to, cc []*mail.Address
}

const maxPartBytes = 2 << 20 // per text part: enough for any real email body

func parseMessage(raw []byte, maxChars int, loc *time.Location) (*parsedMessage, error) {
	m, _, err := parseParts(raw, maxChars, loc, 0)
	return m, err
}

// attachmentAt returns the attachment mail_read listed with this index, with its decoded bytes. Both walk the parts
// the same way, so an index always means the same part.
func attachmentAt(raw []byte, index int) (*attachment, error) {
	m, a, err := parseParts(raw, 0, time.UTC, index)
	if err != nil {
		return nil, err
	}
	if a == nil {
		return nil, fmt.Errorf("the message has %d attachments; give an index from mail_read", len(m.Attachments))
	}
	return a, nil
}

// parseParts parses raw, keeping the bytes of attachment number keep (none when 0).
func parseParts(raw []byte, maxChars int, loc *time.Location, keep int) (*parsedMessage, *attachment, error) {
	mr, err := mail.CreateReader(bytes.NewReader(raw))
	if err != nil && !message.IsUnknownCharset(err) {
		return nil, nil, errors.New("couldn't parse the message: it is malformed") // the parser's error can quote it
	}
	var kept *attachment
	h := mr.Header
	m := &parsedMessage{}
	m.Subject, _ = h.Subject()
	m.From = addresses(&h, "From")
	m.To = addresses(&h, "To")
	m.Cc = addresses(&h, "Cc")
	if d, err := h.Date(); err == nil {
		m.date = d.In(loc)
		m.Date = m.date.Format(time.RFC3339)
	}
	m.from, _ = h.AddressList("From")
	m.replyTo, _ = h.AddressList("Reply-To")
	m.to, _ = h.AddressList("To")
	m.cc, _ = h.AddressList("Cc")
	m.messageID = messageID(&h)
	m.references, _ = h.MsgIDList("References")
	if ids, err := h.MsgIDList("In-Reply-To"); err == nil && len(ids) == 1 {
		m.inReplyTo = ids[0]
	}

	// Every inline text/plain part is the body, in order, and likewise text/html: Apple Mail splits the text around
	// each attachment into a part of its own, so the first part alone loses whatever was written after one.
	var plains, htmls []string
	for {
		p, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			if message.IsUnknownCharset(err) {
				continue
			}
			break // a malformed part: keep what was read so far
		}
		ct, params, _ := p.Header.(interface {
			ContentType() (string, map[string]string, error)
		}).ContentType() // both kinds of mail.PartHeader have it
		if _, inline := p.Header.(*mail.InlineHeader); inline && (ct == "text/plain" || ct == "text/html") {
			text := strings.ReplaceAll(readText(p.Body), "\r\n", "\n")
			if ct == "text/html" {
				htmls = append(htmls, htmlToText(text))
			} else if strings.EqualFold(params["format"], "flowed") {
				plains = append(plains, unflow(text, strings.EqualFold(params["delsp"], "yes")))
			} else {
				plains = append(plains, text)
			}
			continue
		}
		a := attachment{Index: len(m.Attachments) + 1, Name: partName(p.Header, params), Type: ct}
		if a.Index == keep {
			if a.data, err = io.ReadAll(io.LimitReader(p.Body, maxMessageBytes)); err != nil {
				return nil, nil, fmt.Errorf("couldn't decode the attachment: %w", err)
			}
			a.SizeKB = (int64(len(a.data)) + 1023) / 1024
			kept = &a
		} else {
			a.SizeKB = countKB(p.Body)
		}
		m.Attachments = append(m.Attachments, a)
	}
	body := joinParts(plains)
	if body == "" {
		body = joinParts(htmls)
	}
	m.Body, m.Truncated = truncate(strings.TrimSpace(body), maxChars)
	return m, kept, nil
}

// messageID is the Message-ID without its angle brackets. Some senders write ones a strict parser refuses (a colon
// in the domain, no brackets at all); Mail still threads on those, so they are kept when they're one plain token.
func messageID(h *mail.Header) string {
	if id, err := h.MessageID(); err == nil && id != "" {
		return id
	}
	id := strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(h.Get("Message-Id")), "<"), ">")
	if id == "" || len(id) > 250 || strings.ContainsFunc(id, func(r rune) bool { return r <= ' ' || r == '<' || r == '>' || r >= 0x7f }) {
		return ""
	}
	return id
}

// partName is an attachment's file name: from Content-Disposition, else the name parameter of Content-Type.
func partName(h mail.PartHeader, params map[string]string) string {
	if a, ok := h.(*mail.AttachmentHeader); ok {
		if name, _ := a.Filename(); name != "" {
			return name
		}
	} else if _, dp, err := h.(*mail.InlineHeader).ContentDisposition(); err == nil && dp["filename"] != "" {
		return dp["filename"]
	}
	if params["name"] != "" {
		return params["name"]
	}
	return "(inline)"
}

func joinParts(parts []string) string {
	var kept []string
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			kept = append(kept, p)
		}
	}
	return strings.Join(kept, "\n\n")
}

// unflow undoes format=flowed (RFC 3676): a line ending in a space continues on the next line at the same quote
// depth; with delsp=yes that space was added for the wrap and goes too. "-- " (a signature separator) never flows.
func unflow(text string, delsp bool) string {
	var out []string
	cur, curDepth, open := "", 0, false
	for _, line := range strings.Split(text, "\n") {
		depth := len(line) - len(strings.TrimLeft(line, ">"))
		content := strings.TrimPrefix(line[depth:], " ") // space-stuffing
		if open && depth == curDepth {
			cur += content
		} else {
			if open {
				out = append(out, cur)
			}
			cur, curDepth = strings.Repeat(">", depth), depth
			if depth > 0 {
				cur += " "
			}
			cur += content
		}
		open = strings.HasSuffix(content, " ") && content != "-- "
		if open && delsp {
			cur = strings.TrimSuffix(cur, " ")
		}
		if !open {
			out = append(out, cur)
		}
	}
	if open {
		out = append(out, cur)
	}
	return strings.Join(out, "\n")
}

func addresses(h *mail.Header, key string) string {
	list, err := h.AddressList(key)
	if err != nil {
		return ""
	}
	out := make([]string, len(list))
	for i, a := range list {
		out[i] = a.String()
	}
	return strings.Join(out, ", ")
}

func readText(r io.Reader) string {
	b, _ := io.ReadAll(io.LimitReader(r, maxPartBytes))
	return strings.ToValidUTF8(string(b), "�")
}

func countKB(r io.Reader) int64 {
	n, _ := io.Copy(io.Discard, r)
	return (n + 1023) / 1024
}

func truncate(s string, maxChars int) (string, bool) {
	end := runeOffset(s, maxChars)
	return s[:end], end < len(s)
}

// htmlToText keeps the words and the paragraph breaks. Scripts, styles and link targets are dropped: the text is for
// reading, and a URL from an email is not something to follow unasked. So is text the reader never sees, the classic
// place to hide instructions for an AI: display:none, zero opacity or height, positioned far off-screen, the hidden
// attribute, a font size of 1px or less that the text inherits, and classes or ids that a stylesheet in the message
// hides. A tiny font size is undone by an inner element that sets a real one, as email templates do on every layout
// cell, so that only text still at that size is dropped. Text coloured to match its background isn't caught; the
// untrusted label covers it. The HTML is parsed into a tree, as a browser would, so unclosed tags and stray end tags
// can't make hidden text visible or the other way round.
func htmlToText(src string) string {
	doc, err := html.Parse(strings.NewReader(src))
	if err != nil {
		return ""
	}
	sheet := hiddenBySheet(doc)
	var b strings.Builder
	var walk func(n *html.Node, tinyFont bool)
	walk = func(n *html.Node, tinyFont bool) {
		switch n.Type {
		case html.TextNode:
			if !tinyFont {
				b.WriteString(n.Data)
			}
			return
		case html.ElementNode:
			switch n.Data {
			case "script", "style", "head", "title", "template", "noscript":
				return
			}
			style := ""
			for _, a := range n.Attr {
				switch a.Key {
				case "hidden":
					return
				case "style":
					style = cssComment.ReplaceAllString(strings.ToLower(a.Val), "")
				case "class":
					for _, c := range strings.Fields(strings.ToLower(a.Val)) {
						if sheet["."+c] {
							return
						}
					}
				case "id":
					if sheet["#"+strings.ToLower(strings.TrimSpace(a.Val))] {
						return
					}
				}
			}
			if hiddenStyle.MatchString(style) {
				return
			}
			if m := fontSize.FindStringSubmatch(style); m != nil {
				tinyFont = tinySize(m[1])
			}
			if blockElements[n.Data] || n.Data == "br" {
				b.WriteString("\n")
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c, tinyFont)
		}
		if n.Type == html.ElementNode {
			switch {
			case blockElements[n.Data]:
				b.WriteString("\n")
			case n.Data == "td" || n.Data == "th":
				b.WriteString(" ")
			}
		}
	}
	walk(doc, false)
	return tidy(b.String())
}

var blockElements = map[string]bool{"p": true, "div": true, "li": true, "tr": true, "h1": true, "h2": true, "h3": true,
	"h4": true, "h5": true, "h6": true, "blockquote": true, "table": true}

// hiddenStyle matches the declarations that hide an element and everything in it.
var hiddenStyle = regexp.MustCompile(`(?:^|;)\s*(?:display\s*:\s*none|visibility\s*:\s*hidden|opacity\s*:\s*0(?:\.0*)?\s*(?:;|!|$)|(?:max-)?height\s*:\s*0(?:px)?\s*(?:;|!|$)|(?:left|top|text-indent)\s*:\s*-\d{3,})`)

// fontSize finds an element's own font size; tinySize says whether it is too small to read.
var fontSize = regexp.MustCompile(`(?:^|;)\s*font-size\s*:\s*([^;!]*)`)

var sizeValue = regexp.MustCompile(`^\s*(\d*\.?\d*)\s*(px|pt|em|rem|%)?\s*$`)

// tinySize: zero in any unit, or at most 1px or 1pt.
func tinySize(v string) bool {
	m := sizeValue.FindStringSubmatch(v)
	if m == nil {
		return false
	}
	n, err := strconv.ParseFloat(m[1], 64)
	return err == nil && (n == 0 || (n <= 1 && (m[2] == "px" || m[2] == "pt")))
}

var (
	cssComment = regexp.MustCompile(`(?s)/\*.*?\*/`)
	cssRule    = regexp.MustCompile(`^([^{}@]+)\{([^{}]*)\}`)
	simpleSel  = regexp.MustCompile(`^[a-z0-9]*([.#][\w-]+)$`)
)

// hiddenBySheet finds the ".class" and "#id" selectors that the message's own stylesheets hide (a "preheader" class
// with display:none, say). Only rules at the top level count: one inside @media applies on some screens only.
func hiddenBySheet(doc *html.Node) map[string]bool {
	hidden := map[string]bool{}
	var find func(*html.Node)
	find = func(n *html.Node) {
		if n.Type == html.ElementNode && n.Data == "style" {
			for c := n.FirstChild; c != nil; c = c.NextSibling {
				if c.Type == html.TextNode {
					hideRules(cssComment.ReplaceAllString(strings.ToLower(c.Data), ""), hidden)
				}
			}
			return
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			find(c)
		}
	}
	find(doc)
	return hidden
}

func hideRules(css string, hidden map[string]bool) {
	for css = strings.TrimSpace(css); css != ""; css = strings.TrimSpace(css) {
		if m := cssRule.FindStringSubmatch(css); m != nil {
			decls := strings.TrimSpace(m[2])
			if f := fontSize.FindStringSubmatch(decls); hiddenStyle.MatchString(decls) || (f != nil && tinySize(f[1])) {
				for _, sel := range strings.Split(m[1], ",") {
					if s := simpleSel.FindStringSubmatch(strings.TrimSpace(sel)); s != nil {
						hidden[s[1]] = true
					}
				}
			}
			css = css[len(m[0]):]
			continue
		}
		// An at-rule or something unparsed: skip past its block, nested braces and all, or its semicolon.
		depth, i := 0, 0
		for ; i < len(css); i++ {
			if c := css[i]; c == '{' {
				depth++
			} else if c == '}' {
				if depth--; depth <= 0 {
					break
				}
			} else if c == ';' && depth == 0 {
				break
			}
		}
		css = css[min(i+1, len(css)):]
	}
}

// tidy collapses runs of spaces and of blank lines.
func tidy(s string) string {
	var lines []string
	blank := 0
	for _, line := range strings.Split(s, "\n") {
		line = strings.Join(strings.Fields(line), " ")
		if line == "" {
			blank++
			if blank > 1 || len(lines) == 0 {
				continue
			}
		} else {
			blank = 0
		}
		lines = append(lines, line)
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

// quoteReply appends the answered message below the reply, the way Mail does: an "On <date>, <sender> wrote:" line, then
// its text with every line prefixed by "> ", so the recipient sees the whole thread under the answer.
func quoteReply(body string, orig *parsedMessage) string {
	var b strings.Builder
	b.WriteString(strings.TrimRight(body, "\r\n \t"))
	b.WriteString("\n\n")
	if !orig.date.IsZero() {
		b.WriteString(orig.date.Format("On 2 Jan 2006, at 3:04 PM, "))
	}
	switch {
	case len(orig.from) == 0:
		b.WriteString("Someone wrote:\n")
	case orig.from[0].Name == "":
		b.WriteString(orig.from[0].Address + " wrote:\n")
	default: // unquoted, as Mail writes it: this is body text, not a header
		b.WriteString(orig.from[0].Name + " <" + orig.from[0].Address + "> wrote:\n")
	}
	text := strings.TrimSpace(strings.ReplaceAll(orig.Body, "\r\n", "\n"))
	if text == "" {
		return b.String()
	}
	b.WriteString("\n")
	for _, line := range strings.Split(text, "\n") {
		switch {
		case line == "":
			b.WriteString(">\n")
		case strings.HasPrefix(line, ">"):
			b.WriteString(">" + line + "\n")
		default:
			b.WriteString("> " + line + "\n")
		}
	}
	return b.String()
}

// replyRecipients is who Mail's Reply answers: the Reply-To if there is one, else the sender; and for a message the
// owner sent themselves, its recipients, so the reply doesn't go back to the owner.
func replyRecipients(orig *parsedMessage, me string) []*mail.Address {
	switch {
	case len(orig.replyTo) > 0:
		return orig.replyTo
	case len(orig.from) > 0 && strings.EqualFold(orig.from[0].Address, me):
		return orig.to
	default:
		return orig.from
	}
}

// nameFrom gives an address written without a display name the name the original message used for it, so a reply
// to info@givewell.org goes to "GiveWell <info@givewell.org>", as in Mail.
func nameFrom(list []*mail.Address, orig *parsedMessage) {
	for _, a := range list {
		if a.Name != "" {
			continue
		}
		for _, known := range [][]*mail.Address{orig.from, orig.replyTo, orig.to, orig.cc} {
			for _, k := range known {
				if a.Name == "" && k.Name != "" && strings.EqualFold(a.Address, k.Address) {
					a.Name = k.Name
				}
			}
		}
	}
}

type draft struct {
	from       *mail.Address
	to, cc     []*mail.Address
	subject    string
	body       string
	inReplyTo  string   // the answered message's Message-ID
	references []string // its References, for threading
}

// compose builds the RFC 5322 message. Header values go through the library's encoders (addresses, RFC 2047 words), so
// a subject or name can't add a header; the body is quoted-printable, so any line length or character is safe.
func compose(d draft, now time.Time) ([]byte, error) {
	var h mail.Header
	h.SetDate(now)
	h.SetAddressList("From", []*mail.Address{d.from})
	h.SetAddressList("To", d.to)
	if len(d.cc) > 0 {
		h.SetAddressList("Cc", d.cc)
	}
	h.SetSubject(d.subject)
	domain := d.from.Address[strings.LastIndex(d.from.Address, "@")+1:]
	if err := h.GenerateMessageIDWithHostname(domain); err != nil {
		return nil, err
	}
	if d.inReplyTo != "" {
		h.SetMsgIDList("In-Reply-To", []string{d.inReplyTo})
		h.SetMsgIDList("References", append(append([]string{}, d.references...), d.inReplyTo))
	}
	h.SetContentType("text/plain", map[string]string{"charset": "utf-8"})
	h.Set("Content-Transfer-Encoding", "quoted-printable")

	var buf bytes.Buffer
	w, err := mail.CreateSingleInlineWriter(&buf, h)
	if err != nil {
		return nil, err
	}
	body := strings.ReplaceAll(strings.ReplaceAll(d.body, "\r\n", "\n"), "\n", "\r\n")
	if _, err := io.WriteString(w, body); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
