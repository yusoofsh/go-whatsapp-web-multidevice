package cmd

import (
	"crypto/subtle"
	"errors"
	"fmt"
	"strings"

	"github.com/aldinokemal/go-whatsapp-web-multidevice/config"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/infrastructure/whatsapp"
	uimcp "github.com/aldinokemal/go-whatsapp-web-multidevice/ui/mcp"
	mcpoauth "github.com/aldinokemal/go-whatsapp-web-multidevice/ui/mcp/oauth"
	"github.com/gofiber/fiber/v3"
	"github.com/spf13/viper"
)

func init() {
	rootCmd.PersistentFlags().BoolVar(
		&config.McpOAuthEnabled,
		"mcp-oauth-enabled",
		config.McpOAuthEnabled,
		"enable OAuth 2.1 for the MCP endpoint",
	)
	rootCmd.PersistentFlags().StringVar(
		&config.McpOAuthIssuerURL,
		"mcp-oauth-issuer-url",
		config.McpOAuthIssuerURL,
		"public HTTPS OAuth issuer URL, e.g. https://gowa.example.com",
	)
	rootCmd.PersistentFlags().StringVar(
		&config.McpOAuthResourceURL,
		"mcp-oauth-resource-url",
		config.McpOAuthResourceURL,
		"canonical public MCP resource URL; defaults to issuer origin + APP_BASE_PATH + /mcp",
	)
	rootCmd.PersistentFlags().StringVar(
		&config.McpOAuthDBURI,
		"mcp-oauth-db-uri",
		config.McpOAuthDBURI,
		"SQLite URI for OAuth clients, authorization codes, and tokens",
	)
	rootCmd.PersistentFlags().StringVar(
		&config.McpOAuthEdgeIdentity,
		"mcp-oauth-edge-identity",
		config.McpOAuthEdgeIdentity,
		"trust an upstream authentication proxy as the OAuth consent identity (cloudflare-access)",
	)
	rootCmd.PersistentFlags().StringVar(
		&config.McpOAuthEdgeTeamDomain,
		"mcp-oauth-edge-team-domain",
		config.McpOAuthEdgeTeamDomain,
		"edge identity provider team domain, e.g. example.cloudflareaccess.com",
	)
	rootCmd.PersistentFlags().StringSliceVar(
		&config.McpOAuthEdgeAudience,
		"mcp-oauth-edge-audience",
		config.McpOAuthEdgeAudience,
		"accepted edge identity assertion audiences (Cloudflare Access application AUD)",
	)
}

// loadMcpOAuthEnvConfig runs from restServer after Cobra has parsed flags. It
// mirrors root.go's Viper binding while preserving the project's flag > env >
// .env priority for the OAuth settings added in this feature.
func loadMcpOAuthEnvConfig() {
	flags := rootCmd.PersistentFlags()
	if flag := flags.Lookup("mcp-oauth-enabled"); flag == nil || !flag.Changed {
		if viper.IsSet("mcp_oauth_enabled") {
			config.McpOAuthEnabled = viper.GetBool("mcp_oauth_enabled")
		}
	}
	if flag := flags.Lookup("mcp-oauth-issuer-url"); flag == nil || !flag.Changed {
		if value := strings.TrimSpace(viper.GetString("mcp_oauth_issuer_url")); value != "" {
			config.McpOAuthIssuerURL = value
		}
	}
	if flag := flags.Lookup("mcp-oauth-resource-url"); flag == nil || !flag.Changed {
		if value := strings.TrimSpace(viper.GetString("mcp_oauth_resource_url")); value != "" {
			config.McpOAuthResourceURL = value
		}
	}
	if flag := flags.Lookup("mcp-oauth-db-uri"); flag == nil || !flag.Changed {
		if value := strings.TrimSpace(viper.GetString("mcp_oauth_db_uri")); value != "" {
			config.McpOAuthDBURI = value
		}
	}
	if flag := flags.Lookup("mcp-oauth-edge-identity"); flag == nil || !flag.Changed {
		if value := strings.TrimSpace(viper.GetString("mcp_oauth_edge_identity")); value != "" {
			config.McpOAuthEdgeIdentity = value
		}
	}
	if flag := flags.Lookup("mcp-oauth-edge-team-domain"); flag == nil || !flag.Changed {
		if value := strings.TrimSpace(viper.GetString("mcp_oauth_edge_team_domain")); value != "" {
			config.McpOAuthEdgeTeamDomain = value
		}
	}
	if flag := flags.Lookup("mcp-oauth-edge-audience"); flag == nil || !flag.Changed {
		if value := strings.TrimSpace(viper.GetString("mcp_oauth_edge_audience")); value != "" {
			config.McpOAuthEdgeAudience = splitCommaTrimmed(value)
		}
	}
}

// mcpOAuthEdgeIdentityConfig builds the edge identity configuration, or nil
// when the deployment authenticates with credentials only.
func mcpOAuthEdgeIdentityConfig() (*mcpoauth.EdgeIdentityConfig, error) {
	if strings.TrimSpace(config.McpOAuthEdgeIdentity) == "" {
		return nil, nil
	}
	audience := make([]string, 0, len(config.McpOAuthEdgeAudience))
	for _, value := range config.McpOAuthEdgeAudience {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			audience = append(audience, trimmed)
		}
	}
	if len(audience) == 0 {
		return nil, errors.New("MCP_OAUTH_EDGE_IDENTITY requires MCP_OAUTH_EDGE_AUDIENCE")
	}
	if strings.TrimSpace(config.McpOAuthEdgeTeamDomain) == "" {
		return nil, errors.New("MCP_OAUTH_EDGE_IDENTITY requires MCP_OAUTH_EDGE_TEAM_DOMAIN")
	}
	return &mcpoauth.EdgeIdentityConfig{
		Provider:   config.McpOAuthEdgeIdentity,
		TeamDomain: config.McpOAuthEdgeTeamDomain,
		Audience:   audience,
	}, nil
}

// registerMcpOAuth must run before the application's global Basic Auth
// middleware is installed so standards discovery, authorization, registration,
// and token endpoints remain reachable by OAuth clients.
func registerMcpOAuth(app *fiber.App, dm *whatsapp.DeviceManager) (*mcpoauth.Server, bool, error) {
	if !config.McpEnabled || !config.McpOAuthEnabled {
		return nil, false, nil
	}

	edgeIdentity, err := mcpOAuthEdgeIdentityConfig()
	if err != nil {
		return nil, false, err
	}

	var validateCredential mcpoauth.CredentialValidator
	if len(oauthConsentCredentials()) > 0 {
		validateCredential, err = mcpOAuthCredentialValidator(oauthConsentCredentials())
		if err != nil {
			return nil, false, err
		}
	}
	if validateCredential == nil && edgeIdentity == nil {
		return nil, false, errors.New("MCP OAuth requires APP_BASIC_AUTH, MCP_OAUTH_CONSENT_AUTH, or MCP_OAUTH_EDGE_IDENTITY")
	}

	resourceURL := strings.TrimSpace(config.McpOAuthResourceURL)
	if resourceURL == "" {
		resourceURL, err = mcpoauth.DefaultResourceURL(config.McpOAuthIssuerURL, config.AppBasePath)
		if err != nil {
			return nil, false, err
		}
	}

	oauthServer, err := mcpoauth.New(mcpoauth.Config{
		IssuerURL:    config.McpOAuthIssuerURL,
		ResourceURL:  resourceURL,
		StorageURI:   config.McpOAuthDBURI,
		EdgeIdentity: edgeIdentity,
	}, validateCredential)
	if err != nil {
		return nil, false, err
	}

	// Apply the same failed-credential budget to the OAuth authorization form
	// and the MCP Basic fallback. Bearer access is handled below and never
	// consumes this Basic-only budget. An edge-identity-only deployment has no
	// credential to verify, so the form limiter is not installed.
	basicLimiter := newBasicAuthFailureLimiter()
	authorizePath := strings.TrimRight(config.AppBasePath, "/") + "/oauth/authorize"
	if strings.HasPrefix(authorizePath, "//") {
		authorizePath = strings.TrimPrefix(authorizePath, "/")
	}
	if validateCredential != nil {
		app.Use(authorizePath, wrapOAuthAuthorizeBasicAuthLimiter(func(c fiber.Ctx) error {
			return c.Next()
		}, validateCredential, basicLimiter))
	}
	oauthServer.RegisterPublic(app)

	var mcpRouter fiber.Router = app
	if config.AppBasePath != "" {
		mcpRouter = app.Group(config.AppBasePath)
	}
	mcpAuth := oauthServer.MCPAuthMiddleware(validateCredential)
	if validateCredential != nil {
		mcpAuth = wrapMCPBasicAuthLimiter(mcpAuth, validateCredential, basicLimiter)
	}
	useMcpOAuthMiddleware(mcpRouter, mcpAuth)
	uimcp.Register(mcpRouter, dm, runtimeMcpDeps())

	return oauthServer, true, nil
}

// useMcpOAuthMiddleware limits the OAuth-or-Basic challenge to the MCP
// transport. Mounting it on an empty-prefix group also intercepts unrelated
// REST/UI routes registered later and replaces their normal Basic challenge.
func useMcpOAuthMiddleware(router fiber.Router, auth fiber.Handler) {
	router.Use("/mcp", auth)
}

// oauthConsentCredentials are the accounts accepted on the OAuth consent form.
// MCP_OAUTH_CONSENT_AUTH lets a deployment run without APP_BASIC_AUTH, for
// example when an edge proxy such as Cloudflare Access authenticates the web
// app, while still allowing new MCP OAuth clients to be authorized.
func oauthConsentCredentials() []string {
	if len(config.McpOAuthConsentAuth) > 0 {
		return config.McpOAuthConsentAuth
	}
	return config.AppBasicAuthCredential
}

func mcpOAuthCredentialValidator(credentials []string) (mcpoauth.CredentialValidator, error) {
	if len(credentials) == 0 {
		return nil, errors.New("MCP OAuth requires APP_BASIC_AUTH credentials")
	}
	accounts := make(map[string]string, len(credentials))
	for _, credential := range credentials {
		parts := strings.Split(credential, ":")
		if len(parts) != 2 || parts[0] == "" {
			return nil, fmt.Errorf("basic auth is not valid, use <user>:<secret>")
		}
		accounts[parts[0]] = parts[1]
	}
	return func(username, password string) bool {
		expected, ok := accounts[username]
		if !ok {
			return false
		}
		return subtle.ConstantTimeCompare([]byte(password), []byte(expected)) == 1
	}, nil
}
