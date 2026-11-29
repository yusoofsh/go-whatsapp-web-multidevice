package oauth

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gofiber/fiber/v3"
)

// EdgeIdentityConfig trusts an upstream authentication proxy as the OAuth
// consent identity, so the deployment needs no credential on the browser
// authorization form. The proxy must be the only way to reach the issuer; the
// proxy's signed assertion header is verified against the keys it publishes.
type EdgeIdentityConfig struct {
	// Provider selects the assertion format. Only "cloudflare-access" is
	// supported today.
	Provider string
	// TeamDomain is the Cloudflare Access team domain, for example
	// "example.cloudflareaccess.com". The JWKS is fetched from
	// https://<TeamDomain>/cdn-cgi/access/certs.
	TeamDomain string
	// Audience lists the accepted Access application AUD values. At least one
	// is required, and the assertion must carry a matching aud.
	Audience []string
}

const (
	edgeIdentityCloudflare = "cloudflare-access"
	// edgeAssertionHeader is set by Cloudflare Access on requests it has
	// authenticated, and stripped from client requests at the edge.
	edgeAssertionHeader = "Cf-Access-Jwt-Assertion"
	edgeJWKSCacheTTL    = time.Hour
	edgeJWKSMinRefetch  = time.Minute
	edgeClockSkew       = 30 * time.Second
	edgeMaxTokenBytes   = 8 * 1024
)

// edgeIdentityVerifier validates a signed edge assertion and resolves the
// subject it vouches for. Keys are cached; a cache miss triggers a rate-limited
// refetch so key rotation is picked up without a fetch per request.
type edgeIdentityVerifier struct {
	teamDomain string
	issuer     string
	audience   []string
	certsURL   string
	client     *http.Client
	now        func() time.Time

	mu          sync.Mutex
	keys        map[string]*rsa.PublicKey
	fetchedAt   time.Time
	lastAttempt time.Time
}

func newEdgeIdentityVerifier(cfg EdgeIdentityConfig) (*edgeIdentityVerifier, error) {
	provider := strings.ToLower(strings.TrimSpace(cfg.Provider))
	if provider != edgeIdentityCloudflare {
		return nil, fmt.Errorf("unsupported MCP OAuth edge identity provider %q", cfg.Provider)
	}
	domain := strings.ToLower(strings.TrimSpace(cfg.TeamDomain))
	domain = strings.TrimPrefix(domain, "https://")
	domain = strings.TrimPrefix(domain, "http://")
	domain = strings.Trim(domain, "/")
	if domain == "" || strings.ContainsAny(domain, " /") {
		return nil, errors.New("MCP OAuth edge identity team domain is required")
	}
	audience := make([]string, 0, len(cfg.Audience))
	for _, raw := range cfg.Audience {
		if value := strings.TrimSpace(raw); value != "" {
			audience = append(audience, value)
		}
	}
	if len(audience) == 0 {
		return nil, errors.New("MCP OAuth edge identity audience is required")
	}
	return &edgeIdentityVerifier{
		teamDomain: domain,
		issuer:     "https://" + domain,
		audience:   audience,
		certsURL:   "https://" + domain + "/cdn-cgi/access/certs",
		client:     &http.Client{Timeout: 10 * time.Second},
		now:        func() time.Time { return time.Now().UTC() },
	}, nil
}

// subject reports the identity the edge vouched for, and whether the request
// carried a valid assertion. A false result leaves the normal credential path
// in charge.
func (v *edgeIdentityVerifier) subject(c fiber.Ctx) (string, bool) {
	if v == nil {
		return "", false
	}
	token := strings.TrimSpace(c.Get(edgeAssertionHeader))
	if token == "" || len(token) > edgeMaxTokenBytes {
		return "", false
	}
	header, claims, signingInput, signature, ok := splitCompactJWT(token)
	if !ok {
		return "", false
	}
	if alg, _ := header["alg"].(string); alg != "RS256" {
		return "", false
	}
	kid, _ := header["kid"].(string)
	key, ok := v.key(c.Context(), kid)
	if !ok {
		return "", false
	}
	if !rsaSignatureValid(key, signingInput, signature) {
		return "", false
	}
	return v.trustedSubject(claims)
}

func (v *edgeIdentityVerifier) trustedSubject(claims map[string]any) (string, bool) {
	if iss, _ := claims["iss"].(string); iss != v.issuer {
		return "", false
	}
	if !audienceMatches(claims["aud"], v.audience) {
		return "", false
	}
	now := v.now()
	exp, ok := numericDate(claims["exp"])
	if !ok || now.After(exp.Add(edgeClockSkew)) {
		return "", false
	}
	if nbf, ok := numericDate(claims["nbf"]); ok && now.Before(nbf.Add(-edgeClockSkew)) {
		return "", false
	}
	subject := strings.TrimSpace(stringClaim(claims, "email"))
	if subject == "" {
		subject = strings.TrimSpace(stringClaim(claims, "sub"))
	}
	if subject == "" {
		// Access service tokens carry neither email nor sub; the client id is
		// in common_name.
		subject = strings.TrimSpace(stringClaim(claims, "common_name"))
	}
	if subject == "" {
		return "", false
	}
	return subject, true
}

func (v *edgeIdentityVerifier) key(ctx context.Context, kid string) (*rsa.PublicKey, bool) {
	if key := v.cachedKey(kid); key != nil {
		return key, true
	}
	if !v.refetchAllowed() {
		return nil, false
	}
	if err := v.refreshKeys(ctx); err != nil {
		return nil, false
	}
	if key := v.cachedKey(kid); key != nil {
		return key, true
	}
	// A rotation can land with an empty kid; fall back to a single key.
	if kid == "" {
		v.mu.Lock()
		defer v.mu.Unlock()
		if len(v.keys) == 1 {
			for _, key := range v.keys {
				return key, true
			}
		}
		return nil, false
	}
	return nil, false
}

func (v *edgeIdentityVerifier) cachedKey(kid string) *rsa.PublicKey {
	v.mu.Lock()
	defer v.mu.Unlock()
	if len(v.keys) == 0 || v.now().Sub(v.fetchedAt) > edgeJWKSCacheTTL {
		return nil
	}
	if kid == "" {
		if len(v.keys) == 1 {
			for _, key := range v.keys {
				return key
			}
		}
		return nil
	}
	return v.keys[kid]
}

func (v *edgeIdentityVerifier) refetchAllowed() bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	if !v.lastAttempt.IsZero() && v.now().Sub(v.lastAttempt) < edgeJWKSMinRefetch {
		return false
	}
	v.lastAttempt = v.now()
	return true
}

func (v *edgeIdentityVerifier) refreshKeys(ctx context.Context) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, v.certsURL, nil)
	if err != nil {
		return err
	}
	response, err := v.client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("edge identity key endpoint returned %d", response.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return err
	}
	var document struct {
		Keys []struct {
			KID string `json:"kid"`
			Alg string `json:"alg"`
			KTY string `json:"kty"`
			N   string `json:"n"`
			E   string `json:"e"`
		} `json:"keys"`
	}
	if err := json.Unmarshal(body, &document); err != nil {
		return err
	}
	keys := make(map[string]*rsa.PublicKey, len(document.Keys))
	for _, jwk := range document.Keys {
		if jwk.KTY != "" && !strings.EqualFold(jwk.KTY, "RSA") {
			continue
		}
		key, err := rsaKeyFromJWK(jwk.N, jwk.E)
		if err != nil {
			continue
		}
		keys[jwk.KID] = key
	}
	if len(keys) == 0 {
		return errors.New("edge identity key endpoint returned no usable RSA keys")
	}
	v.mu.Lock()
	v.keys = keys
	v.fetchedAt = v.now()
	v.mu.Unlock()
	return nil
}

func splitCompactJWT(token string) (map[string]any, map[string]any, []byte, []byte, bool) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, nil, nil, nil, false
	}
	headerBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, nil, nil, nil, false
	}
	claimsBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, nil, nil, nil, false
	}
	signature, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return nil, nil, nil, nil, false
	}
	var header, claims map[string]any
	if err := json.Unmarshal(headerBytes, &header); err != nil {
		return nil, nil, nil, nil, false
	}
	if err := json.Unmarshal(claimsBytes, &claims); err != nil {
		return nil, nil, nil, nil, false
	}
	return header, claims, []byte(parts[0] + "." + parts[1]), signature, true
}

func rsaSignatureValid(key *rsa.PublicKey, signingInput, signature []byte) bool {
	if key == nil || len(signature) == 0 {
		return false
	}
	digest := sha256.Sum256(signingInput)
	return rsa.VerifyPKCS1v15(key, crypto.SHA256, digest[:], signature) == nil
}

func rsaKeyFromJWK(n, e string) (*rsa.PublicKey, error) {
	modulusBytes, err := base64.RawURLEncoding.DecodeString(n)
	if err != nil {
		return nil, err
	}
	exponentBytes, err := base64.RawURLEncoding.DecodeString(e)
	if err != nil {
		return nil, err
	}
	exponent := new(big.Int).SetBytes(exponentBytes)
	if !exponent.IsInt64() || exponent.Int64() <= 1 {
		return nil, errors.New("invalid RSA exponent")
	}
	modulus := new(big.Int).SetBytes(modulusBytes)
	if modulus.BitLen() < 2048 {
		return nil, errors.New("RSA modulus is too small")
	}
	return &rsa.PublicKey{N: modulus, E: int(exponent.Int64())}, nil
}

func audienceMatches(raw any, accepted []string) bool {
	var values []string
	switch typed := raw.(type) {
	case string:
		values = []string{typed}
	case []any:
		for _, item := range typed {
			if value, ok := item.(string); ok {
				values = append(values, value)
			}
		}
	default:
		return false
	}
	for _, value := range values {
		for _, want := range accepted {
			if value == want {
				return true
			}
		}
	}
	return false
}

func numericDate(raw any) (time.Time, bool) {
	switch typed := raw.(type) {
	case float64:
		return time.Unix(int64(typed), 0).UTC(), true
	case json.Number:
		value, err := typed.Int64()
		if err != nil {
			return time.Time{}, false
		}
		return time.Unix(value, 0).UTC(), true
	default:
		return time.Time{}, false
	}
}

func stringClaim(claims map[string]any, key string) string {
	value, _ := claims[key].(string)
	return value
}
