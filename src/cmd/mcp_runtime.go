package cmd

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/aldinokemal/go-whatsapp-web-multidevice/config"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/infrastructure/mcpstore"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/infrastructure/whatsapp"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/ui/deviceapi"
	uimcp "github.com/aldinokemal/go-whatsapp-web-multidevice/ui/mcp"
	mcpoauth "github.com/aldinokemal/go-whatsapp-web-multidevice/ui/mcp/oauth"
	"github.com/gofiber/fiber/v3"
	"github.com/sirupsen/logrus"
	"github.com/spf13/viper"
	"github.com/valyala/fasthttp"
)

var mcpData *mcpstore.Store

func init() {
	flags := rootCmd.PersistentFlags()
	flags.BoolVar(&config.McpStreamingEnabled, "mcp-streaming-enabled", false, "enable native HTTP MCP streaming gateway")
	flags.StringVar(&config.McpStreamPort, "mcp-stream-port", "3001", "native MCP gateway port; forward public traffic here")
	flags.StringVar(&config.McpDataDir, "mcp-data-dir", "storages/mcp", "private MCP data directory outside public statics")
}
func loadMcpRuntimeConfig() {
	flags := rootCmd.PersistentFlags()
	if !flags.Changed("mcp-streaming-enabled") && viper.IsSet("mcp_streaming_enabled") {
		config.McpStreamingEnabled = viper.GetBool("mcp_streaming_enabled")
	}
	if !flags.Changed("mcp-stream-port") && viper.GetString("mcp_stream_port") != "" {
		config.McpStreamPort = viper.GetString("mcp_stream_port")
	}
	if !flags.Changed("mcp-data-dir") && viper.GetString("mcp_data_dir") != "" {
		config.McpDataDir = viper.GetString("mcp_data_dir")
	}
}

// runtimeMcpDeps adds the fork-only MCP dependencies to the shared use cases.
func runtimeMcpDeps(svc services) uimcp.Deps {
	deps := svc.Deps
	deps.Data, deps.Device, deps.Call = mcpData, svc.Device, svc.Call
	return deps
}
func closeMcpData() {
	whatsapp.SetMCPEventStore(nil)
	if mcpData != nil {
		_ = mcpData.Close()
		mcpData = nil
	}
}
func initializeMcpData() error {
	if !config.McpEnabled {
		return nil
	}
	if err := uimcp.ValidatePrivateDataDir(config.McpDataDir, "statics"); err != nil {
		return err
	}
	var err error
	mcpData, err = mcpstore.Open(filepath.Join(config.McpDataDir, "mcp.db"))
	if err == nil {
		whatsapp.SetMCPEventStore(mcpData)
	}
	return err
}

// deviceKeysState names the Fiber app state holding its device key policy.
const deviceKeysState = "deviceKeys"

// deviceKeyToken returns the device API key in an Authorization header, parsed
// as deviceapi.Policy.Authenticate parses it.
func deviceKeyToken(header string) (string, bool) {
	scheme, token, _ := strings.Cut(strings.TrimSpace(header), " ")
	return token, strings.EqualFold(scheme, "Bearer") && strings.HasPrefix(token, deviceapi.Prefix)
}

// newDeviceAccessProbe runs the Fiber device key check for callers outside the
// Fiber app. It returns a context holding the resulting access, or nil when the
// Authorization lines are refused.
func newDeviceAccessProbe(keys *deviceapi.Policy) func(context.Context, []string) context.Context {
	const in, out = "probeContext", "probeAccess"
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		if ctx, ok := c.RequestCtx().UserValue(in).(context.Context); ok {
			c.SetContext(ctx)
		}
		return c.Next()
	}, keys.Authenticate(nil), func(c fiber.Ctx) error {
		c.RequestCtx().SetUserValue(out, c.Context())
		return c.SendStatus(http.StatusNoContent)
	})
	handle := app.Handler()
	return func(ctx context.Context, authorization []string) context.Context {
		var req fasthttp.Request
		req.SetRequestURI("/")
		for _, value := range authorization {
			req.Header.Add(fiber.HeaderAuthorization, value)
		}
		var request fasthttp.RequestCtx
		request.Init(&req, nil, nil)
		request.SetUserValue(in, ctx)
		handle(&request)
		captured, _ := request.UserValue(out).(context.Context)
		return captured
	}
}

func startNativeMcpGateway(deps uimcp.Deps, dm *whatsapp.DeviceManager, oauthServer *mcpoauth.Server, keys *deviceapi.Policy) (func(), error) {
	noop := func() {}
	if !config.McpEnabled || !config.McpStreamingEnabled {
		return noop, nil
	}
	if config.McpStreamPort == config.AppPort {
		return noop, errors.New("native MCP and Fiber ports must differ")
	}
	var basic mcpoauth.CredentialValidator
	if len(config.AppBasicAuthCredential) > 0 {
		accounts, err := parseBasicAuthAccounts(config.AppBasicAuthCredential)
		if err != nil {
			return noop, err
		}
		basic = accounts.validate
	}
	if basic == nil && oauthServer == nil {
		return noop, errors.New("MCP requires APP_BASIC_AUTH or MCP OAuth")
	}
	basicLimiter := newBasicAuthFailureLimiter()
	authenticateAccount := func(r *http.Request) (mcpoauth.HTTPPrincipal, error) {
		scheme, _, _, _ := parseBasicAuthorization(r.Header.Get("Authorization"))
		if scheme == "basic" && basic != nil {
			username, valid, err := authenticateNativeBasic(r, basic, basicLimiter, config.AppTrustedProxies)
			if err != nil {
				return mcpoauth.HTTPPrincipal{}, err
			}
			if valid {
				if oauthServer != nil {
					return oauthServer.AuthenticateHTTP(r.Context(), r.Header.Get("Authorization"), basic)
				}
				return mcpoauth.HTTPPrincipal{Key: "basic:" + username, Subject: username}, nil
			}
		}
		if oauthServer != nil {
			return oauthServer.AuthenticateHTTP(r.Context(), r.Header.Get("Authorization"), basic)
		}
		if basic != nil {
			user, password, ok := r.BasicAuth()
			if !ok || !basic(user, password) {
				return mcpoauth.HTTPPrincipal{}, errors.New("invalid credentials")
			}
			return mcpoauth.HTTPPrincipal{Key: "basic:" + user, Subject: user}, nil
		}
		return mcpoauth.HTTPPrincipal{}, errors.New("invalid credentials")
	}
	probe := newDeviceAccessProbe(keys)
	authenticate := func(r *http.Request) (mcpoauth.HTTPPrincipal, error) {
		captured := probe(r.Context(), r.Header.Values("Authorization"))
		if captured == nil {
			return mcpoauth.HTTPPrincipal{}, errors.New("invalid credentials")
		}
		access := func(ctx context.Context) context.Context { return deviceapi.WithAccessFrom(ctx, captured) }
		// A device key never falls through to Basic or OAuth.
		if token, ok := deviceKeyToken(r.Header.Get("Authorization")); ok {
			grant, keyed := deviceapi.Grant(captured)
			if !keyed {
				return mcpoauth.HTTPPrincipal{}, errors.New("invalid device API key")
			}
			return mcpoauth.HTTPPrincipal{Key: "devicekey:" + deviceapi.Hash(token), Grant: &grant, Access: access}, nil
		}
		principal, err := authenticateAccount(r)
		principal.Access = access
		return principal, err
	}
	challenge := `Basic realm="GOWA MCP"`
	if oauthServer != nil {
		challenge = oauthServer.HTTPChallenge()
	}
	origins := append([]string{}, config.AppCORSAllowedOrigins...)
	origins = append(origins, uimcp.PublicOrigin(config.McpOAuthIssuerURL))
	handler := uimcp.NewNativeHandler(deps, dm, authenticate, challenge, origins)
	targetHost := gatewayForwardHost()
	target := &url.URL{Scheme: "http", Host: net.JoinHostPort(targetHost, config.AppPort)}
	proxy := httputil.NewSingleHostReverseProxy(target)
	route := config.AppBasePath + "/mcp"
	gateway := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" && r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-store")
			_, _ = w.Write([]byte(`{"status":"ok","transport":"streamable-http"}`))
			return
		}
		if r.URL.Path == route {
			handler.ServeHTTP(w, r)
			return
		}
		// Discovery, OAuth, REST and UI stay in Fiber; the SSE stream never does.
		proxy.ServeHTTP(w, r)
	})
	listener, err := net.Listen("tcp", net.JoinHostPort(config.AppHost, config.McpStreamPort))
	if err != nil {
		_ = handler.Close(context.Background())
		return noop, err
	}
	srv := &http.Server{Handler: gateway, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 32 << 10}
	go func() {
		if err := srv.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logrus.Errorf("Native MCP listener: %v", err)
		}
	}()
	logrus.Infof("Native MCP streaming gateway listening on %s", listener.Addr())
	var stopOnce sync.Once
	return func() {
		stopOnce.Do(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = handler.Close(ctx)
			if srv.Shutdown(ctx) != nil {
				_ = srv.Close()
			}
		})
	}, nil
}

// gatewayForwardHost is the host the native MCP gateway proxies to: the app's
// own listener, resolved to loopback when the app binds every interface.
func gatewayForwardHost() string {
	switch host := config.AppHost; host {
	case "", "0.0.0.0", "::":
		return "127.0.0.1"
	default:
		return host
	}
}
