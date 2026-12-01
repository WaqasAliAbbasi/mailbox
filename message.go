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
	"unicode/utf8"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-message"
	_ "github.com/emersion/go-message/charset" // decode non-UTF-8 mail
	"github.com/emersion/go-message/mail"
	"golang.org/x/net/html"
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

type attachment struct {
	Name   string `json:"name"`
	Type   string `json:"type"`
	SizeKB int64  `json:"size_kb"`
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
}

const maxPartBytes = 2 << 20 // per text part: enough for any real email body

func parseMessage(raw []byte, maxChars int, loc *time.Location) (*parsedMessage, error) {
	mr, err := mail.CreateReader(bytes.NewReader(raw))
	if err != nil && !message.IsUnknownCharset(err) {
		return nil, fmt.Errorf("couldn't parse the message: %w", err)
	}
	h := mr.Header
	m := &parsedMessage{}
	m.Subject, _ = h.Subject()
	m.From = addresses(&h, "From")
	m.To = addresses(&h, "To")
	m.Cc = addresses(&h, "Cc")
	if d, err := h.Date(); err == nil {
		m.Date = d.In(loc).Format(time.RFC3339)
	}
	m.messageID, _ = h.MessageID()
	m.references, _ = h.MsgIDList("References")

	var plain, htmlBody string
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
		switch ph := p.Header.(type) {
		case *mail.InlineHeader:
			ct, _, _ := ph.ContentType()
			switch {
			case ct == "text/plain" && plain == "":
				plain = readText(p.Body)
			case ct == "text/html" && htmlBody == "":
				htmlBody = readText(p.Body)
			case !strings.HasPrefix(ct, "text/"):
				m.Attachments = append(m.Attachments, attachment{Name: "(inline)", Type: ct, SizeKB: countKB(p.Body)})
			}
		case *mail.AttachmentHeader:
			name, _ := ph.Filename()
			ct, _, _ := ph.ContentType()
			m.Attachments = append(m.Attachments, attachment{Name: name, Type: ct, SizeKB: countKB(p.Body)})
		}
	}
	body := plain
	if strings.TrimSpace(body) == "" {
		body = htmlToText(htmlBody)
	}
	m.Body, m.Truncated = truncate(strings.TrimSpace(body), maxChars)
	return m, nil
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
	if utf8.RuneCountInString(s) <= maxChars {
		return s, false
	}
	return string([]rune(s)[:maxChars]), true
}

// htmlToText keeps the words and the paragraph breaks. Scripts, styles and link targets are dropped: the text is for
// reading, and a URL from an email is not something to follow unasked. So is text the reader never sees (display:none,
// zero size or opacity, the hidden attribute): the classic place to hide instructions for an AI. Text coloured to match
// its background isn't caught; the untrusted label covers it.
func htmlToText(src string) string {
	var b strings.Builder
	z := html.NewTokenizer(strings.NewReader(src))
	skip := 0
	var hiddenTag string // the element whose contents are hidden, while inside one
	hiddenDepth := 0     // how many elements named hiddenTag are open inside it
	for {
		tt := z.Next()
		switch tt {
		case html.ErrorToken:
			return tidy(b.String())
		case html.StartTagToken, html.SelfClosingTagToken:
			name, hasAttr := z.TagName()
			tag := string(name)
			if hiddenTag != "" {
				if tag == hiddenTag && tt == html.StartTagToken {
					hiddenDepth++
				}
				continue
			}
			if tt == html.StartTagToken && !voidElements[tag] && hasAttr && isHidden(z) {
				hiddenTag, hiddenDepth = tag, 0
				continue
			}
			switch tag {
			case "script", "style", "head", "title":
				if tt == html.StartTagToken {
					skip++
				}
			case "br", "p", "div", "li", "tr", "h1", "h2", "h3", "h4", "h5", "h6", "blockquote", "table":
				b.WriteString("\n")
			}
		case html.EndTagToken:
			name, _ := z.TagName()
			tag := string(name)
			if hiddenTag != "" {
				if tag == hiddenTag {
					if hiddenDepth == 0 {
						hiddenTag = ""
					} else {
						hiddenDepth--
					}
				}
				continue
			}
			switch tag {
			case "script", "style", "head", "title":
				if skip > 0 {
					skip--
				}
			case "p", "div", "li", "tr", "h1", "h2", "h3", "h4", "h5", "h6", "blockquote", "table":
				b.WriteString("\n")
			case "td", "th":
				b.WriteString(" ")
			}
		case html.TextToken:
			if skip == 0 && hiddenTag == "" {
				b.Write(z.Text())
			}
		}
	}
}

var voidElements = map[string]bool{"area": true, "base": true, "br": true, "col": true, "embed": true, "hr": true,
	"img": true, "input": true, "link": true, "meta": true, "source": true, "track": true, "wbr": true}

// hiddenStyle matches the inline styles that make an element invisible.
var hiddenStyle = regexp.MustCompile(`(?:^|;)\s*(?:display\s*:\s*none|visibility\s*:\s*hidden|opacity\s*:\s*0(?:\.0*)?\s*(?:;|!|$)|font-size\s*:\s*0(?:\.0*)?(?:px|pt|em|rem|%)?\s*(?:;|!|$)|(?:max-)?height\s*:\s*0(?:px)?\s*(?:;|!|$))`)

// isHidden reads the current tag's attributes (consuming them).
func isHidden(z *html.Tokenizer) bool {
	for {
		key, value, more := z.TagAttr()
		switch string(key) {
		case "hidden":
			return true
		case "style":
			if hiddenStyle.MatchString(strings.ToLower(string(value))) {
				return true
			}
		}
		if !more {
			return false
		}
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
