package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/go-chi/cors"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.uber.org/zap"

	"github.com/n6k-io/n6kd/engine"
	"github.com/n6k-io/n6kd/internal/sqlquote"
)

const shutdownGrace = 10 * time.Second

type Config struct {
	Addr           string
	AllowedOrigins []string
	// MCP, when set, builds the server for each websocket that offers `mcp`, from
	// its verified claims, and serves it on the websocket's text frames.
	MCP   func(claims map[string]any) *mcp.Server
	Serve ServeOptions
	// ProtectedResource, when set, is served at ProtectedResourcePath.
	ProtectedResource *ProtectedResource
	// Ready, when set, is called with the dialable host:port once Run is listening.
	Ready func(authority string)
	// Auth is served at AuthPath and shapes the connect instructions logged at startup.
	Auth AuthMode
}

type AuthMode int

const (
	AuthNone AuthMode = iota
	AuthAPIKey
	AuthOIDC
)

func (m AuthMode) String() string {
	switch m {
	case AuthAPIKey:
		return "api_key"
	case AuthOIDC:
		return "oidc"
	}
	return "none"
}

const ProtectedResourcePath = "/.well-known/oauth-protected-resource"

// AuthPath names the token a client must present. RFC 9728 leaves a missing
// ProtectedResourcePath undefined, so clients cannot infer "no auth" from it.
const AuthPath = "/.well-known/n6k-auth"

// ProtectedResource is RFC 9728 metadata. client_id is not part of the RFC: it
// names the client n6kd auth login signs in with.
type ProtectedResource struct {
	Resource             string   `json:"resource"`
	AuthorizationServers []string `json:"authorization_servers"`
	ClientID             string   `json:"client_id"`
}

// ServeOptions apply per connection. Zero leaves a setting at the extension's
// default, and MaxConnections at no cap.
type ServeOptions struct {
	MaxConnections         int
	ParallelRequests       int
	IdleStreamTimeout      time.Duration
	IdleTransactionTimeout time.Duration
}

func (o ServeOptions) Validate() error {
	switch {
	case o.MaxConnections < 0:
		return fmt.Errorf("--max-connections must not be negative, got %d", o.MaxConnections)
	case o.ParallelRequests < 0:
		return fmt.Errorf("--parallel-requests-per-connection must not be negative, got %d", o.ParallelRequests)
	case o.IdleStreamTimeout != 0 && o.IdleStreamTimeout < time.Millisecond:
		return fmt.Errorf("--idle-stream-timeout must be 0 or at least 1ms, got %v", o.IdleStreamTimeout)
	case o.IdleTransactionTimeout != 0 && o.IdleTransactionTimeout < time.Millisecond:
		return fmt.Errorf("--idle-transaction-timeout must be 0 or at least 1ms, got %v", o.IdleTransactionTimeout)
	}
	return nil
}

// params are the serving CALL's named parameters, each with a leading comma.
func (o ServeOptions) params() string {
	var b strings.Builder
	if o.ParallelRequests > 0 {
		fmt.Fprintf(&b, ", workers => %d", o.ParallelRequests)
	}
	if o.IdleStreamTimeout > 0 {
		fmt.Fprintf(&b, ", idle_stream_timeout_ms => %d", o.IdleStreamTimeout.Milliseconds())
	}
	if o.IdleTransactionTimeout > 0 {
		fmt.Fprintf(&b, ", idle_txn_timeout_ms => %d", o.IdleTransactionTimeout.Milliseconds())
	}
	return b.String()
}

// full reports whether active connections, counting the one just arrived, are past the cap.
func (o ServeOptions) full(active int64) bool {
	return o.MaxConnections > 0 && active > int64(o.MaxConnections)
}

func Run(ctx context.Context, cfg Config, eng *engine.Engine, log *zap.SugaredLogger) error {
	// Shutdown stops tracking a connection once it is hijacked, so the WebSocket
	// handlers are waited for here.
	var handlers sync.WaitGroup
	router := newRouter(cfg, eng, log)
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			handlers.Add(1)
			defer handlers.Done()
			router.ServeHTTP(w, r)
		}),
		ReadHeaderTimeout: 10 * time.Second,
	}

	// Bound here rather than inside ListenAndServe so a port already in use is
	// reported as such, and so the line below is only logged once it is true.
	listener, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		return err
	}
	authority := dialableAuthority(listener.Addr())
	log.Infof("listening on %s", listener.Addr())
	log.Info(readyMessage(cfg, authority, eng.Catalogs()))
	log.Debugf("health check at http://%s/healthz", authority)
	if cfg.Ready != nil {
		cfg.Ready(authority)
	}

	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(listener) }()

	select {
	case err := <-errc:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
	}

	log.Infof("shutting down, giving clients up to %v to finish", shutdownGrace)
	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownGrace)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Errorf("shutdown gave up after %v with clients still connected: %v", shutdownGrace, err)
		return err
	}
	closeSessions(shutdownCtx, eng, log)
	waited := make(chan struct{})
	go func() { handlers.Wait(); close(waited) }()
	select {
	case <-waited:
	case <-shutdownCtx.Done():
		log.Errorf("shutdown gave up after %v with WebSocket clients still connected", shutdownGrace)
		return shutdownCtx.Err()
	}
	log.Info("stopped")
	return nil
}

func readyMessage(cfg Config, authority string, catalogs []string) string {
	var b strings.Builder
	b.WriteString("ready\n")
	step := func(header string, lines ...string) {
		b.WriteString("\n  " + header + "\n\n")
		for _, line := range lines {
			b.WriteString("    " + line + "\n")
		}
	}
	scope := sqlquote.String("n6k://" + authority)
	switch {
	case cfg.Auth == AuthAPIKey:
		step("create the secret:", fmt.Sprintf("CREATE SECRET (TYPE n6k, TOKEN '<api-key>', SCOPE %s);", scope))
	case cfg.Auth == AuthOIDC && cfg.ProtectedResource != nil:
		step("sign in once:", "n6kd auth login "+authority)
	case cfg.Auth == AuthOIDC:
		step("create the secret:", fmt.Sprintf("CREATE SECRET (TYPE n6k, TOKEN '<jwt>', SCOPE %s);", scope))
	}
	header := "attach with:"
	if cfg.Auth != AuthNone {
		header = "then attach with:"
	}
	attach := make([]string, len(catalogs))
	for i, catalog := range catalogs {
		attach[i] = attachStatement(authority, catalog) + ";"
	}
	step(header, attach...)
	return b.String()
}

// attachStatement is what a client actually runs. CATALOG picks the served
// catalog; without it the server falls back to the alias. A name every DuckDB
// already has, such as "memory" which direct mode serves, cannot be the alias.
func attachStatement(authority, catalog string) string {
	alias := catalog
	if reservedNames[strings.ToLower(catalog)] {
		alias = "remote"
	}
	return fmt.Sprintf("ATTACH 'n6k://%s' AS %s (TYPE n6k, CATALOG %s)", authority, sqlquote.Ident(alias), sqlquote.String(catalog))
}

var reservedNames = map[string]bool{"memory": true, "system": true, "temp": true}

// dialableAuthority turns the bound address into one a client can dial. Listening
// on every interface prints as ":8080" or "[::]:8080", neither of which can be
// pasted into an ATTACH.
func dialableAuthority(addr net.Addr) string {
	host, port, err := net.SplitHostPort(addr.String())
	if err != nil {
		return addr.String()
	}
	if ip := net.ParseIP(host); host == "" || (ip != nil && ip.IsUnspecified()) {
		host = "localhost"
	}
	return net.JoinHostPort(host, port)
}

func newRouter(cfg Config, eng *engine.Engine, log *zap.SugaredLogger) http.Handler {
	origins := cfg.AllowedOrigins
	if len(origins) == 0 {
		origins = []string{"*"}
	}
	checkOrigin := newOriginCheck(origins)

	r := chi.NewRouter()
	r.Use(middleware.RequestID)
	r.Use(requestLogger(log))
	r.Use(middleware.Recoverer)
	r.Use(cors.Handler(cors.Options{
		AllowedOrigins:   origins,
		AllowedMethods:   []string{"GET", "OPTIONS"},
		AllowedHeaders:   []string{"Authorization", "Content-Type"},
		AllowCredentials: !slices.Contains(origins, "*"),
		MaxAge:           300,
	}))

	r.Get("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte("ok\n"))
	})

	r.Get(AuthPath, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]string{"mode": cfg.Auth.String()}); err != nil {
			log.Errorf("write %s: %v", AuthPath, err)
		}
	})

	if cfg.ProtectedResource != nil {
		r.Get(ProtectedResourcePath, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(cfg.ProtectedResource); err != nil {
				log.Errorf("write %s: %v", ProtectedResourcePath, err)
			}
		})
	}

	r.Get("/ws", func(w http.ResponseWriter, r *http.Request) {
		serveWS(w, r, checkOrigin, eng, cfg.MCP, cfg.Serve, log)
	})

	return r
}

func requestLogger(log *zap.SugaredLogger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			started := time.Now()
			ww := middleware.NewWrapResponseWriter(w, r.ProtoMajor)
			next.ServeHTTP(ww, r)

			line := func(template string, args ...any) { log.Infof(template, args...) }
			if r.URL.Path == "/healthz" || r.URL.Path == "/ws" {
				line = func(template string, args ...any) { log.Debugf(template, args...) }
			}
			line("%s %s from %s → %d in %v",
				r.Method, r.URL.Path, r.RemoteAddr, ww.Status(),
				time.Since(started).Round(time.Millisecond))
		})
	}
}
