package config

var (
	// MCP OAuth is opt-in. When enabled, the REST process embeds an OAuth 2.1
	// authorization server for the MCP endpoint while keeping Basic Auth as a
	// backward-compatible MCP authentication method.
	McpOAuthEnabled     = false
	McpOAuthIssuerURL   = ""
	McpOAuthResourceURL = ""
	// Blank preserves an existing storages/oauth.db and otherwise follows DB_URI for PostgreSQL.
	McpOAuthDBURI = ""
	// McpOAuthEdgeIdentity trusts an upstream authentication proxy as the
	// OAuth consent identity, so the browser authorization form needs no
	// shared credential. Supported value: "cloudflare-access". The proxy must
	// be the only route to the issuer.
	McpOAuthEdgeIdentity   = ""
	McpOAuthEdgeTeamDomain = ""
	McpOAuthEdgeAudience   []string
)
