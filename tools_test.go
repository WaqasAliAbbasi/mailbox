package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-message/mail"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestRequireScope(t *testing.T) {
	req := func(info *auth.TokenInfo) *mcp.CallToolRequest {
		return &mcp.CallToolRequest{Extra: &mcp.RequestExtra{TokenInfo: info}}
	}
	if err := requireScope(req(&auth.TokenInfo{Scopes: []string{"mailbox:read", "mailbox:write"}}), scopeWrite); err != nil {
		t.Fatal(err)
	}
	for name, r := range map[string]*mcp.CallToolRequest{
		"read only":    req(&auth.TokenInfo{Scopes: []string{"mailbox:read"}}),
		"no token":     req(nil),
		"no extra":     {},
		"scope prefix": req(&auth.TokenInfo{Scopes: []string{"mailbox:writer"}}),
	} {
		if err := requireScope(r, scopeWrite); err == nil {
			t.Errorf("%s: allowed a change", name)
		}
	}
}

func TestParseID(t *testing.T) {
	id, err := parseID("123:45:Folder: with colons")
	if err != nil || id.validity != 123 || id.uid != 45 || id.folder != "Folder: with colons" {
		t.Fatalf("got %+v, %v", id, err)
	}
	if id.String() != "123:45:Folder: with colons" {
		t.Fatalf("round trip: %s", id)
	}
	for _, bad := range []string{"", "1:2", "1:2:", "x:2:INBOX", "1:x:INBOX", "1:0:INBOX", "-1:2:INBOX", "4294967296:2:INBOX"} {
		if _, err := parseID(bad); err == nil {
			t.Errorf("%q parsed", bad)
		}
	}
}

func TestSearchQuery(t *testing.T) {
	q, err := searchIn{Since: "2026-11-01", Limit: 500}.query(time.UTC)
	if err != nil || q.folder != "INBOX" || q.limit != maxLimit || q.since.Day() != 1 {
		t.Fatalf("got %+v, %v", q, err)
	}
	if q, _ := (searchIn{}).query(time.UTC); q.limit != defaultLimit {
		t.Fatalf("default limit %d", q.limit)
	}
	for name, in := range map[string]searchIn{
		"line break":     {Text: "a\r\nb"},
		"NUL":            {From: "a\x00"},
		"folder control": {Folder: "INBOX\n"},
		"too long":       {Subject: strings.Repeat("é", maxText)},
		"bad since":      {Since: "yesterday"},
		"bad before":     {Before: "2026-13-01"},
		"folder and all": {Folder: "Archive", AllFolders: true},
	} {
		if _, err := in.query(time.UTC); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestDraftInput(t *testing.T) {
	d, replyTo, err := draftIn{To: []string{"Ann <ann@example.com>"}, Cc: []string{"bob@example.com"}, Subject: "Hi", Body: "x"}.draft(&mail.Address{Name: "Me", Address: "me@icloud.com"})
	if err != nil || replyTo != nil || d.to[0].Address != "ann@example.com" || d.cc[0].Address != "bob@example.com" || d.from.Address != "me@icloud.com" {
		t.Fatalf("got %+v %v %v", d, replyTo, err)
	}
	if _, replyTo, err := (draftIn{To: []string{"a@example.com"}, Body: "x", ReplyTo: "1:2:INBOX"}).draft(&mail.Address{Address: "me@icloud.com"}); err != nil || replyTo.uid != 2 {
		t.Fatalf("a reply needs no subject: %v %v", replyTo, err)
	}
	if d, replyTo, err := (draftIn{Body: "x", ReplyTo: "1:2:INBOX"}).draft(&mail.Address{Address: "me@icloud.com"}); err != nil || replyTo == nil || len(d.to) != 0 {
		t.Fatalf("a reply needs no recipients (they come from the original): %v %v", replyTo, err)
	}

	many := make([]string, maxRecipients+1)
	for i := range many {
		many[i] = "a@example.com"
	}
	for name, in := range map[string]draftIn{
		"no recipients":     {Subject: "s"},
		"only cc":           {Cc: []string{"a@example.com"}, Subject: "s"},
		"too many":          {To: many, Subject: "s"},
		"not an address":    {To: []string{"nobody"}, Subject: "s"},
		"header in address": {To: []string{"a@example.com\r\nBcc: b@example.com"}, Subject: "s"},
		"header in subject": {To: []string{"a@example.com"}, Subject: "s\r\nBcc: b@example.com"},
		"no subject":        {To: []string{"a@example.com"}},
		"long subject":      {To: []string{"a@example.com"}, Subject: strings.Repeat("s", 501)},
		"huge body":         {To: []string{"a@example.com"}, Subject: "s", Body: strings.Repeat("b", maxBodyBytes+1)},
		"bad reply_to":      {To: []string{"a@example.com"}, ReplyTo: "INBOX"},
	} {
		if _, _, err := in.draft(&mail.Address{Address: "me@icloud.com"}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// Days are the user's: iCloud compares SINCE and BEFORE with the UTC date, so a message at 07:28 in Hong Kong on
// 2 Dec (23:28 UTC on 1 Dec) must still be "since 2026-12-02" and not "before 2026-12-02".
func TestSearchDaysAreLocal(t *testing.T) {
	hk := time.FixedZone("HKT", 8*3600)
	q, err := searchIn{Since: "2026-12-02", Before: "2026-12-04"}.query(hk)
	if err != nil {
		t.Fatal(err)
	}
	c := q.criteria()
	if got := c.Since.Format(time.DateOnly) + " " + c.Before.Format(time.DateOnly); got != "2026-12-01 2026-12-05" {
		t.Fatalf("IMAP range should be widened a day each way: %s", got)
	}
	for at, want := range map[string]bool{
		"2026-12-01T23:28:00Z": true,  // 07:28 HKT on the 2nd
		"2026-12-01T15:59:59Z": false, // 23:59 HKT on the 1st
		"2026-12-03T15:59:59Z": true,  // 23:59 HKT on the 3rd
		"2026-12-03T16:00:00Z": false, // midnight HKT on the 4th
	} {
		tm, _ := time.Parse(time.RFC3339, at)
		if q.inRange(tm) != want {
			t.Errorf("%s: inRange %v", at, !want)
		}
	}
	if q, _ := (searchIn{}).query(hk); q.dated() || !q.inRange(time.Now()) {
		t.Error("no dates should match everything")
	}
}

func TestConfig(t *testing.T) {
	env := map[string]string{"PUBLIC_URL": "https://mailbox.example/", "WARDEN_URL": "https://warden.example", "IMAP_USERNAME": "me@icloud.com", "IMAP_PASSWORD": "pw"}
	get := func(k string) string { return env[k] }
	c, err := loadConfig(get)
	if err != nil || c.resource != "https://mailbox.example/mcp" || c.imapAddr != "imap.mail.me.com:993" || c.location != time.UTC {
		t.Fatalf("got %+v, %v", c, err)
	}
	if _, err := origin("X", "http://localhost:3000"); err != nil {
		t.Fatal("http should be allowed on localhost")
	}
	for _, bad := range []string{"", "http://mailbox.example", "https://mailbox.example/mcp", "https://u:p@mailbox.example", "https://mailbox.example?x=1", "mailbox.example"} {
		if _, err := origin("X", bad); err == nil {
			t.Errorf("%q accepted as an origin", bad)
		}
	}
	env["IMAP_PASSWORD"] = ""
	if _, err := loadConfig(get); err == nil {
		t.Error("started without a password")
	}
	env["IMAP_PASSWORD"], env["TIMEZONE"] = "pw", "Mars/Olympus"
	if _, err := loadConfig(get); err == nil {
		t.Error("accepted a bad timezone")
	}
	env["TIMEZONE"], env["FROM_NAME"] = "", "Me Myself"
	if c, err := loadConfig(get); err != nil || c.from.String() != `"Me Myself" <me@icloud.com>` {
		t.Fatalf("from: %v %v", c, err)
	}
	env["FROM_NAME"] = "Me\r\nBcc: x@example.com"
	if _, err := loadConfig(get); err == nil {
		t.Error("accepted a multi-line FROM_NAME")
	}
}

func TestRoutes(t *testing.T) {
	w := newFakeWarden(t)
	cfg := &config{publicURL: "https://mailbox.example", resource: testResource, wardenURL: w.URL}
	h := routes(cfg, &mailer{}, newWardenVerifier(w.URL, testResource))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader("{}")))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("/mcp without a token: %d", rec.Code)
	}
	got := rec.Header().Get("WWW-Authenticate")
	if !strings.Contains(got, "https://mailbox.example/.well-known/oauth-protected-resource/mcp") {
		t.Fatalf("challenge doesn't point at the metadata: %q", got)
	}
	// Claude asks warden for exactly the challenge's scope: naming only mailbox:read would make every connection read-only.
	if strings.Contains(got, "scope=") {
		t.Fatalf("challenge names a scope: %q", got)
	}
	if rec.Header().Get("Content-Security-Policy") == "" {
		t.Fatal("no security headers")
	}

	// A token for the right app without mailbox:read is refused before any tool runs: a 401, so Claude connects again.
	c := w.validClaims(time.Now())
	c["scope"] = "mailbox:write"
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer "+w.token(c))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("token without mailbox:read: %d", rec.Code)
	}

	// A token with both scopes reaches MCP.
	req = httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`))
	req.Header.Set("Authorization", "Bearer "+w.token(w.validClaims(time.Now())))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "mail_search") {
		t.Fatalf("valid token: %d %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/.well-known/oauth-protected-resource/mcp", nil))
	var meta struct {
		Resource             string   `json:"resource"`
		AuthorizationServers []string `json:"authorization_servers"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&meta); err != nil || meta.Resource != testResource || meta.AuthorizationServers[0] != w.URL {
		t.Fatalf("metadata: %+v %v", meta, err)
	}
}

func TestToolsNeedWriteScope(t *testing.T) {
	// The handlers must refuse before touching IMAP: this mailer would panic if dialled.
	s := newServer(&mailer{}, "")
	ct, st := mcp.NewInMemoryTransports()
	ctx := context.Background()
	if _, err := s.Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	for name, args := range map[string]map[string]any{
		"mail_draft": {"to": []string{"a@example.com"}, "subject": "s", "body": "b"},
		"mail_move":  {"id": "1:2:INBOX", "to": "Trash"},
		"mail_flag":  {"id": "1:2:INBOX", "read": true},
	} {
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !res.IsError || !strings.Contains(textOf(res), scopeWrite) {
			t.Errorf("%s ran without %s: %s", name, scopeWrite, textOf(res))
		}
	}
}

func textOf(res *mcp.CallToolResult) string {
	var b strings.Builder
	for _, c := range res.Content {
		if t, ok := c.(*mcp.TextContent); ok {
			b.WriteString(t.Text)
		}
	}
	return b.String()
}

func TestRoleOf(t *testing.T) {
	for _, c := range []struct {
		l    *imap.ListData
		want string
	}{
		{&imap.ListData{Mailbox: "Deleted Messages", Attrs: []imap.MailboxAttr{imap.MailboxAttrTrash}}, "trash"},
		{&imap.ListData{Mailbox: "Drafts"}, "drafts"}, // iCloud doesn't mark it
		{&imap.ListData{Mailbox: "Junk"}, "junk"},
		{&imap.ListData{Mailbox: "other@outlook.com/Archive"}, ""}, // only top-level names count
		{&imap.ListData{Mailbox: "Receipts"}, ""},
	} {
		if got := roleOf(c.l); got != c.want {
			t.Errorf("%s: %q, want %q", c.l.Mailbox, got, c.want)
		}
	}
}

func TestAuditLogLeavesOutContent(t *testing.T) {
	for name, c := range map[string]struct {
		args string
		want string
	}{
		"search": {`{"text":"divorce lawyer","from":"ann","all_folders":true}`, `[all_folders true]`},
		"read":   {`{"id":"1:2:INBOX","max_chars":10}`, `[id 1:2:INBOX]`},
		"move":   {`{"id":"1:2:INBOX","to":"Deleted Messages"}`, `[id 1:2:INBOX to_folder Deleted Messages]`},
		"flag":   {`{"id":"1:2:INBOX","read":false}`, `[id 1:2:INBOX read false]`},
		"draft": {`{"to":["Ann <ann@Example.com>","bob@example.com"],"cc":["x@evil.example","nonsense"],"subject":"secret","body":"secret","reply_to":"1:2:INBOX"}`,
			`[reply_to 1:2:INBOX recipient_domains [example.com evil.example ?]]`},
		"garbage": {`not json`, `[]`},
	} {
		if got := fmt.Sprint(touched(json.RawMessage(c.args))); got != c.want {
			t.Errorf("%s: %s, want %s", name, got, c.want)
		}
	}
}

func TestConnectionsAreLimited(t *testing.T) {
	block := make(chan struct{})
	dialled := make(chan struct{}, maxConnections+1)
	m := &mailer{slots: make(chan struct{}, maxConnections), wait: 50 * time.Millisecond, dial: func() (*imapclient.Client, error) {
		dialled <- struct{}{}
		<-block
		return nil, errors.New("test: no server")
	}}
	errs := make(chan error, maxConnections)
	for range maxConnections {
		go func() { errs <- m.session(context.Background(), nil) }()
	}
	for range maxConnections {
		<-dialled
	}
	if err := m.session(context.Background(), nil); err == nil || !strings.Contains(err.Error(), "busy") {
		t.Fatalf("a call beyond the limit: %v", err)
	}
	close(block)
	for range maxConnections {
		<-errs
	}
	if len(m.slots) != 0 {
		t.Fatal("slots weren't given back")
	}
}
