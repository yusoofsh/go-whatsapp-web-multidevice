package oauth

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	edgeTestTeamDomain = "example.cloudflareaccess.com"
	edgeTestIssuer     = "https://example.cloudflareaccess.com"
	edgeTestAudience   = "edge-aud-1"
)

type edgeTestFixture struct {
	srv  *Server
	app  *fiber.App
	key  *rsa.PrivateKey
	kid  string
	sign func(claims map[string]any) string
}

func newEdgeTestFixture(t *testing.T) *edgeTestFixture {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	kid := "edge-test-kid"

	jwks := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/cdn-cgi/access/certs" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []any{map[string]any{
			"kty": "RSA",
			"kid": kid,
			"alg": "RS256",
			"use": "sig",
			"n":   base64.RawURLEncoding.EncodeToString(key.PublicKey.N.Bytes()),
			"e":   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.PublicKey.E)).Bytes()),
		}}})
	}))
	t.Cleanup(jwks.Close)

	dbPath := filepath.Join(t.TempDir(), "oauth.db")
	srv, err := New(Config{
		IssuerURL:   testIssuer,
		ResourceURL: testResource,
		StorageURI:  "file:" + filepath.ToSlash(dbPath),
		EdgeIdentity: &EdgeIdentityConfig{
			Provider:   edgeIdentityCloudflare,
			TeamDomain: edgeTestTeamDomain,
			Audience:   []string{edgeTestAudience},
		},
	}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, srv.Close()) })
	require.NotNil(t, srv.edgeIdentity)
	srv.edgeIdentity.certsURL = jwks.URL + "/cdn-cgi/access/certs"

	app := fiber.New()
	srv.RegisterPublic(app)

	fixture := &edgeTestFixture{srv: srv, app: app, key: key, kid: kid}
	fixture.sign = func(claims map[string]any) string {
		t.Helper()
		return signTestJWT(t, key, kid, claims)
	}
	return fixture
}

func edgeClaims(overrides map[string]any) map[string]any {
	claims := map[string]any{
		"iss":   edgeTestIssuer,
		"aud":   []any{edgeTestAudience},
		"email": "me@example.com",
		"exp":   float64(time.Now().Add(time.Hour).Unix()),
		"nbf":   float64(time.Now().Add(-time.Minute).Unix()),
	}
	for k, v := range overrides {
		claims[k] = v
	}
	return claims
}

func signTestJWT(t *testing.T, key *rsa.PrivateKey, kid string, claims map[string]any) string {
	t.Helper()
	header, err := json.Marshal(map[string]any{"alg": "RS256", "typ": "JWT", "kid": kid})
	require.NoError(t, err)
	payload, err := json.Marshal(claims)
	require.NoError(t, err)
	signingInput := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(payload)
	digest := sha256.Sum256([]byte(signingInput))
	signature, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	require.NoError(t, err)
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(signature)
}

func TestEdgeIdentityVerifierAcceptsValidAssertion(t *testing.T) {
	fixture := newEdgeTestFixture(t)

	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set(edgeAssertionHeader, fixture.sign(edgeClaims(nil)))

	subject, ok := edgeSubjectOf(t, fixture.srv.edgeIdentity, req)
	assert.True(t, ok)
	assert.Equal(t, "me@example.com", subject)
}

func TestEdgeIdentityVerifierRejectsUntrustedAssertions(t *testing.T) {
	fixture := newEdgeTestFixture(t)

	cases := map[string]map[string]any{
		"wrong audience":  {"aud": []any{"other-aud"}},
		"wrong issuer":    {"iss": "https://attacker.cloudflareaccess.com"},
		"expired":         {"exp": float64(time.Now().Add(-time.Hour).Unix())},
		"not yet valid":   {"nbf": float64(time.Now().Add(time.Hour).Unix())},
		"missing subject": {"email": "", "sub": ""},
	}
	for name, overrides := range cases {
		t.Run(name, func(t *testing.T) {
			req := httptest.NewRequest("GET", "/", nil)
			req.Header.Set(edgeAssertionHeader, fixture.sign(edgeClaims(overrides)))
			_, ok := edgeSubjectOf(t, fixture.srv.edgeIdentity, req)
			assert.False(t, ok)
		})
	}

	t.Run("tampered signature", func(t *testing.T) {
		token := fixture.sign(edgeClaims(nil))
		other, err := rsa.GenerateKey(rand.Reader, 2048)
		require.NoError(t, err)
		forged := signTestJWT(t, other, fixture.kid, edgeClaims(nil))
		for _, candidate := range []string{forged, token[:len(token)-2] + "AA"} {
			req := httptest.NewRequest("GET", "/", nil)
			req.Header.Set(edgeAssertionHeader, candidate)
			_, ok := edgeSubjectOf(t, fixture.srv.edgeIdentity, req)
			assert.False(t, ok)
		}
	})

	t.Run("missing assertion", func(t *testing.T) {
		_, ok := edgeSubjectOf(t, fixture.srv.edgeIdentity, httptest.NewRequest("GET", "/", nil))
		assert.False(t, ok)
	})
}

func TestEdgeIdentityVerifierAcceptsServiceTokenSubject(t *testing.T) {
	fixture := newEdgeTestFixture(t)

	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set(edgeAssertionHeader, fixture.sign(edgeClaims(map[string]any{
		"type":        "app",
		"email":       "",
		"sub":         "",
		"common_name": "abc.access",
	})))

	subject, ok := edgeSubjectOf(t, fixture.srv.edgeIdentity, req)
	assert.True(t, ok)
	assert.Equal(t, "abc.access", subject)
}

func TestEdgeIdentityAuthorizesWithoutCredential(t *testing.T) {
	fixture := newEdgeTestFixture(t)
	clientID := registerTestClient(t, fixture.app)

	verifier := "c" + strings.Repeat("a", 42)
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	query := url.Values{
		"response_type":         {"code"},
		"client_id":             {clientID},
		"redirect_uri":          {testRedirect},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"resource":              {testResource},
		"scope":                 {"mcp"},
		"state":                 {"edge-state"},
	}

	req := httptest.NewRequest("GET", "/oauth/authorize?"+query.Encode(), nil)
	req.Header.Set(edgeAssertionHeader, fixture.sign(edgeClaims(nil)))
	resp, err := fixture.app.Test(req)
	require.NoError(t, err)
	require.Equal(t, fiber.StatusOK, resp.StatusCode, "the edge identity must still pick permissions")
	require.Empty(t, resp.Header.Get("Location"))
	page, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	match := regexp.MustCompile(`name="consent_token" value="([^"]+)"`).FindSubmatch(page)
	require.Len(t, match, 2)

	form := url.Values{"consent_token": {string(match[1])}, "grant_scope": {ScopeRead}, "all_devices": {"1"}}
	for key, values := range query {
		form[key] = values
	}
	resp = postForm(t, fixture.app, "/oauth/authorize", form)
	require.Contains(t, []int{fiber.StatusFound, fiber.StatusSeeOther}, resp.StatusCode)

	callback, err := url.Parse(resp.Header.Get("Location"))
	require.NoError(t, err)
	code := callback.Query().Get("code")
	require.NotEmpty(t, code)
	assert.Equal(t, "edge-state", callback.Query().Get("state"))

	tokens := exchangeTestCode(t, fixture.app, clientID, code, verifier, testResource)
	require.NotEmpty(t, tokens.AccessToken)
	assert.Equal(t, ScopeRead, tokens.Scope)

	principal, err := fixture.srv.AuthenticateHTTP(t.Context(), "Bearer "+tokens.AccessToken, nil)
	require.NoError(t, err)
	require.NotNil(t, principal.Grant, "a bearer token must never look like full access")
	assert.Equal(t, []string{ScopeRead}, principal.Grant.Scopes)
	grant, limited := MCPGrant(principal.Context(t.Context()))
	assert.True(t, limited)
	assert.False(t, grant.Allows(ScopeSend))
}

func TestEdgeIdentityWithoutAssertionReturnsUnauthorized(t *testing.T) {
	fixture := newEdgeTestFixture(t)
	clientID := registerTestClient(t, fixture.app)

	verifier := "d" + strings.Repeat("a", 42)
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	query := url.Values{
		"response_type":         {"code"},
		"client_id":             {clientID},
		"redirect_uri":          {testRedirect},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"resource":              {testResource},
		"scope":                 {"mcp"},
		"state":                 {"edge-state"},
	}

	resp, err := fixture.app.Test(httptest.NewRequest("GET", "/oauth/authorize?"+query.Encode(), nil))
	require.NoError(t, err)
	assert.Equal(t, fiber.StatusUnauthorized, resp.StatusCode)

	form := query
	form.Set("username", "user")
	form.Set("password", "secret")
	resp = postForm(t, fixture.app, "/oauth/authorize", form)
	assert.Equal(t, fiber.StatusUnauthorized, resp.StatusCode)
}

func TestNewEdgeIdentityVerifierValidatesConfiguration(t *testing.T) {
	_, err := newEdgeIdentityVerifier(EdgeIdentityConfig{Provider: "okta"})
	assert.Error(t, err)
	_, err = newEdgeIdentityVerifier(EdgeIdentityConfig{Provider: edgeIdentityCloudflare, TeamDomain: "example.cloudflareaccess.com"})
	assert.Error(t, err)
	_, err = newEdgeIdentityVerifier(EdgeIdentityConfig{Provider: edgeIdentityCloudflare, Audience: []string{"a"}})
	assert.Error(t, err)
	verifier, err := newEdgeIdentityVerifier(EdgeIdentityConfig{Provider: edgeIdentityCloudflare, TeamDomain: "example.cloudflareaccess.com", Audience: []string{"a"}})
	require.NoError(t, err)
	assert.Equal(t, "https://example.cloudflareaccess.com/cdn-cgi/access/certs", verifier.certsURL)
}

// edgeSubjectOf evaluates the verifier inside a live Fiber handler, because a
// captured context is not safe to read after the request completes.
func edgeSubjectOf(t *testing.T, verifier *edgeIdentityVerifier, req *http.Request) (string, bool) {
	t.Helper()
	app := fiber.New()
	var (
		subject string
		ok      bool
	)
	app.Get("/", func(c fiber.Ctx) error {
		subject, ok = verifier.subject(c)
		return nil
	})
	resp, err := app.Test(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	return subject, ok
}
