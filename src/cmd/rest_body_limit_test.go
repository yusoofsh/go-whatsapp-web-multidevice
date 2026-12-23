package cmd

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"testing"

	"github.com/aldinokemal/go-whatsapp-web-multidevice/config"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/infrastructure/whatsapp"
	"github.com/gofiber/fiber/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A body over the pre-authentication bound and well under the application-wide
// limit, so only the credential-less case changes.
const overUnauthenticatedBodyLimit = unauthenticatedBodyLimit + (1 << 20)

// serveApp starts the production app on a loopback listener and returns its URL.
// fasthttp enforces the body cap while reading, so the test has to use a real
// connection rather than app.Test.
func serveApp(t *testing.T, app *fiber.App) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	served := make(chan struct{})
	go func() {
		defer close(served)
		_ = app.Listener(listener)
	}()
	t.Cleanup(func() {
		require.NoError(t, app.ShutdownWithContext(context.Background()))
		<-served
	})
	return "http://" + listener.Addr().String()
}

// postBody sends body to target, with Basic credentials when they are set.
func postBody(t *testing.T, target string, body []byte, username, password string) (int, error) {
	t.Helper()
	request, err := http.NewRequest(http.MethodPost, target, bytes.NewReader(body))
	require.NoError(t, err)
	request.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)
	if username != "" {
		request.SetBasicAuth(username, password)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return 0, err
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, response.Body)
	return response.StatusCode, nil
}

// postAuthorization sends body to target with exactly the Authorization header
// given, and none when it is empty.
func postAuthorization(t *testing.T, target string, body []byte, authorization string) (int, error) {
	t.Helper()
	request, err := http.NewRequest(http.MethodPost, target, bytes.NewReader(body))
	require.NoError(t, err)
	request.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)
	request.Header.Set(fiber.HeaderAccept, fiber.MIMEApplicationJSON+", text/event-stream")
	if authorization != "" {
		request.Header.Set(fiber.HeaderAuthorization, authorization)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return 0, err
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, response.Body)
	return response.StatusCode, nil
}

// assertRefusedBeforeAuth reports whether the request was refused while its body
// was being read, which is what stops the process from buffering it. fasthttp
// answers 413, and the connection can also be reset while the client is still
// sending.
func assertRefusedBeforeAuth(t *testing.T, label string, status int, err error) {
	t.Helper()
	t.Logf("%s: status=%d err=%v", label, status, err)
	assert.True(t, err != nil || status == fiber.StatusRequestEntityTooLarge,
		"%s must be refused before its body is read (status=%d err=%v)", label, status, err)
	assert.NotEqual(t, fiber.StatusUnauthorized, status,
		"%s must not reach the credential check", label)
}

func TestUnauthenticatedBodyIsRefusedBeforeBuffering(t *testing.T) {
	useRouteSnapshotConfig(t, func() {
		config.AppBasicAuthCredential = []string{"user:secret"}
		config.McpEnabled = false
		config.ChatwootEnabled = false
		config.AppUIEnabled = false
		config.AppUIAutoUpdate = false
		config.AppBasePath = ""
	})

	app, err := buildApp(t.Context(), services{dm: whatsapp.NewDeviceManager(nil, nil, nil)})
	require.NoError(t, err)
	baseURL := serveApp(t, app)
	body := bytes.Repeat([]byte("a"), overUnauthenticatedBodyLimit)

	status, requestErr := postBody(t, baseURL+"/send/message", body, "", "")
	assertRefusedBeforeAuth(t, "unauthenticated send", status, requestErr)

	// A junk Authorization header is not a credential, so it must not buy the
	// application-wide limit.
	status, requestErr = postAuthorization(t, baseURL+"/send/message", body, "x")
	assertRefusedBeforeAuth(t, "junk header", status, requestErr)

	// Neither is a well-formed Basic header whose password is wrong. The
	// middleware still counts each of these as one failed attempt, and the
	// header-time check must add none of its own: one budget short of the block
	// leaves the valid credential that follows accepted rather than throttled.
	for attempt := 1; attempt < basicAuthFailureLimit; attempt++ {
		status, requestErr = postBody(t, baseURL+"/send/message", body, "user", "wrong")
		assertRefusedBeforeAuth(t, fmt.Sprintf("wrong password %d", attempt), status, requestErr)
	}

	// The same body with valid credentials keeps the application-wide limit, so
	// the request is read and reaches the route (which asks for a device), and no
	// refused attempt above counted as a credential failure.
	status, requestErr = postBody(t, baseURL+"/send/message", body, "user", "secret")
	require.NoError(t, requestErr)
	assert.NotEqual(t, fiber.StatusRequestEntityTooLarge, status,
		"an authenticated upload must keep the application-wide body limit")
	assert.NotEqual(t, fiber.StatusUnauthorized, status)
	assert.NotEqual(t, fiber.StatusTooManyRequests, status,
		"a body refused before the credential check must not spend the failure budget")
}

// An over-sized MCP request keeps the application-wide limit only when its
// bearer token is one the OAuth server issued; a junk one is capped like any
// other unverified credential.
func TestUnverifiedBearerDoesNotKeepTheLargeBodyLimit(t *testing.T) {
	useRouteSnapshotConfig(t, func() {
		config.AppBasicAuthCredential = []string{"user:secret"}
		config.ChatwootEnabled = false
		config.McpEnabled = true
		config.McpOAuthEnabled = true
		config.McpOAuthIssuerURL = "https://issuer.example"
		config.McpOAuthResourceURL = "https://issuer.example/mcp"
		config.McpOAuthDBURI = (&url.URL{
			Scheme: "file",
			Path:   filepath.ToSlash(filepath.Join(t.TempDir(), "oauth.db")),
		}).String()
		config.AppUIEnabled = false
		config.AppUIAutoUpdate = false
		config.AppBasePath = ""
	})
	savedConsent := config.McpOAuthConsentAuth
	config.McpOAuthConsentAuth = nil
	t.Cleanup(func() { config.McpOAuthConsentAuth = savedConsent })

	app, err := buildApp(t.Context(), services{dm: whatsapp.NewDeviceManager(nil, nil, nil)})
	require.NoError(t, err)
	baseURL := serveApp(t, app)
	body := bytes.Repeat([]byte("a"), overUnauthenticatedBodyLimit)

	status, requestErr := postAuthorization(t, baseURL+"/mcp", body, "Bearer not-a-token")
	assertRefusedBeforeAuth(t, "unverified bearer", status, requestErr)

	// A token this server issued stays above the bound: MCP media uploads are
	// legitimately larger than it.
	token := grantAccessToken(t, app, url.Values{"grant_scope": {"whatsapp:read"}, "all_devices": {"1"}}, "whatsapp:read")
	status, requestErr = postAuthorization(t, baseURL+"/mcp", body, "Bearer "+token)
	require.NoError(t, requestErr)
	assert.NotEqual(t, fiber.StatusRequestEntityTooLarge, status,
		"an issued token must keep the application-wide body limit")
	assert.NotEqual(t, fiber.StatusUnauthorized, status)
}

func TestUnauthenticatedChatwootWebhookBodyIsRefusedBeforeBuffering(t *testing.T) {
	useRouteSnapshotConfig(t, func() {
		config.AppBasicAuthCredential = []string{"user:secret"}
		config.ChatwootEnabled = true
		config.ChatwootWebhookSecret = "chatwoot-test-secret"
		config.ChatwootWebhookAllowUnsigned = false
		config.McpEnabled = false
		config.AppUIEnabled = false
		config.AppUIAutoUpdate = false
		config.AppBasePath = ""
	})

	app, err := buildApp(t.Context(), services{dm: whatsapp.NewDeviceManager(nil, nil, nil)})
	require.NoError(t, err)
	baseURL := serveApp(t, app)
	body := bytes.Repeat([]byte("a"), overUnauthenticatedBodyLimit)

	status, requestErr := postBody(t, baseURL+"/chatwoot/webhook", body, "", "")
	assertRefusedBeforeAuth(t, "unsigned webhook", status, requestErr)

	// A webhook payload far below the bound is still read and answered by the
	// signature check rather than by the cap.
	status, requestErr = postBody(t, baseURL+"/chatwoot/webhook", []byte(`{"event":"message_created"}`), "", "")
	require.NoError(t, requestErr)
	assert.Equal(t, fiber.StatusUnauthorized, status, "an unsigned webhook is still rejected by its own check")
}
