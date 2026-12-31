package oauth

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// HTTPPrincipal is the caller verified on a net/http MCP request.
type HTTPPrincipal struct {
	// Key binds sessions and event subscriptions to the caller. It is never a credential.
	Key string
	// Subject is the account name.
	Subject string
	// Grant limits an OAuth caller. Nil means Basic Auth, which has full access.
	Grant *Grant
	// Access adds the caller's device key policy. This package cannot import it.
	Access func(context.Context) context.Context
}

// Context stores the caller where MCPSubject and MCPGrant read it.
func (p HTTPPrincipal) Context(ctx context.Context) context.Context {
	ctx = context.WithValue(ctx, mcpSubjectKey{}, p.Subject)
	if p.Grant != nil {
		ctx = context.WithValue(ctx, mcpGrantKey{}, *p.Grant)
	}
	if p.Access != nil {
		ctx = p.Access(ctx)
	}
	return ctx
}

// AuthenticateHTTP reuses the existing OAuth store's expiry, audience and token
// checks. The returned principal carries the grant that limits an OAuth token.
func (s *Server) AuthenticateHTTP(ctx context.Context, header string, basic CredentialValidator) (HTTPPrincipal, error) {
	scheme, credentials := splitAuthorization(header)
	switch strings.ToLower(scheme) {
	case "bearer":
		p, err := s.store.validateAccessToken(ctx, credentials, s.resource.String(), s.now())
		if err != nil {
			return HTTPPrincipal{}, errors.New("invalid OAuth access token")
		}
		grant := ParseScope(p.Scope)
		return HTTPPrincipal{
			Key:     fmt.Sprintf("oauth:%d:%s:%s", len(p.ClientID), p.ClientID, p.Subject),
			Subject: p.Subject,
			Grant:   &grant,
		}, nil
	case "basic":
		username, password, ok := decodeBasicCredentials(credentials)
		if !ok || basic == nil || !basic(username, password) {
			return HTTPPrincipal{}, errors.New("invalid Basic credentials")
		}
		return HTTPPrincipal{Key: "basic:" + username, Subject: username}, nil
	default:
		return HTTPPrincipal{}, errors.New("authentication required")
	}
}
func (s *Server) HTTPChallenge() string {
	return fmt.Sprintf(`Bearer resource_metadata="%s", scope="%s"`, s.protectedResourceMetadataURL(), strings.Join(SupportedScopes, " "))
}
