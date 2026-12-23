package cmd

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"testing"

	"github.com/aldinokemal/go-whatsapp-web-multidevice/config"
	"github.com/gofiber/fiber/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The Lighthouse deployment puts the bundled native MCP gateway in front of the
// Fiber app, and the proxy in front of that (Caddy) only ever reaches the app's
// container. Every forwarded request therefore arrives at Fiber from loopback,
// so the throttle identity has to come from X-Forwarded-For. Each hop on the way
// in appends the address it saw, so only the entries a trusted hop appended may
// be used: anything the client wrote sits to their left.
//
// Both hops are httputil reverse proxies, which append X-Forwarded-For exactly
// as Caddy and the gateway do. Each client binds its own loopback source address
// so the appended value identifies it.
func TestBasicAuthLimiterKeysOnTheForwardedClientBehindTheGateway(t *testing.T) {
	previousStreaming, previousHost := config.McpStreamingEnabled, config.AppHost
	previousTrustedProxies := config.AppTrustedProxies
	config.McpStreamingEnabled, config.AppHost = true, "0.0.0.0"
	config.AppTrustedProxies = nil
	t.Cleanup(func() {
		config.McpStreamingEnabled, config.AppHost = previousStreaming, previousHost
		config.AppTrustedProxies = previousTrustedProxies
	})

	app := fiber.New(restFiberConfig())
	app.Use(newBasicAuthMiddleware(map[string]string{"user": "secret"}))
	app.Get("/", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusOK) })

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

	appURL := &url.URL{Scheme: "http", Host: listener.Addr().String()}
	// The bundled gateway: it forwards to the app's own listener and appends the
	// address of the proxy in front of it.
	gateway := httptest.NewServer(httputil.NewSingleHostReverseProxy(appURL))
	t.Cleanup(gateway.Close)
	gatewayURL, err := url.Parse(gateway.URL)
	require.NoError(t, err)
	// The proxy in front of the gateway: it appends the client address it sees.
	front := httptest.NewServer(httputil.NewSingleHostReverseProxy(gatewayURL))
	t.Cleanup(front.Close)

	// A client whose requests reach the front proxy from its own source address.
	clientFor := func(sourceIP string) *http.Client {
		return &http.Client{Transport: &http.Transport{
			DialContext: (&net.Dialer{LocalAddr: &net.TCPAddr{IP: net.ParseIP(sourceIP)}}).DialContext,
		}}
	}
	attempt := func(client *http.Client, forwarded, username, password string) int {
		t.Helper()
		request, err := http.NewRequest(http.MethodGet, front.URL+"/", http.NoBody)
		require.NoError(t, err)
		request.Header.Set(fiber.HeaderXForwardedFor, forwarded)
		request.SetBasicAuth(username, password)
		response, err := client.Do(request)
		require.NoError(t, err)
		defer response.Body.Close()
		return response.StatusCode
	}

	throttled := clientFor("127.0.0.5")
	for failure := 1; failure <= basicAuthFailureLimit; failure++ {
		// A fresh client-chosen address on every failure must not split one
		// client's budget, so the last failure still trips the cooldown.
		status := attempt(throttled, fmt.Sprintf("198.51.100.%d", failure), "user", "wrong")
		if failure < basicAuthFailureLimit {
			assert.Equal(t, fiber.StatusUnauthorized, status, "failure %d", failure)
		} else {
			assert.Equal(t, fiber.StatusTooManyRequests, status, "failure %d", failure)
		}
	}

	// The cooldown covers the client that failed, not the spoofed address.
	assert.Equal(t, fiber.StatusTooManyRequests, attempt(throttled, "203.0.113.99", "user", "secret"))

	// Another client behind the same gateway keeps its own budget.
	assert.Equal(t, fiber.StatusOK, attempt(clientFor("127.0.0.6"), "203.0.113.100", "user", "secret"))
}
