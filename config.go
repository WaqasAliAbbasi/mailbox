package main

import (
	"fmt"
	"net/url"
	"strings"
	"time"
	_ "time/tzdata" // the image has no zoneinfo

	"github.com/emersion/go-message/mail"
)

type config struct {
	publicURL string // this server's origin, no trailing slash
	resource  string // publicURL + "/mcp": the `aud` warden puts in tokens for this app
	wardenURL string // the issuer, compared to `iss` exactly
	port      string
	imapAddr  string
	username  string        // the iCloud address
	from      *mail.Address // the From of drafts: username, with FROM_NAME as its display name
	password  string        // an app-specific password (appleid.apple.com)
	location  *time.Location
}

// loadConfig validates everything at boot: a bad value stops the process before it serves anything.
func loadConfig(get func(string) string) (*config, error) {
	publicURL, err := origin("PUBLIC_URL", get("PUBLIC_URL"))
	if err != nil {
		return nil, err
	}
	wardenURL, err := origin("WARDEN_URL", get("WARDEN_URL"))
	if err != nil {
		return nil, err
	}
	c := &config{
		publicURL: publicURL,
		resource:  publicURL + "/mcp",
		wardenURL: wardenURL,
		port:      or(get("PORT"), "3000"),
		imapAddr:  or(get("IMAP_ADDRESS"), "imap.mail.me.com:993"),
		username:  get("IMAP_USERNAME"),
		password:  get("IMAP_PASSWORD"),
	}
	if c.username == "" || c.password == "" {
		return nil, fmt.Errorf("IMAP_USERNAME and IMAP_PASSWORD are required (an iCloud address and an app-specific password)")
	}
	name := get("FROM_NAME")
	if strings.ContainsAny(name, "\r\n") || len(name) > 100 {
		return nil, fmt.Errorf("FROM_NAME must be one line, at most 100 characters")
	}
	c.from = &mail.Address{Name: name, Address: c.username}
	if c.location, err = time.LoadLocation(or(get("TIMEZONE"), "UTC")); err != nil {
		return nil, fmt.Errorf("TIMEZONE: %w", err)
	}
	return c, nil
}

// origin accepts a bare https origin (plain http only on localhost) and returns it without a trailing slash.
func origin(name, value string) (string, error) {
	u, err := url.Parse(value)
	bad := fmt.Errorf("%s must be an origin like https://example.waqasali.dev (http only on localhost)", name)
	if err != nil || u.Host == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return "", bad
	}
	local := u.Hostname() == "localhost" || u.Hostname() == "127.0.0.1"
	if u.Scheme != "https" && !(u.Scheme == "http" && local) {
		return "", bad
	}
	return u.Scheme + "://" + u.Host, nil
}

func or(v, fallback string) string {
	if v == "" {
		return fallback
	}
	return v
}
