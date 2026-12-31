package cmd

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/aldinokemal/go-whatsapp-web-multidevice/config"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/infrastructure/chatwoot"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/infrastructure/uiasset"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/infrastructure/voip"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/infrastructure/whatsapp"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/pkg/utils"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/ui/deviceapi"
	uimcp "github.com/aldinokemal/go-whatsapp-web-multidevice/ui/mcp"
	mcpoauth "github.com/aldinokemal/go-whatsapp-web-multidevice/ui/mcp/oauth"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/ui/rest"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/ui/rest/helpers"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/ui/rest/middleware"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/ui/websocket"
	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/cors"
	"github.com/gofiber/fiber/v3/middleware/logger"
	"github.com/sirupsen/logrus"
	"github.com/spf13/cobra"
	"github.com/valyala/fasthttp"
)

// rootCmd represents the base command when called without any subcommands
var restCmd = &cobra.Command{
	Use:   "rest",
	Short: "Send whatsapp API over http",
	Long:  `This application is from clone https://github.com/aldinokemal/go-whatsapp-web-multidevice`,
	Run:   restServer,
}

func init() {
	rootCmd.AddCommand(restCmd)
	rootCmd.PersistentFlags().BoolVar(
		&config.AppAllowUnauthenticated,
		"allow-unauthenticated",
		config.AppAllowUnauthenticated,
		"expose the API without Basic Auth on a non-loopback bind (INSECURE). Use only behind a reverse proxy that authenticates clients",
	)
	rootCmd.PersistentFlags().StringSliceVar(
		&config.AppTrustedOrigins,
		"trusted-origins",
		config.AppTrustedOrigins,
		"extra browser origins allowed to perform state-changing requests, alongside the request host and APP_CORS_ALLOWED_ORIGINS",
	)
	rootCmd.PersistentFlags().BoolVar(
		&config.ChatwootWebhookAllowUnsigned,
		"chatwoot-webhook-allow-unsigned",
		config.ChatwootWebhookAllowUnsigned,
		"accept Chatwoot webhooks when no webhook secret is configured (INSECURE)",
	)
}

func restFiberConfig() fiber.Config {
	return fiber.Config{
		BodyLimit:          int(config.WhatsappSettingMaxVideoSize),
		TrustProxy:         true,
		TrustProxyConfig:   fiber.TrustProxyConfig{Proxies: config.AppTrustedProxies},
		ProxyHeader:        fiber.HeaderXForwardedFor,
		EnableIPValidation: true,
	}
}

func restServer(_ *cobra.Command, _ []string) {
	initEnvConfig()
	loadMcpOAuthEnvConfig()
	loadHTTPHardeningConfig()
	loadMcpRuntimeConfig()
	workerCtx, stopWorkers := context.WithCancel(context.Background())
	defer stopWorkers()
	ensureWebhookSigningSecret()
	enforceAuthenticationPolicy()
	// A second launch on the same address must fail before startup recovery
	// can mark a live worker's in-flight recipients as interrupted.
	listener, err := net.Listen("tcp", config.AppHost+":"+config.AppPort)
	if err != nil {
		logrus.WithError(err).Fatal("Failed to bind HTTP server")
	}
	defer listener.Close()
	if config.WhatsappVoIPEnabled {
		voip.Start(workerCtx, config.PathStorages, config.WhatsappVoIPPluginPath)
	}
	svc := initApp(workerCtx)
	if err := initializeMcpData(); err != nil {
		logrus.WithError(err).Fatal("Failed to initialize MCP data")
	}
	defer closeMcpData()
	app, oauthServer, err := buildRESTApp(workerCtx, svc)
	if err != nil {
		logrus.WithError(err).Fatal("Failed to build HTTP server")
	}
	keys, _ := fiber.GetState[*deviceapi.Policy](app.State(), deviceKeysState)
	stopMCP, err := startNativeMcpGateway(runtimeMcpDeps(svc), svc.dm, oauthServer, keys)
	if err != nil {
		logrus.WithError(err).Fatal("Failed to start native MCP gateway")
	}
	defer stopMCP()

	var workers sync.WaitGroup
	if config.ChatwootEnabled {
		initChatwootForwarding(svc.repo)
		workers.Go(func() { whatsapp.RunChatwootForwardRetryWorker(workerCtx, svc.repo) })
	}
	go websocket.RunHub()

	workers.Go(func() {
		helpers.SetAutoConnectAfterBooting(workerCtx, svc.App)
		svc.dm.RunReconnectWatchdog(workerCtx)
	})
	startPresencePulseSchedulerIfEnabled(workerCtx, svc.dm)

	// Listen in a goroutine so we can trap SIGINT/SIGTERM and drain the
	// server cleanly. Without this, Fiber's Listen blocks until the OS
	// kills the process, leaking the Chatwoot Postgres importer pool and
	// the chat storage DB connection.
	listenErr := make(chan error, 1)
	go func() {
		listenErr <- app.Listener(listener)
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigCh)

	select {
	case err := <-listenErr:
		if err != nil {
			logrus.Fatalln("Failed to start: ", err.Error())
		}
	case sig := <-sigCh:
		logrus.Infof("Received %s — shutting down", sig)
	}

	stopMCP()
	stopWorkers()
	// Interrupted send jobs are recovered on the next boot.
	select {
	case <-svc.sendWorkersDone:
	case <-time.After(10 * time.Second):
		logrus.Warn("Timed out waiting for scheduled sends and blasts")
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := svc.shutdown(shutdownCtx, app.ShutdownWithContext, &workers); err != nil {
		logrus.WithError(err).Warn("HTTP server or sender shutdown incomplete")
		return // A handler could still be using storage or starting an async send.
	}
	if err := chatwoot.CloseAllSyncServices(); err != nil {
		logrus.Warnf("Chatwoot sync close: %v", err)
	}
	if err := svc.db.Close(); err != nil {
		logrus.Warnf("Chat storage close: %v", err)
	}
}

func (svc services) shutdown(ctx context.Context, stopHTTP func(context.Context) error, workers *sync.WaitGroup) error {
	drained := make(chan error, 1)
	go func() {
		if err := stopHTTP(ctx); err != nil {
			drained <- err
			return
		}
		// Wait for the boot reconnect before taking the final client snapshot.
		workers.Wait()
		svc.dm.DisconnectAll()
		<-svc.sendWorkersDone
		svc.waitSends()
		drained <- nil
	}()

	// The worker no longer ticks. Save restrictions before a slow handler or
	// writer uses up the shutdown window, then catch late events on every exit.
	_ = svc.flushShutdownPauses(ctx)
	var err error
	select {
	case err = <-drained:
	case <-ctx.Done():
		err = ctx.Err()
	}
	// Give late pauses their own bounded flush even if the HTTP drain timed out.
	return errors.Join(err, svc.flushShutdownPauses(context.WithoutCancel(ctx)))
}

// A SQLite busy handler can outlive its context. Bound the wait as well as
// the retries, and leave storage open if a writer is still using it at exit.
func (svc services) flushShutdownPauses(parent context.Context) error {
	ctx, cancel := context.WithTimeout(parent, 2*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() {
		for svc.repo.FlushBlastPauses(ctx) != nil {
			select {
			case <-ctx.Done():
				return
			case <-time.After(100 * time.Millisecond):
			}
		}
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("persist blast pauses: %w", ctx.Err())
	}
}

// unauthenticatedBodyLimit bounds the body of a request whose credentials the
// app cannot verify. fasthttp buffers a body before any middleware runs, so
// without this an unauthenticated client could make the process hold the
// application-wide limit (WhatsappSettingMaxVideoSize, 100 MB by default) per
// request. The bound sits far above the payloads the routes that authenticate
// themselves accept (Chatwoot webhooks, OAuth requests).
const unauthenticatedBodyLimit = 2 << 20

// bodyLimitTokenLookupTimeout bounds the OAuth token lookup the header-time
// check performs, so a stalled store cannot hold the connection open.
const bodyLimitTokenLookupTimeout = 5 * time.Second

// authorizationForBodyLimit returns the check that decides whether an
// Authorization header carries credentials this process verifies, and so may
// use the application-wide body limit. It accepts what the middleware accepts:
// the app's own Basic accounts, the accounts the MCP OAuth consent form takes,
// an OAuth access token and a device API key. A missing, malformed or wrong credential of any
// other shape is capped. The check only reads credentials — it never records a
// failure, so the Basic failure budget stays with the middleware that answers
// the request.
func authorizationForBodyLimit(accounts basicAuthAccounts, oauthServer *mcpoauth.Server, keys *deviceapi.Policy) (func([]byte) bool, error) {
	// The MCP route also accepts the consent accounts, which differ from
	// APP_BASIC_AUTH when MCP_OAUTH_CONSENT_AUTH is set, so a large MCP upload
	// may carry those.
	consent, err := oauthConsentAccounts(accounts)
	if err != nil {
		return nil, err
	}
	probe := newDeviceAccessProbe(keys)
	return func(raw []byte) bool {
		header := string(raw)
		// A device key is never retried as an OAuth token.
		if _, ok := deviceKeyToken(header); ok {
			ctx, cancel := context.WithTimeout(context.Background(), bodyLimitTokenLookupTimeout)
			defer cancel()
			captured := probe(ctx, []string{header})
			if captured == nil {
				return false
			}
			_, keyed := deviceapi.Grant(captured)
			return keyed
		}
		scheme, username, password, parsed := parseBasicAuthorization(header)
		switch scheme {
		case "basic":
			auth := strings.TrimSpace(header)
			// Match the shape Fiber's Basic parser accepts — one space after the
			// scheme, no whitespace in the credential — so this check never
			// accepts a header the middleware would refuse. Both comparisons are
			// constant time.
			if !parsed || len(auth) < 7 || !strings.EqualFold(auth[:5], "basic") ||
				auth[5] != ' ' || strings.ContainsAny(auth[6:], " \t") {
				return false
			}
			return verifyBasicCredential(accounts, username, password) ||
				(consent != nil && consent.validate(username, password))
		case "bearer":
			if oauthServer == nil {
				return false
			}
			ctx, cancel := context.WithTimeout(context.Background(), bodyLimitTokenLookupTimeout)
			defer cancel()
			_, err := oauthServer.AuthenticateHTTP(ctx, header, nil)
			return err == nil
		default:
			return false
		}
	}, nil
}

// limitUnauthenticatedBodies lowers MaxRequestBodySize in fasthttp immediately
// after the headers are received, before the body is buffered. accepted reports
// whether the Authorization header carries credentials this process verifies; a
// nil accepted leaves the application-wide limit in place, which is what a
// deployment that authenticates through an edge proxy and sends no credential
// of its own needs. The cap only ever lowers the limit, so a route that set a
// smaller one keeps it.
func limitUnauthenticatedBodies(app *fiber.App, accepted func([]byte) bool) {
	if accepted == nil {
		return
	}
	previous := app.Server().HeaderReceived
	app.Server().HeaderReceived = func(header *fasthttp.RequestHeader) fasthttp.RequestConfig {
		var cfg fasthttp.RequestConfig
		if previous != nil {
			cfg = previous(header)
		}
		// Repeated Authorization lines are malformed; the middleware refuses
		// them, so they never carry credentials worth a large body.
		if values := header.PeekAll(fiber.HeaderAuthorization); len(values) == 1 && accepted(values[0]) {
			return cfg
		}
		if cfg.MaxRequestBodySize == 0 || cfg.MaxRequestBodySize > unauthenticatedBodyLimit {
			cfg.MaxRequestBodySize = unauthenticatedBodyLimit
		}
		return cfg
	}
}

// buildRESTApp mounts the production routes without listening or connecting devices.
func buildRESTApp(ctx context.Context, svc services) (*fiber.App, *mcpoauth.Server, error) {
	app := fiber.New(restFiberConfig())
	dm := svc.dm
	deps := runtimeMcpDeps(svc)

	// CORS must precede the static routes so cross-origin UIs (gowa-ui) can
	// fetch media under /statics and authenticate with the headers below.
	app.Use(newCORSMiddleware())

	accounts, err := parseBasicAuthAccounts(config.AppBasicAuthCredential)
	if err != nil {
		return nil, nil, err
	}
	keys := deviceapi.New(svc.repo, dm)
	var keyAdmin *deviceapi.Policy
	if basicAuthComplete(config.AppBasicAuthCredential) && config.AppStaticsRequireAuth {
		keyAdmin = keys
	}
	if svc.repo != nil {
		active, err := svc.repo.HasDeviceAPIKeys(ctx)
		if err != nil {
			return nil, nil, fmt.Errorf("check device API keys: %w", err)
		}
		if active && keyAdmin == nil {
			return nil, nil, errors.New("device API keys require complete APP_BASIC_AUTH credentials and APP_STATICS_REQUIRE_AUTH=true")
		}
	}
	app.Use(middleware.RequestTimeout(middleware.DefaultRequestTimeout))
	if config.AppStaticsRequireAuth {
		app.Use(config.StaticPrefix(), keys.Authenticate(newBasicAuthMiddleware(accounts)), deviceapi.AuthorizeStatic)
	}
	registerStoredStatic(app)

	app.Use(middleware.Recovery())
	if config.AppDebug {
		app.Use(logger.New())
	}

	// Health check endpoint (public, no auth)
	// Registered at root path (ignoring AppBasePath) to ensure fixed availability
	// for infrastructure health probes (Kubernetes liveness/readiness, Docker healthcheck, etc.)
	app.Get("/health", func(c fiber.Ctx) error {
		if dm != nil && dm.IsHealthy() {
			return c.SendString("OK")
		}
		return c.Status(http.StatusServiceUnavailable).SendString("Service Unavailable")
	})

	// Chatwoot webhook - registered BEFORE basic auth middleware so Chatwoot can
	// reach it. The handler rejects an empty effective secret unless
	// CHATWOOT_WEBHOOK_ALLOW_UNSIGNED is set. It is shared with the
	// authenticated sync routes registered below.
	var chatwootHandler *rest.ChatwootHandler
	if config.ChatwootEnabled {
		if config.ChatwootWebhookAllowUnsigned {
			logrus.Warn("CHATWOOT_WEBHOOK_ALLOW_UNSIGNED is enabled: Chatwoot webhooks are accepted when the effective secret is empty. Leave this off unless the endpoint is only reachable on a trusted network.")
		}
		chatwootHandler = rest.NewChatwootHandler(svc.App, svc.Send, svc.Message, dm, svc.repo)
		webhookPath := "/chatwoot/webhook"
		if config.AppBasePath != "" {
			webhookPath = config.AppBasePath + webhookPath
		}
		// Both webhook routes read the body before checking a secret, so refuse
		// compressed bodies Fiber would expand up to the app BodyLimit.
		app.Use(webhookPath, middleware.RejectCompressedBody())
		// In front of both webhook routes: a Chatwoot-signed request is only
		// remembered as delivered once it has been answered 2xx.
		app.Use(webhookPath, rest.ChatwootWebhookReplayGuard())
		app.Post(webhookPath, chatwootHandler.HandleWebhook)
		// Per-device webhook: each device's Chatwoot inbox is configured to POST
		// here so agent replies route deterministically to the right device.
		app.Post(webhookPath+"/:device_id", chatwootHandler.HandleDeviceWebhook)
	}

	// OAuth discovery/login/token routes and the OAuth-protected MCP route must
	// be registered before the global Basic Auth middleware. When OAuth is off,
	// existing grants are reconciled and MCP is mounted in its historical location below.
	// The native MCP gateway must share this instance: it signs file links.
	app.State().Set(deviceKeysState, keys)
	oauthServer, err := registerMcpOAuth(app, dm, deps, accounts, keys)
	if err != nil {
		return nil, nil, fmt.Errorf("initialize MCP OAuth: %w", err)
	}
	if oauthServer != nil {
		app.Hooks().OnPostShutdown(func(error) error { return oauthServer.Close() })
	}

	// Refuse a body the app cannot verify before fasthttp buffers it, so a junk
	// Authorization header cannot buy the application-wide limit. Installed
	// after the OAuth routes so their own, smaller cap is never raised, and only
	// when the app authenticates with credentials of its own.
	if len(accounts) > 0 {
		accepted, err := authorizationForBodyLimit(accounts, oauthServer, keys)
		if err != nil {
			return nil, nil, fmt.Errorf("initialize body limit: %w", err)
		}
		limitUnauthenticatedBodies(app, accepted)
	}

	var basic fiber.Handler
	if len(accounts) > 0 {
		app.Use(middleware.WebsocketQueryAuth())
		basic = newBasicAuthMiddleware(accounts)
	}
	app.Use(keys.Authenticate(basic))
	app.Use(deviceapi.AuthorizeRoute)

	// State-changing browser requests must come from a trusted origin. Routes
	// registered above (health, stored files, Chatwoot webhooks, OAuth) are
	// unchanged. Non-browser clients that send no Origin or Referer are still
	// accepted.
	app.Use(middleware.BrowserOriginGuard())
	app.Use(middleware.IdempotencyKey())

	// Create base path group or use app directly
	var apiGroup fiber.Router = app
	if config.AppBasePath != "" {
		apiGroup = app.Group(config.AppBasePath)
	}

	// Device management routes (no device_id required)
	rest.InitRestDevice(apiGroup, svc.Device, keyAdmin)

	// App info (version, limits) for standalone UIs; no device required
	rest.InitRestAppInfo(apiGroup, dm, keyAdmin != nil)

	// MCP endpoint — same usecase instances as REST, so both surfaces share
	// one whatsmeow session. With OAuth disabled it keeps the existing global
	// Basic Auth behavior; OAuth-enabled MCP was already mounted above.
	if config.McpEnabled && oauthServer == nil {
		uimcp.Register(apiGroup, dm, deps)
	}

	// Chatwoot sync and per-device configuration require authentication but
	// select their own device, so mount them before DeviceMiddleware.
	if config.ChatwootEnabled {
		apiGroup.Post("/chatwoot/sync", chatwootHandler.SyncHistory)
		apiGroup.Get("/chatwoot/sync/status", chatwootHandler.SyncStatus)
		apiGroup.Get("/chatwoot/configs", chatwootHandler.ListChatwootConfigs)
		apiGroup.Get("/devices/:device_id/chatwoot/config", chatwootHandler.GetChatwootConfig)
		apiGroup.Put("/devices/:device_id/chatwoot/config", chatwootHandler.UpsertChatwootConfig)
		apiGroup.Delete("/devices/:device_id/chatwoot/config", chatwootHandler.DeleteChatwootConfig)
	}

	// Dashboard: gowa-ui is a separate project released as one HTML file;
	// serve the runtime-downloaded copy at "/" (behind basic auth like the
	// rest of the API surface).
	registerUIRoute(apiGroup, ctx)

	// Device-scoped operations (header-based). This must stay the LAST
	// registration on apiGroup: Group("") registers a root "use" route that
	// matches every path, so DeviceMiddleware would also run for anything
	// mounted after it. TestAdminListsPagination pins the order.
	r := apiGroup.Group("", middleware.DeviceMiddleware(dm))
	rest.InitRestCall(r, svc.Call)
	if config.WhatsappVoIPEnabled {
		websocket.RegisterCallAudio(r, svc.Call)
		websocket.RegisterCallVideo(r, svc.Call)
	}
	rest.InitRestChat(r, svc.Chat)
	rest.InitRestSend(r, svc.Send)
	rest.InitRestSchedule(r, svc.Schedule)
	rest.InitRestBlast(r, svc.Blast)
	rest.InitRestUser(r, svc.User)
	rest.InitRestMessage(r, svc.Message, svc.Send)
	rest.InitRestGroup(r, svc.Group)
	rest.InitRestNewsletter(r, svc.Newsletter)
	websocket.RegisterRoutes(r, svc.Device)
	return app, oauthServer, nil
}

func registerUIRoute(apiGroup fiber.Router, ctx context.Context) {
	if !config.AppUIEnabled {
		apiGroup.Get("/", func(c fiber.Ctx) error {
			return c.JSON(utils.ResponseData{
				Status:  200,
				Code:    "SUCCESS",
				Message: fmt.Sprintf("gowa %s — UI disabled", config.AppVersion),
			})
		})
		return
	}

	uiManager := uiasset.New(uiasset.Config{
		Repo:         config.AppUIRepo,
		AssetName:    config.AppUIAssetName,
		ReleaseTag:   config.AppUIReleaseTag,
		CacheDir:     config.PathUICache,
		GithubToken:  config.AppUIGithubToken,
		Interval:     config.AppUIUpdateInterval,
		PinnedSHA256: config.AppUIAssetSHA256,
	})
	if err := uiManager.LoadCache(); err != nil {
		logrus.Infof("[UI_ASSET] no cached dashboard yet: %v", err)
	}
	if config.AppUIAutoUpdate {
		go func() {
			if err := uiManager.EnsureLatest(ctx); err != nil {
				logrus.Warnf("[UI_ASSET] initial dashboard download failed: %v", err)
			}
		}()
		go uiManager.StartAutoUpdate(ctx)
	}

	apiGroup.Get("/", func(c fiber.Ctx) error {
		content, etag, ok := uiManager.Content()
		if !ok {
			c.Type("html")
			return c.Send(uiasset.FallbackHTML(config.AppVersion, config.AppUIRepo))
		}
		quoted := `"` + etag + `"`
		c.Set(fiber.HeaderCacheControl, "no-cache")
		c.Set(fiber.HeaderETag, quoted)
		if c.Get(fiber.HeaderIfNoneMatch) == quoted {
			return c.SendStatus(fiber.StatusNotModified)
		}
		c.Type("html")
		return c.Send(content)
	})
}

func newCORSMiddleware() fiber.Handler {
	origins := []string{"*"}
	if len(config.AppCORSAllowedOrigins) > 0 {
		origins = config.AppCORSAllowedOrigins
	}
	oauthAuthorizePath := ""
	if config.McpOAuthEnabled {
		if issuer, err := url.Parse(strings.TrimSpace(config.McpOAuthIssuerURL)); err == nil {
			oauthAuthorizePath = strings.TrimRight(issuer.Path, "/") + "/oauth/authorize"
		}
	}
	return cors.New(cors.Config{
		AllowOrigins:  origins,
		AllowMethods:  []string{"GET", "POST", "HEAD", "PUT", "PATCH", "DELETE"},
		AllowHeaders:  []string{"Origin", "Content-Type", "Accept", "Authorization", middleware.DeviceIDHeader, "X-Call-Token", "Idempotency-Key", "Mcp-Session-Id", "Mcp-Protocol-Version"},
		ExposeHeaders: []string{"Mcp-Session-Id"},
		Next: func(c fiber.Ctx) bool {
			return oauthAuthorizePath != "" && c.Path() == oauthAuthorizePath
		},
	})
}
