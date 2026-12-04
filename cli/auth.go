package cli

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"regexp"

	"github.com/spf13/cobra"
	"go.uber.org/zap"

	"github.com/n6k-io/n6kd/auth"
	"github.com/n6k-io/n6kd/engine"
	"github.com/n6k-io/n6kd/internal/sqlquote"
	"github.com/n6k-io/n6kd/server"
)

type authFlags struct {
	apiKey, issuerURL, audience, clientID string
}

func (f authFlags) mode() server.AuthMode {
	switch {
	case f.apiKey != "":
		return server.AuthAPIKey
	case f.issuerURL != "":
		return server.AuthOIDC
	}
	return server.AuthNone
}

func (f authFlags) protectedResource() *server.ProtectedResource {
	if f.clientID == "" {
		return nil
	}
	return &server.ProtectedResource{
		Resource:             f.audience,
		AuthorizationServers: []string{f.issuerURL},
		ClientID:             f.clientID,
	}
}

func (f authFlags) verifier(ctx context.Context, log *zap.SugaredLogger) (engine.TokenVerifier, error) {
	if f.clientID != "" && f.issuerURL == "" {
		return nil, fmt.Errorf("--oidc-client-id needs --oidc-issuer-url and --oidc-audience")
	}
	if f.issuerURL == "" && f.audience == "" {
		if f.apiKey == "" {
			log.Warnf("no --api-key or --oidc-issuer-url given: any client that can reach the port is served")
		} else {
			log.Infof("clients must present the --api-key token")
		}
		return nil, nil
	}
	if f.apiKey != "" {
		return nil, fmt.Errorf("--api-key and --oidc-issuer-url cannot be used together")
	}
	if f.issuerURL == "" || f.audience == "" {
		return nil, fmt.Errorf("--oidc-issuer-url and --oidc-audience must be given together")
	}
	verifier, err := auth.NewOIDC(ctx, f.issuerURL, f.audience)
	if err != nil {
		return nil, err
	}
	log.Infof("clients must present a JWT from %s for audience %q", f.issuerURL, f.audience)
	return verifier, nil
}

func newAuthCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "auth",
		Short: "Manage the credentials n6kd mcp connects with",
		Args:  cobra.NoArgs,
	}
	cmd.AddCommand(newLoginCmd(), newLogoutCmd())
	return cmd
}

func newLogoutCmd() *cobra.Command {
	var all, debugLogs, jsonLogs bool

	cmd := &cobra.Command{
		Use:   "logout (SERVER | --all)",
		Short: "Drop the persistent secrets n6kd auth login stored",
		Long: "With SERVER (host[:port] or a URL), drops the n6k_refresh and n6k secrets that\n" +
			"n6kd auth login stored for the server's host:port.\n" +
			"With --all, drops every such secret. Logins made with --issuer are not dropped.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, targets []string) error {
			cmd.SilenceUsage = true
			if (len(targets) == 1) == all {
				return errors.New("exactly one of SERVER or --all is required")
			}

			log, err := installLogger(debugLogs, jsonLogs)
			if err != nil {
				return err
			}
			defer func() { _ = log.Sync() }()

			db, err := engine.OpenClient(cmd.Context(), log)
			if err != nil {
				return err
			}
			defer func() { _ = db.Close() }()

			if all {
				return logoutAll(cmd, db)
			}
			return logoutServer(cmd, db, targets[0])
		},
	}

	cmd.Flags().BoolVar(&all, "all", false, "drop the secrets for every server")
	cmd.Flags().BoolVar(&debugLogs, "debug", os.Getenv("N6KD_DEBUG") != "", "log extension detail")
	cmd.Flags().BoolVar(&jsonLogs, "json-logging", os.Getenv("N6KD_JSON_LOGGING") != "",
		"log JSON lines with Cloud Logging severity fields, for log collectors")
	return cmd
}

func newLoginCmd() *cobra.Command {
	var issuer, clientID, resource, server, apiKey string
	var debugLogs, jsonLogs bool

	cmd := &cobra.Command{
		Use:   "login (SERVER | --issuer URL [--client-id ID] [--resource AUD] | --server URL --api-key KEY)",
		Short: "Store the persistent secret n6k clients connect with",
		Long: "With SERVER (host[:port] or a URL), asks that server which issuer it trusts, runs the\n" +
			"device login there, and stores the refresh token as a persistent n6k_refresh secret\n" +
			"scoped to the server's host:port. A later ATTACH or n6kd mcp mints its token from it.\n" +
			"With --issuer, runs n6k_login, the n6k_client device login, which stores a persistent\n" +
			"n6k_refresh secret; n6kd mcp mints its connect token from that secret for every server.\n" +
			"With --server and --api-key, stores that key as a persistent n6k secret scoped to the\n" +
			"server's host:port, which n6kd mcp presents to that server as is.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, targets []string) error {
			cmd.SilenceUsage = true
			switch {
			case len(targets) == 1 && (issuer != "" || server != "" || apiKey != ""):
				return errors.New("SERVER cannot be used with --issuer, --server or --api-key")
			case issuer != "" && (server != "" || apiKey != ""):
				return errors.New("--issuer cannot be used with --server or --api-key")
			case issuer == "" && (server == "") != (apiKey == ""):
				return errors.New("--server and --api-key must be given together")
			case len(targets) == 0 && issuer == "" && server == "":
				return errors.New("SERVER, --issuer, or --server with --api-key, is required")
			}

			log, err := installLogger(debugLogs, jsonLogs)
			if err != nil {
				return err
			}
			defer func() { _ = log.Sync() }()

			db, err := engine.OpenClient(cmd.Context(), log)
			if err != nil {
				return err
			}
			defer func() { _ = db.Close() }()

			if len(targets) == 1 {
				return loginToServer(cmd, db, targets[0])
			}
			if server != "" {
				return storeAPIKey(cmd, db, server, apiKey)
			}

			query := "SELECT status, detail FROM n6k_login(?"
			args := []any{issuer}
			if clientID != "" {
				query += ", client_id => ?"
				args = append(args, clientID)
			}
			if resource != "" {
				query += ", resource => ?"
				args = append(args, resource)
			}
			var status, detail string
			if err := db.QueryRowContext(cmd.Context(), query+")", args...).Scan(&status, &detail); err != nil {
				return err
			}
			_, err = fmt.Fprintf(cmd.ErrOrStderr(), "%s: %s\n", status, detail)
			return err
		},
	}

	cmd.Flags().StringVar(&issuer, "issuer", os.Getenv("N6KD_AUTH_ISSUER"), "authorization server base URL")
	cmd.Flags().StringVar(&clientID, "client-id", os.Getenv("N6KD_AUTH_CLIENT_ID"), "client ID (n6k_login default when unset)")
	cmd.Flags().StringVar(&resource, "resource", os.Getenv("N6KD_AUTH_RESOURCE"),
		"audience of the minted token; the server's --oidc-audience")
	cmd.Flags().StringVar(&server, "server", "", "n6k server WebSocket endpoint the --api-key is for, as ws://host:port/ws")
	cmd.Flags().StringVar(&apiKey, "api-key", "", "the server's --api-key")
	cmd.Flags().BoolVar(&debugLogs, "debug", os.Getenv("N6KD_DEBUG") != "", "log extension detail")
	cmd.Flags().BoolVar(&jsonLogs, "json-logging", os.Getenv("N6KD_JSON_LOGGING") != "",
		"log JSON lines with Cloud Logging severity fields, for log collectors")
	return cmd
}

func storeAPIKey(cmd *cobra.Command, db *sql.DB, server, apiKey string) error {
	scope, err := serverScope(server)
	if err != nil {
		return err
	}
	name := "n6kd_" + unsafeSecretChars.ReplaceAllString(scope, "_")
	stmt := fmt.Sprintf("CREATE OR REPLACE PERSISTENT SECRET %s (TYPE n6k, TOKEN %s, SCOPE %s)",
		sqlquote.Ident(name), sqlquote.String(apiKey), sqlquote.String(scope))
	if _, err := db.ExecContext(cmd.Context(), stmt); err != nil {
		return fmt.Errorf("store the key for %s: %w", scope, err)
	}
	_, err = fmt.Fprintf(cmd.ErrOrStderr(), "stored: persistent n6k secret %s for %s\n", name, scope)
	return err
}

var unsafeSecretChars = regexp.MustCompile(`[^A-Za-z0-9_]`)
