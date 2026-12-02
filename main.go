// mailbox: the user's iCloud Mail as an MCP server for Claude. It can search, read, save drafts, move and flag; it
// can't send or permanently delete. Stateless: no database, no sessions. Claude's access is warden's
// (https://github.com/WaqasAliAbbasi/warden); each tool call opens its own IMAP connection. See README.md.
package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
)

// gitSHA is the commit the binary was built from (-ldflags "-X main.gitSHA=..."), reported by /health.
var gitSHA = "unknown"

// iconPNG is the connector's icon, served at /icon.png and named in serverInfo.icons. assets/icon.svg is its source.
//
//go:embed assets/icon-512.png
var iconPNG []byte

func main() {
	if len(os.Args) == 2 && os.Args[1] == pdfChildArg {
		pdfChild() // this process only reads one PDF (attachment.go, pdfText)
	}
	// JSON lines on stdout: the container's log, which holds the audit trail of tool calls (tools.go, auditLog).
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	cfg, err := loadConfig(os.Getenv)
	if err != nil {
		slog.Error("config", "err", err)
		os.Exit(1)
	}
	server := &http.Server{
		Addr:              ":" + cfg.port,
		Handler:           routes(cfg, newMailer(cfg), newWardenVerifier(cfg.wardenURL, cfg.resource)),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      2 * time.Minute,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    16 << 10,
	}
	go func() {
		stop := make(chan os.Signal, 1)
		signal.Notify(stop, syscall.SIGTERM, os.Interrupt)
		<-stop
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = server.Shutdown(ctx)
	}()
	slog.Info("listening", "port", cfg.port, "resource", cfg.resource)
	if err := server.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		slog.Error("serve", "err", err)
		os.Exit(1)
	}
}

func routes(cfg *config, m *mailer, v *wardenVerifier) http.Handler {
	mcpServer := newServer(m, cfg.publicURL+"/icon.png")
	mcpHandler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return mcpServer }, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	metadataURL := cfg.publicURL + "/.well-known/oauth-protected-resource/mcp"
	// No Scopes here: the SDK would name them in the 401's challenge, and Claude asks warden for exactly what the
	// challenge names, so a "mailbox:read" challenge would leave every connection read-only. Without one, Claude asks
	// for scopes_supported (both) and the owner sees both on warden's consent page. mailbox:read is required below.
	requireToken := auth.RequireBearerToken(func(ctx context.Context, token string, r *http.Request) (*auth.TokenInfo, error) {
		info, err := v.verify(ctx, token, r)
		if err == nil && !slices.Contains(info.Scopes, scopeRead) {
			return nil, auth.ErrInvalidToken
		}
		return info, err
	}, &auth.RequireBearerTokenOptions{ResourceMetadataURL: metadataURL})

	// RFC 9728: tells Claude that warden is where to get a token for /mcp.
	metadata := auth.ProtectedResourceMetadataHandler(&oauthex.ProtectedResourceMetadata{
		Resource:               cfg.resource,
		AuthorizationServers:   []string{cfg.wardenURL},
		ScopesSupported:        []string{scopeRead, scopeWrite},
		BearerMethodsSupported: []string{"header"},
		ResourceName:           "mailbox",
	})

	mux := http.NewServeMux()
	mux.Handle("/mcp", http.MaxBytesHandler(requireToken(mcpHandler), 1<<20))
	mux.Handle("GET /.well-known/oauth-protected-resource", metadata)
	mux.Handle("GET /.well-known/oauth-protected-resource/mcp", metadata)
	mux.HandleFunc("GET /icon.png", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		_, _ = w.Write(iconPNG)
	})
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "sha": gitSHA})
	})
	return securityHeaders(mux)
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Strict-Transport-Security", "max-age=31536000")
		h.Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}
