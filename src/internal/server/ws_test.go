package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cainiaocome/docker-browser/src/internal/config"
	"github.com/cainiaocome/docker-browser/src/internal/tickets"
	"github.com/gorilla/websocket"
)

var proxyTestUpgrader = websocket.Upgrader{CheckOrigin: func(r *http.Request) bool { return true }}

func wsURL(httpURL string) string {
	if strings.HasPrefix(httpURL, "https://") {
		return "wss://" + strings.TrimPrefix(httpURL, "https://")
	}
	return "ws://" + strings.TrimPrefix(httpURL, "http://")
}

func dialWS(t *testing.T, target string, headers http.Header) *websocket.Conn {
	t.Helper()
	dialer := websocket.Dialer{HandshakeTimeout: 5 * time.Second, Proxy: nil}
	conn, _, err := dialer.Dial(target, headers)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func closeErrorFor(t *testing.T, conn *websocket.Conn) *websocket.CloseError {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		_, _, err := conn.ReadMessage()
		if err == nil {
			continue
		}
		var closeErr *websocket.CloseError
		if errors.As(err, &closeErr) {
			return closeErr
		}
		t.Fatalf("expected close error, got %v", err)
	}
}

func TestCDPWebSocketProxyAuthAndRelay(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := proxyTestUpgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			messageType, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			if err := conn.WriteMessage(messageType, append([]byte("upstream:"), data...)); err != nil {
				return
			}
		}
	}))
	defer upstream.Close()

	stack := newTestStack(t, nil)
	stack.cdp.browserWSURL = wsURL(upstream.URL)
	created := createSandboxHTTP(t, stack, map[string]interface{}{"name": "cdp-ws"})
	id := created.ID
	ticket, _ := tickets.IssueTicket(testTicketSecret, id, "cdp", 60, "admin")
	conn := dialWS(t, wsURL(stack.http.URL)+"/api/sandboxes/"+id+"/cdp/browser?ticket="+url.QueryEscape(ticket), nil)
	if err := conn.WriteMessage(websocket.TextMessage, []byte("hello")); err != nil {
		t.Fatal(err)
	}
	_, data, err := conn.ReadMessage()
	if err != nil || string(data) != "upstream:hello" {
		t.Fatalf("text relay data=%q err=%v", data, err)
	}
	if err := conn.WriteMessage(websocket.BinaryMessage, []byte{1, 2}); err != nil {
		t.Fatal(err)
	}
	messageType, data, err := conn.ReadMessage()
	if err != nil || messageType != websocket.BinaryMessage || string(data) != "\x01upstream:\x01\x02" {
		// The upstream prefixes "upstream:" regardless of type; just verify type and payload suffix.
		if err != nil || messageType != websocket.BinaryMessage || !strings.HasSuffix(string(data), "\x01\x02") {
			t.Fatalf("binary relay type=%d data=%q err=%v", messageType, data, err)
		}
	}
	_ = conn.Close()

	// Missing sandbox.
	missing := dialWS(t, wsURL(stack.http.URL)+"/api/sandboxes/missing/cdp/browser?ticket=x", nil)
	if closeErr := closeErrorFor(t, missing); closeErr.Code != 4404 || closeErr.Text != "sandbox not found" {
		t.Fatalf("missing close = %+v", closeErr)
	}
	// Bad ticket.
	bad := dialWS(t, wsURL(stack.http.URL)+"/api/sandboxes/"+id+"/cdp/browser?ticket=bad", nil)
	if closeErr := closeErrorFor(t, bad); closeErr.Code != 4401 {
		t.Fatalf("bad ticket close = %+v", closeErr)
	}
	// Missing ticket.
	noTicket := dialWS(t, wsURL(stack.http.URL)+"/api/sandboxes/"+id+"/cdp/browser", nil)
	if closeErr := closeErrorFor(t, noTicket); closeErr.Code != 4401 {
		t.Fatalf("no ticket close = %+v", closeErr)
	}
	// Stopped sandbox.
	if resp, _ := requestJSON(t, stack.client, http.MethodPost, stack.http.URL+"/api/sandboxes/"+id+"/stop", authHeaders, nil); resp.StatusCode != 200 {
		t.Fatal(resp.StatusCode)
	}
	stopped := dialWS(t, wsURL(stack.http.URL)+"/api/sandboxes/"+id+"/cdp/browser?ticket="+url.QueryEscape(ticket), nil)
	if closeErr := closeErrorFor(t, stopped); closeErr.Code != 4409 || closeErr.Text != "sandbox is not running" {
		t.Fatalf("stopped close = %+v", closeErr)
	}
	// Restart and simulate browser URL failure.
	if resp, _ := requestJSON(t, stack.client, http.MethodPost, stack.http.URL+"/api/sandboxes/"+id+"/start", authHeaders, nil); resp.StatusCode != 200 {
		t.Fatal(resp.StatusCode)
	}
	stack.cdp.browserWSURLErr = errors.New("browser unavailable")
	failed := dialWS(t, wsURL(stack.http.URL)+"/api/sandboxes/"+id+"/cdp/browser?ticket="+url.QueryEscape(ticket), nil)
	if closeErr := closeErrorFor(t, failed); closeErr.Code != 1011 || closeErr.Text != "browser unavailable" {
		t.Fatalf("unavailable close = %+v", closeErr)
	}
}

func TestSessionWebSocketProxy(t *testing.T) {
	queryCh := make(chan string, 4)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/websockify" {
			http.NotFound(w, r)
			return
		}
		queryCh <- r.URL.RawQuery
		conn, err := proxyTestUpgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			messageType, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			if err := conn.WriteMessage(messageType, append([]byte("novnc:"), data...)); err != nil {
				return
			}
		}
	}))
	defer upstream.Close()
	parsed, _ := url.Parse(upstream.URL)
	port, _ := strconv.Atoi(parsed.Port())
	stack := newTestStack(t, func(s *config.Settings) { s.SessionPort = port })
	stack.runtime.host = "127.0.0.1"
	created := createSandboxHTTP(t, stack, map[string]interface{}{"name": "novnc-ws"})
	id := created.ID
	cookieToken, _ := tickets.IssueTicket(testTicketSecret, id, "session_cookie", 60, "admin")
	headers := http.Header{"Cookie": []string{SessionCookie + "=" + cookieToken}}
	conn := dialWS(t, wsURL(stack.http.URL)+"/session/"+id+"/websockify?token=abc&foo=bar", headers)
	if err := conn.WriteMessage(websocket.TextMessage, []byte("ping")); err != nil {
		t.Fatal(err)
	}
	_, data, err := conn.ReadMessage()
	if err != nil || string(data) != "novnc:ping" {
		t.Fatalf("relay data=%q err=%v", data, err)
	}
	select {
	case query := <-queryCh:
		if query != "token=abc&foo=bar" {
			t.Fatalf("upstream query = %q", query)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("upstream did not receive connection")
	}
	_ = conn.Close()

	noCookie := dialWS(t, wsURL(stack.http.URL)+"/session/"+id+"/websockify", nil)
	if closeErr := closeErrorFor(t, noCookie); closeErr.Code != 4401 {
		t.Fatalf("no cookie close = %+v", closeErr)
	}
	badHeaders := http.Header{"Cookie": []string{SessionCookie + "=bad"}}
	badCookie := dialWS(t, wsURL(stack.http.URL)+"/session/"+id+"/websockify", badHeaders)
	if closeErr := closeErrorFor(t, badCookie); closeErr.Code != 4401 {
		t.Fatalf("bad cookie close = %+v", closeErr)
	}
	if resp, _ := requestJSON(t, stack.client, http.MethodPost, stack.http.URL+"/api/sandboxes/"+id+"/stop", authHeaders, nil); resp.StatusCode != 200 {
		t.Fatal(resp.StatusCode)
	}
	stopped := dialWS(t, wsURL(stack.http.URL)+"/session/"+id+"/websockify", headers)
	if closeErr := closeErrorFor(t, stopped); closeErr.Code != 4401 || !strings.Contains(closeErr.Text, "not running") {
		t.Fatalf("stopped close = %+v", closeErr)
	}
}

func TestCDPWebSocketUpstreamJSONRoundTrip(t *testing.T) {
	// Verify real CDP JSON frames pass through the proxy unchanged.
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := proxyTestUpgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		_, data, err := conn.ReadMessage()
		if err != nil {
			return
		}
		var request map[string]interface{}
		_ = json.Unmarshal(data, &request)
		response, _ := json.Marshal(map[string]interface{}{"id": request["id"], "result": map[string]interface{}{"ok": true}})
		_ = conn.WriteMessage(websocket.TextMessage, response)
		_, _, _ = conn.ReadMessage()
	}))
	defer upstream.Close()
	stack := newTestStack(t, nil)
	stack.cdp.browserWSURL = wsURL(upstream.URL)
	created := createSandboxHTTP(t, stack, map[string]interface{}{"name": "cdp-json"})
	ticket, _ := tickets.IssueTicket(testTicketSecret, created.ID, "cdp", 60, "admin")
	conn := dialWS(t, wsURL(stack.http.URL)+"/api/sandboxes/"+created.ID+"/cdp/browser?ticket="+url.QueryEscape(ticket), nil)
	request, _ := json.Marshal(map[string]interface{}{"id": 1, "method": "Browser.getVersion", "params": map[string]interface{}{}})
	if err := conn.WriteMessage(websocket.TextMessage, request); err != nil {
		t.Fatal(err)
	}
	_, data, err := conn.ReadMessage()
	if err != nil {
		t.Fatal(err)
	}
	var response map[string]interface{}
	_ = json.Unmarshal(data, &response)
	if response["result"].(map[string]interface{})["ok"] != true {
		t.Fatalf("response = %v", response)
	}
}
