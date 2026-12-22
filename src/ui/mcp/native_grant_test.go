package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/aldinokemal/go-whatsapp-web-multidevice/domains/device"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/domains/pagination"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/ui/mcp/oauth"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// grantDevices records what reaches the device usecase.
type grantDevices struct {
	device.IDeviceUsecase
	touched []string
}

func (d *grantDevices) ListDevices(context.Context, pagination.Request) (pagination.Page[device.Device], error) {
	return pagination.Slice([]device.Device{{ID: "a"}, {ID: "b"}}, 50, 0), nil
}
func (d *grantDevices) GetDevice(_ context.Context, id string) (*device.Device, error) {
	return &device.Device{ID: id}, nil
}
func (d *grantDevices) RemoveDevice(_ context.Context, id string) error {
	d.touched = append(d.touched, id)
	return nil
}
func (d *grantDevices) AddDevice(_ context.Context, r device.AddRequest) (*device.Device, error) {
	d.touched = append(d.touched, r.DeviceID)
	return &device.Device{ID: r.DeviceID}, nil
}

// The Basic Auth user name selects the grant; "full" has none, like Basic Auth.
func grantFixture(t *testing.T) (*httptest.Server, *stubSendService, *grantDevices, string) {
	t.Helper()
	t.Setenv("MCP_EVENTS_ENABLED", "true")
	t.Setenv("MCP_EVENTS_STATE_PATH", t.TempDir()+"/events.enc")
	grants := map[string]*oauth.Grant{
		"full":      nil,
		"read":      {Scopes: []string{oauth.ScopeRead}},
		"send":      {Scopes: []string{oauth.ScopeSend}},
		"all-on-a":  {Scopes: oauth.SupportedScopes, Devices: []string{"a"}},
		"all-on-b":  {Scopes: oauth.SupportedScopes, Devices: []string{"b"}},
		"nothing":   {},
		"same-read": {Scopes: []string{oauth.ScopeRead}},
		"same-send": {Scopes: []string{oauth.ScopeSend}},
	}
	data := parityStore(t)
	media, err := data.Stage(t.Context(), pairedTestDevice("a", "62811").JID(), "note.txt", "text/plain", []byte("private"))
	require.NoError(t, err)
	send, devices := &stubSendService{}, &grantDevices{}
	h := NewNativeHandler(Deps{Data: data, Send: send, Device: devices},
		&parityResolver{pairedTestDevice("a", "62811"), pairedTestDevice("b", "62822")},
		func(r *http.Request) (oauth.HTTPPrincipal, error) {
			user, _, _ := r.BasicAuth()
			grant, ok := grants[user]
			if !ok {
				return oauth.HTTPPrincipal{}, errors.New("denied")
			}
			key := user
			if user == "same-read" || user == "same-send" {
				key = "same"
			}
			return oauth.HTTPPrincipal{Key: key, Subject: key, Grant: grant}, nil
		}, "Basic", nil)
	t.Cleanup(func() { require.NoError(t, h.Close(context.Background())) })
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv, send, devices, media.URI
}

func grantSession(t *testing.T, srv *httptest.Server, user, deviceID string) string {
	t.Helper()
	out, headers := nativeRPC(t, srv.Client(), srv.URL, user, "", deviceID, "initialize", map[string]any{
		"protocolVersion": "2025-11-25", "capabilities": map[string]any{},
		"clientInfo": map[string]any{"name": "grant-test", "version": "1"},
	})
	require.Nil(t, out["error"])
	return headers.Get("Mcp-Session-Id")
}

func grantRPC(t *testing.T, srv *httptest.Server, user, deviceID, method string, params any) string {
	t.Helper()
	out, _ := nativeRPC(t, srv.Client(), srv.URL, user, grantSession(t, srv, user, deviceID), deviceID, method, params)
	raw, err := json.Marshal(out)
	require.NoError(t, err)
	return string(raw)
}

func grantCall(t *testing.T, srv *httptest.Server, user, name string, args map[string]any) string {
	t.Helper()
	return grantRPC(t, srv, user, "", "tools/call", map[string]any{"name": name, "arguments": args})
}

func TestNativeGrantLimitsTools(t *testing.T) {
	srv, send, _, _ := grantFixture(t)
	text := map[string]any{"type": "text", "to": "62899", "phone": "62899", "message": "hi", "text": "hi"}
	// A tool with no granted action is hidden; a mixed tool refuses the action.
	assert.Contains(t, grantCall(t, srv, "read", "whatsapp_send", text), "tool not found")
	assert.Contains(t, grantCall(t, srv, "nothing", "whatsapp_events", map[string]any{}), "tool not found")
	assert.Contains(t, grantCall(t, srv, "read", "whatsapp_media", map[string]any{
		"action": "upload", "data_base64": "aGk=", "filename": "a.txt", "mime_type": "text/plain",
	}), "insufficient scope")
	assert.Zero(t, *send, "a refused call must not reach the send usecase")
	assert.NotContains(t, grantCall(t, srv, "full", "whatsapp_events", map[string]any{}), "insufficient scope")

	assert.NotContains(t, grantRPC(t, srv, "read", "", "tools/list", map[string]any{}), `"name":"whatsapp_send"`)
	assert.Contains(t, grantRPC(t, srv, "full", "", "tools/list", map[string]any{}), `"name":"whatsapp_send"`)

	// The stateless 2026-07-28 transport takes another path through the handler.
	out, _ := nativeRPC(t, srv.Client(), srv.URL, "send", "", "", "tools/call", map[string]any{
		"name": "whatsapp_media", "arguments": map[string]any{"action": "read", "media_id": "x"},
		"_meta": map[string]any{
			"io.modelcontextprotocol/protocolVersion":    "2026-07-28",
			"io.modelcontextprotocol/clientInfo":         map[string]any{"name": "grant-test", "version": "1"},
			"io.modelcontextprotocol/clientCapabilities": map[string]any{},
		},
	})
	raw, err := json.Marshal(out)
	require.NoError(t, err)
	assert.Contains(t, string(raw), "insufficient scope")
}

func TestNativeGrantLimitsDevices(t *testing.T) {
	srv, _, devices, mediaURI := grantFixture(t)
	assert.Contains(t, grantCall(t, srv, "all-on-a", "whatsapp_events", map[string]any{"device_id": "b"}), "not allowed")
	assert.NotContains(t, grantCall(t, srv, "all-on-a", "whatsapp_events", map[string]any{"device_id": "a"}), `"isError":true`)

	response := nativeRequest(t, srv.Client(), srv.URL, http.MethodPost, "all-on-a", "", "b", []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize"}`))
	_, _ = io.Copy(io.Discard, response.Body)
	require.NoError(t, response.Body.Close())
	assert.Equal(t, http.StatusForbidden, response.StatusCode)

	// Device a is the default. A grant for b must not fall back to it.
	assert.Contains(t, grantRPC(t, srv, "all-on-b", "", "resources/read", map[string]any{"uri": mediaURI}), `"error"`)
	assert.NotContains(t, grantCall(t, srv, "all-on-b", "whatsapp_events", map[string]any{"device_id": "b"}), `"isError":true`)

	list := grantCall(t, srv, "all-on-a", "whatsapp_app", map[string]any{"action": "list_devices"})
	assert.NotContains(t, list, `"isError":true`)
	assert.Contains(t, list, `"a"`)
	assert.NotContains(t, list, `"b"`)
	for _, action := range []string{"add_device", "remove_device"} {
		out := grantCall(t, srv, "all-on-a", "whatsapp_app", map[string]any{"action": action, "target_device_id": "b"})
		assert.Contains(t, out, "not allowed", action)
	}
	assert.Empty(t, devices.touched)
	grantCall(t, srv, "all-on-a", "whatsapp_app", map[string]any{"action": "remove_device", "target_device_id": "a"})
	assert.Equal(t, []string{"a"}, devices.touched)
}

func TestNativeGrantLimitsResourcesAndEvents(t *testing.T) {
	srv, _, _, mediaURI := grantFixture(t)
	for _, uri := range []string{"whatsapp://events", mediaURI} {
		params := map[string]any{"uri": uri}
		assert.Contains(t, grantRPC(t, srv, "send", "a", "resources/read", params), "insufficient scope", uri)
		assert.NotContains(t, grantRPC(t, srv, "read", "a", "resources/read", params), `"error"`, uri)
		assert.NotContains(t, grantRPC(t, srv, "full", "a", "resources/read", params), `"error"`, uri)
	}
	events := map[string]any{"uri": "whatsapp://events"}
	assert.Contains(t, grantRPC(t, srv, "send", "a", "resources/subscribe", events), "insufficient scope")
	assert.NotContains(t, grantRPC(t, srv, "read", "a", "resources/subscribe", events), `"error"`)
	assert.Contains(t, grantRPC(t, srv, "send", "a", "events/list", map[string]any{}), "insufficient scope")
	assert.NotContains(t, grantRPC(t, srv, "read", "a", "events/list", map[string]any{}), "insufficient scope")
}

func TestNativeSessionIsBoundToGrant(t *testing.T) {
	srv, _, _, _ := grantFixture(t)
	session := grantSession(t, srv, "same-read", "a")
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		response := nativeRequest(t, srv.Client(), srv.URL, method, "same-send", session, "a", []byte(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`))
		require.NoError(t, response.Body.Close())
		assert.Equal(t, http.StatusNotFound, response.StatusCode, method)
	}
}
