package cdp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cainiaocome/docker-browser/src/internal/store"
	"github.com/chromedp/cdproto/input"
	"github.com/gorilla/websocket"
)

func testSandbox(host string, port int) store.Sandbox {
	return store.Sandbox{ID: "sb_1", Host: &host, CDPPort: port}
}

func serverPort(t *testing.T, server *httptest.Server) int {
	t.Helper()
	parsed, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(parsed.Port())
	if err != nil {
		t.Fatal(err)
	}
	return port
}

func TestNormalizeCDPURL(t *testing.T) {
	cases := []struct{ in, want string }{
		{"http://127.0.0.1:9222/devtools/page/ABC?x=1#frag", "ws://sandbox:9223/devtools/page/ABC?x=1#frag"},
		{"ws://127.0.0.1:9222/devtools/browser/ID", "ws://sandbox:9223/devtools/browser/ID"},
		{"https://old.example/ws", "wss://sandbox:9223/ws"},
		{"", "ws://sandbox:9223"},
	}
	for _, tc := range cases {
		if got := NormalizeCDPURL(tc.in, "sandbox", 9223); got != tc.want {
			t.Errorf("NormalizeCDPURL(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	if got := CDPBaseURL(testSandbox("172.18.0.5", 9223), 9223); got != "http://172.18.0.5:9223" {
		t.Fatalf("CDPBaseURL = %q", got)
	}
}

func TestBrowserWSURL(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/json/version" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"webSocketDebuggerUrl": "ws://127.0.0.1:9222/devtools/browser/ABC"})
	}))
	defer server.Close()
	sandbox := testSandbox("127.0.0.1", serverPort(t, server))
	result, err := BrowserWSURL(context.Background(), sandbox, serverPort(t, server))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(result, "ws://127.0.0.1:") || !strings.HasSuffix(result, "/devtools/browser/ABC") {
		t.Fatalf("result = %q", result)
	}

	// Missing WS URL and non-object payloads.
	oldGet := jsonGetFunc
	t.Cleanup(func() { jsonGetFunc = oldGet })
	jsonGetFunc = func(ctx context.Context, targetURL string, timeout time.Duration) (interface{}, error) {
		return map[string]interface{}{}, nil
	}
	if _, err := BrowserWSURL(context.Background(), sandbox, 9223); err == nil || !strings.Contains(err.Error(), "did not report") {
		t.Fatalf("expected missing URL error, got %v", err)
	}
	jsonGetFunc = func(ctx context.Context, targetURL string, timeout time.Duration) (interface{}, error) {
		return []interface{}{}, nil
	}
	if _, err := BrowserWSURL(context.Background(), sandbox, 9223); err == nil || !strings.Contains(err.Error(), "did not report") {
		t.Fatalf("expected non-object error, got %v", err)
	}
}

func TestPageTargetsFiltersType(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/json/list" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode([]interface{}{
			map[string]interface{}{"id": "p1", "type": "page"},
			map[string]interface{}{"id": "w1", "type": "worker"},
			"bad",
			nil,
		})
	}))
	defer server.Close()
	sandbox := testSandbox("127.0.0.1", serverPort(t, server))
	targets := pageTargets(context.Background(), sandbox, serverPort(t, server))
	if len(targets) != 1 || targets[0]["id"] != "p1" {
		t.Fatalf("targets = %#v", targets)
	}
	oldGet := jsonGetFunc
	t.Cleanup(func() { jsonGetFunc = oldGet })
	jsonGetFunc = func(ctx context.Context, targetURL string, timeout time.Duration) (interface{}, error) {
		return map[string]interface{}{"type": "page"}, nil
	}
	if got := pageTargets(context.Background(), sandbox, serverPort(t, server)); len(got) != 0 {
		t.Fatalf("non-list targets = %#v", got)
	}
}

func TestPageWSURLUsesExistingTarget(t *testing.T) {
	oldGet := jsonGetFunc
	t.Cleanup(func() { jsonGetFunc = oldGet })
	jsonGetFunc = func(ctx context.Context, targetURL string, timeout time.Duration) (interface{}, error) {
		return []interface{}{map[string]interface{}{
			"id": "p1", "type": "page", "webSocketDebuggerUrl": "ws://127.0.0.1:9222/devtools/page/p1",
		}}, nil
	}
	result, err := PageWSURL(context.Background(), testSandbox("172.18.0.5", 9223), 9223)
	if err != nil {
		t.Fatal(err)
	}
	if result != "ws://172.18.0.5:9223/devtools/page/p1" {
		t.Fatalf("result = %q", result)
	}
}

type fakeConnection struct {
	mu    sync.Mutex
	calls []fakeCall
	err   error
}

type fakeCall struct {
	method  string
	params  map[string]interface{}
	timeout time.Duration
}

func (f *fakeConnection) Call(ctx context.Context, method string, params map[string]interface{}, timeout time.Duration) (map[string]interface{}, error) {
	f.mu.Lock()
	f.calls = append(f.calls, fakeCall{method: method, params: params, timeout: timeout})
	f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	return map[string]interface{}{"method": method}, nil
}

func (f *fakeConnection) Close() error { return nil }

func TestPageWSURLCreatesTargetWhenNoneOpen(t *testing.T) {
	oldGet := jsonGetFunc
	oldOpen := openConnection
	t.Cleanup(func() {
		jsonGetFunc = oldGet
		openConnection = oldOpen
	})
	created := false
	jsonGetFunc = func(ctx context.Context, targetURL string, timeout time.Duration) (interface{}, error) {
		if strings.HasSuffix(targetURL, "/json/version") {
			return map[string]interface{}{"webSocketDebuggerUrl": "ws://127.0.0.1:9222/devtools/browser/browser1"}, nil
		}
		if !created {
			return []interface{}{}, nil
		}
		return []interface{}{map[string]interface{}{
			"id": "p2", "type": "page", "webSocketDebuggerUrl": "ws://127.0.0.1:9222/devtools/page/p2",
		}}, nil
	}
	conn := &fakeConnection{}
	openConnection = func(ctx context.Context, wsURL string) (Connection, error) {
		if wsURL != "ws://172.18.0.5:9223/devtools/browser/browser1" {
			t.Fatalf("browser ws url = %q", wsURL)
		}
		return &callbackConnection{inner: conn, onCreate: func() { created = true }}, nil
	}
	result, err := PageWSURL(context.Background(), testSandbox("172.18.0.5", 9223), 9223)
	if err != nil {
		t.Fatal(err)
	}
	if result != "ws://172.18.0.5:9223/devtools/page/p2" {
		t.Fatalf("result = %q", result)
	}
	found := false
	for _, call := range conn.calls {
		if call.method == "Target.createTarget" && call.params["url"] == "about:blank" {
			found = true
		}
	}
	if !found {
		t.Fatalf("createTarget not called: %#v", conn.calls)
	}
}

type callbackConnection struct {
	inner    Connection
	onCreate func()
}

func (c *callbackConnection) Call(ctx context.Context, method string, params map[string]interface{}, timeout time.Duration) (map[string]interface{}, error) {
	if c.onCreate != nil {
		c.onCreate()
	}
	return c.inner.Call(ctx, method, params, timeout)
}

func (c *callbackConnection) Close() error { return nil }

func TestPageWSURLErrors(t *testing.T) {
	oldGet := jsonGetFunc
	oldOpen := openConnection
	t.Cleanup(func() {
		jsonGetFunc = oldGet
		openConnection = oldOpen
	})
	jsonGetFunc = func(ctx context.Context, targetURL string, timeout time.Duration) (interface{}, error) {
		return []interface{}{}, nil
	}
	openConnection = func(ctx context.Context, wsURL string) (Connection, error) {
		return nil, errors.New("browser down")
	}
	if _, err := PageWSURL(context.Background(), testSandbox("172.18.0.5", 9223), 9223); err == nil || !strings.Contains(err.Error(), "no browser page is open and a new one could not be created") {
		t.Fatalf("expected create error, got %v", err)
	}

	// Good browser connection, but no page appears after creating one.
	jsonGetFunc = func(ctx context.Context, targetURL string, timeout time.Duration) (interface{}, error) {
		if strings.HasSuffix(targetURL, "/json/version") {
			return map[string]interface{}{"webSocketDebuggerUrl": "ws://127.0.0.1:9222/devtools/browser/browser1"}, nil
		}
		return []interface{}{}, nil
	}
	openConnection = func(ctx context.Context, wsURL string) (Connection, error) {
		return &fakeConnection{}, nil
	}
	if _, err := PageWSURL(context.Background(), testSandbox("172.18.0.5", 9223), 9223); err == nil || err.Error() != "no browser page is open" {
		t.Fatalf("expected no page error, got %v", err)
	}

	jsonGetFunc = func(ctx context.Context, targetURL string, timeout time.Duration) (interface{}, error) {
		return []interface{}{map[string]interface{}{"id": "p1", "type": "page"}}, nil
	}
	if _, err := PageWSURL(context.Background(), testSandbox("172.18.0.5", 9223), 9223); err == nil || !strings.Contains(err.Error(), "no WebSocket debugger URL") {
		t.Fatalf("expected missing ws error, got %v", err)
	}
}

var wsTestUpgrader = websocket.Upgrader{CheckOrigin: func(r *http.Request) bool { return true }}

func TestCdpConnectionLifecycleAndCall(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := wsTestUpgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var request map[string]interface{}
			_ = json.Unmarshal(data, &request)
			id := int(request["id"].(float64))
			method := request["method"].(string)
			switch method {
			case "Bad.method":
				_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"id":`+strconv.Itoa(id)+`,"error":{"message":"bad command"}}`))
			case "Plain.error":
				_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"id":`+strconv.Itoa(id)+`,"error":"plain error"}`))
			case "WithEvents":
				_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"method":"event","params":{}}`))
				_ = conn.WriteMessage(websocket.TextMessage, []byte(`not-json`))
				_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"id":`+strconv.Itoa(id)+`,"result":{"ok":true}}`))
			default:
				response, _ := json.Marshal(map[string]interface{}{"id": id, "result": map[string]interface{}{"ok": true}})
				_ = conn.WriteMessage(websocket.TextMessage, response)
			}
		}
	}))
	defer server.Close()
	ctx := context.Background()
	connIface, err := defaultOpenConnection(ctx, "ws"+strings.TrimPrefix(server.URL, "http"))
	if err != nil {
		t.Fatal(err)
	}
	conn := connIface.(*CdpConnection)
	defer conn.Close()
	result, err := conn.Call(ctx, "WithEvents", map[string]interface{}{"x": 1}, duration(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if result["ok"] != true {
		t.Fatalf("result = %#v", result)
	}
	if conn.counter != 1 {
		t.Fatalf("counter = %d", conn.counter)
	}
	if _, err := conn.Call(ctx, "Bad.method", nil, 0); err == nil || err.Error() != "bad command" {
		t.Fatalf("bad method error = %v", err)
	}
	_ = conn.Close()
	if _, err := conn.Call(ctx, "Page.enable", nil, 0); err == nil || !strings.Contains(err.Error(), "not open") {
		t.Fatalf("closed connection error = %v", err)
	}
}

func duration(d time.Duration) time.Duration { return d }

func TestCdpConnectionCallErrors(t *testing.T) {
	ctx := context.Background()
	// Error response with matching id and plain string error.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := wsTestUpgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		_, data, err := conn.ReadMessage()
		if err != nil {
			return
		}
		var req map[string]interface{}
		_ = json.Unmarshal(data, &req)
		id := int(req["id"].(float64))
		if req["method"] == "Page.enable" {
			_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"id":`+strconv.Itoa(id)+`,"error":{"message":"bad command"}}`))
		} else {
			_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"id":`+strconv.Itoa(id)+`,"error":"plain error"}`))
		}
		_, _, _ = conn.ReadMessage()
	}))
	defer server.Close()
	connIface, err := defaultOpenConnection(ctx, "ws"+strings.TrimPrefix(server.URL, "http"))
	if err != nil {
		t.Fatal(err)
	}
	conn := connIface.(*CdpConnection)
	if _, err := conn.Call(ctx, "Page.enable", nil, 0); err == nil || err.Error() != "bad command" {
		t.Fatalf("error = %v", err)
	}
	_ = conn.Close()
	connIface, _ = defaultOpenConnection(ctx, "ws"+strings.TrimPrefix(server.URL, "http"))
	conn = connIface.(*CdpConnection)
	if _, err := conn.Call(ctx, "Plain.error", nil, 0); err == nil || err.Error() != "plain error" {
		t.Fatalf("error = %v", err)
	}
	_ = conn.Close()

	// Timeout when the server never responds.
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := wsTestUpgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		_, _, _ = conn.ReadMessage()
		time.Sleep(200 * time.Millisecond)
	}))
	defer slow.Close()
	connIface, _ = defaultOpenConnection(ctx, "ws"+strings.TrimPrefix(slow.URL, "http"))
	conn = connIface.(*CdpConnection)
	if _, err := conn.Call(ctx, "Page.enable", nil, 20*time.Millisecond); err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("timeout error = %v", err)
	}
	_ = conn.Close()

	// Closing the upstream while reading yields a closed error.
	closed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := wsTestUpgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		_, _, _ = conn.ReadMessage()
		_ = conn.Close()
	}))
	defer closed.Close()
	connIface, _ = defaultOpenConnection(ctx, "ws"+strings.TrimPrefix(closed.URL, "http"))
	conn = connIface.(*CdpConnection)
	if _, err := conn.Call(ctx, "Page.enable", nil, time.Second); err == nil || !strings.Contains(err.Error(), "closed") {
		t.Fatalf("closed error = %v", err)
	}
	_ = conn.Close()
}

func TestKeyEventPayloads(t *testing.T) {
	enter, err := keyEventPayload("Enter")
	if err != nil {
		t.Fatal(err)
	}
	if enter[0].Type != input.DispatchKeyEventTypeKeyDown || enter[0].Key != "Enter" || enter[0].Code != "Enter" ||
		enter[0].WindowsVirtualKeyCode != 13 || enter[0].Text != "\r" || enter[1].Type != input.DispatchKeyEventTypeKeyUp {
		t.Fatalf("enter = %#v", enter)
	}
	space, _ := keyEventPayload(" ")
	if space[0].Key != " " || space[0].Code != "Space" || space[0].Text != " " {
		t.Fatalf("space = %#v", space)
	}
	letter, _ := keyEventPayload("a")
	if letter[0].Key != "a" || letter[0].Code != "KeyA" || letter[0].WindowsVirtualKeyCode != int64('A') || letter[0].Text != "a" || letter[0].Type != input.DispatchKeyEventTypeKeyDown {
		t.Fatalf("letter = %#v", letter)
	}
	shifted, _ := keyEventPayload("Shift+a")
	if shifted[0].Key != "A" || shifted[0].Text != "A" || shifted[0].Modifiers != 8 {
		t.Fatalf("shifted = %#v", shifted)
	}
	combo, _ := keyEventPayload("Control+Shift+A")
	if combo[0].Modifiers != 10 || combo[0].Key != "A" || combo[0].Type != input.DispatchKeyEventTypeKeyDown {
		t.Fatalf("combo = %#v", combo)
	}
	if combo[0].Text != "" {
		t.Fatalf("modified combo should not contain text: %#v", combo[0])
	}
	digit, _ := keyEventPayload("5")
	if digit[0].Code != "Digit5" || digit[0].WindowsVirtualKeyCode != int64('5') {
		t.Fatalf("digit = %#v", digit)
	}
	symbol, _ := keyEventPayload("!")
	if symbol[0].Code != "" || symbol[0].WindowsVirtualKeyCode != int64('!') || symbol[0].Text != "!" {
		t.Fatalf("symbol = %#v", symbol)
	}
	arrow, _ := keyEventPayload("ArrowDown")
	if arrow[0].Type != input.DispatchKeyEventTypeRawKeyDown || arrow[0].Key != "ArrowDown" {
		t.Fatalf("arrow = %#v", arrow)
	}
	for _, bad := range []string{"", "++", "Control+", "NotAKey", "Hyper+a"} {
		if _, err := keyEventPayload(bad); err == nil {
			t.Errorf("expected error for %q", bad)
		}
	}
}

type recordingConnection struct {
	mu     sync.Mutex
	calls  []fakeCall
	failOn map[string]error
}

func (r *recordingConnection) Call(ctx context.Context, method string, params map[string]interface{}, timeout time.Duration) (map[string]interface{}, error) {
	r.mu.Lock()
	r.calls = append(r.calls, fakeCall{method: method, params: params, timeout: timeout})
	err := r.failOn[method]
	r.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if method == "Page.navigate" {
		return map[string]interface{}{"frameId": "frame-1"}, nil
	}
	return map[string]interface{}{"method": method}, nil
}

func (r *recordingConnection) Close() error { return nil }

func floatPtr(v float64) *float64    { return &v }
func stringPointer(v string) *string { return &v }
func intPointer(v int) *int          { return &v }

func TestDispatchActions(t *testing.T) {
	ctx := context.Background()
	conn := &recordingConnection{}
	if err := dispatchAction(ctx, conn, Action{Type: "wait", MS: intPointer(0)}); err != nil {
		t.Fatal(err)
	}
	if len(conn.calls) != 0 {
		t.Fatalf("wait calls = %#v", conn.calls)
	}
	if err := dispatchAction(ctx, conn, Action{Type: "goto", URL: stringPointer("https://example.org")}); err != nil {
		t.Fatal(err)
	}
	if last := conn.calls[len(conn.calls)-1]; last.method != "Page.navigate" || last.params["url"] != "https://example.org" {
		t.Fatalf("goto call = %#v", last)
	}
	if err := dispatchAction(ctx, conn, Action{Type: "navigate", URL: stringPointer("https://two.example")}); err != nil {
		t.Fatal(err)
	}
	if err := dispatchAction(ctx, conn, Action{Type: "reload"}); err != nil {
		t.Fatal(err)
	}
	if last := conn.calls[len(conn.calls)-1]; last.method != "Page.reload" || len(last.params) != 0 {
		t.Fatalf("reload call = %#v", last)
	}
	if err := dispatchAction(ctx, conn, Action{Type: "click", X: floatPtr(10), Y: floatPtr(20)}); err != nil {
		t.Fatal(err)
	}
	lastThree := conn.calls[len(conn.calls)-3:]
	if lastThree[0].params["type"] != "mouseMoved" || lastThree[1].params["button"] != "left" || lastThree[1].params["buttons"] != float64(1) || lastThree[2].params["type"] != "mouseReleased" {
		t.Fatalf("click calls = %#v", lastThree)
	}
	if err := dispatchAction(ctx, conn, Action{Type: "click", X: floatPtr(1), Y: floatPtr(2), Button: stringPointer("weird")}); err != nil {
		t.Fatal(err)
	}
	if conn.calls[len(conn.calls)-2].params["button"] != "left" {
		t.Fatalf("weird button should fall back: %#v", conn.calls[len(conn.calls)-2])
	}
	if err := dispatchAction(ctx, conn, Action{Type: "click", X: floatPtr(1), Y: floatPtr(2), Button: stringPointer("RIGHT")}); err != nil {
		t.Fatal(err)
	}
	if conn.calls[len(conn.calls)-2].params["button"] != "right" || conn.calls[len(conn.calls)-2].params["buttons"] != float64(2) {
		t.Fatalf("right click = %#v", conn.calls[len(conn.calls)-2])
	}
	if err := dispatchAction(ctx, conn, Action{Type: "type", Text: stringPointer("hello")}); err != nil {
		t.Fatal(err)
	}
	if last := conn.calls[len(conn.calls)-1]; last.method != "Input.insertText" || last.params["text"] != "hello" {
		t.Fatalf("type call = %#v", last)
	}
	before := len(conn.calls)
	if err := dispatchAction(ctx, conn, Action{Type: "type", Text: stringPointer("")}); err != nil {
		t.Fatal(err)
	}
	if len(conn.calls) != before {
		t.Fatal("empty type should not call CDP")
	}
	if err := dispatchAction(ctx, conn, Action{Type: "key", Key: stringPointer("Enter")}); err != nil {
		t.Fatal(err)
	}
	if conn.calls[len(conn.calls)-2].params["type"] != "keyDown" || conn.calls[len(conn.calls)-1].params["type"] != "keyUp" {
		t.Fatalf("key calls = %#v", conn.calls[len(conn.calls)-2:])
	}
	if err := dispatchAction(ctx, conn, Action{Type: "scroll"}); err != nil {
		t.Fatal(err)
	}
	last := conn.calls[len(conn.calls)-1]
	if last.method != "Input.dispatchMouseEvent" || last.params["type"] != "mouseWheel" || last.params["x"] != 100.0 || last.params["y"] != 100.0 || last.params["deltaX"] != 0.0 || last.params["deltaY"] != 500.0 {
		t.Fatalf("scroll default = %#v", last)
	}
	if err := dispatchAction(ctx, conn, Action{Type: "scroll", X: floatPtr(5), Y: floatPtr(6), DeltaX: floatPtr(-1), DeltaY: floatPtr(-2)}); err != nil {
		t.Fatal(err)
	}
	last = conn.calls[len(conn.calls)-1]
	if last.params["x"] != 5.0 || last.params["deltaX"] != -1.0 || last.params["deltaY"] != -2.0 {
		t.Fatalf("scroll custom = %#v", last)
	}
	for _, action := range []Action{
		{Type: "goto"},
		{Type: "click", X: floatPtr(1)},
		{Type: "type"},
		{Type: "key"},
		{Type: "unknown"},
	} {
		if err := dispatchAction(ctx, conn, action); err == nil {
			t.Errorf("expected dispatch error for %#v", action)
		}
	}
}

func TestExecuteActionsSuccessAndContinueOnError(t *testing.T) {
	oldPageWS := pageWSURLFunc
	oldOpen := openConnection
	t.Cleanup(func() {
		pageWSURLFunc = oldPageWS
		openConnection = oldOpen
	})
	pageWSURLFunc = func(ctx context.Context, sandbox store.Sandbox, cdpPort int) (string, error) {
		return "ws://page", nil
	}
	var connections []*recordingConnection
	openConnection = func(ctx context.Context, wsURL string) (Connection, error) {
		conn := &recordingConnection{}
		connections = append(connections, conn)
		return conn, nil
	}
	sandbox := testSandbox("172.18.0.5", 9223)
	result, err := ExecuteActions(context.Background(), sandbox, 9223, []Action{
		{Type: "goto", URL: stringPointer("https://example.org")},
		{Type: "reload"},
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	if !result.OK || result.Executed != 2 || len(result.Errors) != 0 {
		t.Fatalf("result = %+v", result)
	}
	if len(connections) != 2 || len(connections[0].calls) != 1 || connections[0].calls[0].method != "Page.navigate" ||
		len(connections[1].calls) != 1 || connections[1].calls[0].method != "Page.reload" {
		t.Fatalf("connections = %#v", connections)
	}

	failing := []Action{
		{Type: "click", X: floatPtr(1)},
		{Type: "reload"},
		{Type: "type", Text: stringPointer("ok")},
	}
	stopped, err := ExecuteActions(context.Background(), sandbox, 9223, failing, false)
	if err != nil {
		t.Fatal(err)
	}
	if stopped.OK || stopped.Executed != 0 || len(stopped.Errors) != 1 || !strings.Contains(stopped.Errors[0], "action 0 (click)") {
		t.Fatalf("stopped = %+v", stopped)
	}
	if len(connections[len(connections)-1].calls) != 0 {
		t.Fatal("stopped action should not call CDP")
	}
	continued, err := ExecuteActions(context.Background(), sandbox, 9223, failing, true)
	if err != nil {
		t.Fatal(err)
	}
	if continued.OK || continued.Executed != 2 || len(continued.Errors) != 1 {
		t.Fatalf("continued = %+v", continued)
	}
	reloadCalls := connections[len(connections)-2].calls
	typeCalls := connections[len(connections)-1].calls
	if len(reloadCalls) != 1 || reloadCalls[0].method != "Page.reload" ||
		len(typeCalls) != 1 || typeCalls[0].method != "Input.insertText" {
		t.Fatalf("continued calls: reload=%#v type=%#v", reloadCalls, typeCalls)
	}
}

func TestNavigateScreenshotAndRawCommand(t *testing.T) {
	oldPageWS := pageWSURLFunc
	oldOpen := openConnection
	t.Cleanup(func() {
		pageWSURLFunc = oldPageWS
		openConnection = oldOpen
	})
	pageWSURLFunc = func(ctx context.Context, sandbox store.Sandbox, cdpPort int) (string, error) {
		return "ws://172.18.0.5:9223/devtools/page/p1", nil
	}
	conn := &recordingConnection{}
	openConnection = func(ctx context.Context, wsURL string) (Connection, error) {
		return &scriptedConnection{inner: conn, screenshotData: base64.StdEncoding.EncodeToString([]byte("png-bytes"))}, nil
	}
	sandbox := testSandbox("172.18.0.5", 9223)
	result, err := Navigate(context.Background(), sandbox, 9223, "https://example.org")
	if err != nil {
		t.Fatal(err)
	}
	if result["frameId"] != "frame-1" {
		t.Fatalf("result = %#v", result)
	}
	last := conn.calls[len(conn.calls)-1]
	if last.method != "Page.navigate" || last.params["url"] != "https://example.org" {
		t.Fatalf("navigate call = %#v", last)
	}
	png, err := PageScreenshot(context.Background(), sandbox, 9223, "png", 80)
	if err != nil {
		t.Fatal(err)
	}
	if string(png) != "png-bytes" {
		t.Fatalf("png = %q", png)
	}
	last = conn.calls[len(conn.calls)-1]
	if last.method != "Page.captureScreenshot" || last.params["format"] != "png" || last.params["fromSurface"] != true || last.timeout != 25*time.Second {
		t.Fatalf("screenshot call = %#v", last)
	}
	if _, ok := last.params["quality"]; ok {
		t.Fatal("png screenshot should not include quality")
	}
	if _, err := PageScreenshot(context.Background(), sandbox, 9223, "jpeg", 55); err != nil {
		t.Fatal(err)
	}
	last = conn.calls[len(conn.calls)-1]
	if last.params["format"] != "jpeg" || last.params["quality"] != float64(55) {
		t.Fatalf("jpeg params = %#v", last.params)
	}
	raw, err := RawCommand(context.Background(), sandbox, 9223, "Runtime.evaluate", map[string]interface{}{"expression": "1"})
	if err != nil {
		t.Fatal(err)
	}
	if raw["method"] != "Runtime.evaluate" {
		t.Fatalf("raw = %#v", raw)
	}
	if _, err := RawCommand(context.Background(), sandbox, 9223, "Page.enable", nil); err != nil {
		t.Fatal(err)
	}
	last = conn.calls[len(conn.calls)-1]
	if len(last.params) != 0 {
		t.Fatalf("nil params = %#v", last.params)
	}
}

type scriptedConnection struct {
	inner          *recordingConnection
	screenshotData string
}

func (s *scriptedConnection) Call(ctx context.Context, method string, params map[string]interface{}, timeout time.Duration) (map[string]interface{}, error) {
	if method == "Page.captureScreenshot" {
		s.inner.mu.Lock()
		s.inner.calls = append(s.inner.calls, fakeCall{method: method, params: params, timeout: timeout})
		s.inner.mu.Unlock()
		return map[string]interface{}{"data": s.screenshotData}, nil
	}
	return s.inner.Call(ctx, method, params, timeout)
}

func (s *scriptedConnection) Close() error { return nil }

type flakyScreenshotConnection struct {
	calls *int
}

func (f *flakyScreenshotConnection) Call(ctx context.Context, method string, params map[string]interface{}, timeout time.Duration) (map[string]interface{}, error) {
	*f.calls++
	if *f.calls == 1 {
		return nil, errors.New("Not attached to an active page")
	}
	if method == "Page.captureScreenshot" {
		return map[string]interface{}{"data": base64.StdEncoding.EncodeToString([]byte("retried-png"))}, nil
	}
	return map[string]interface{}{}, nil
}

func (f *flakyScreenshotConnection) Close() error { return nil }

func TestPageScreenshotRetriesTransientAttachError(t *testing.T) {
	oldPageWS := pageWSURLFunc
	oldOpen := openConnection
	t.Cleanup(func() {
		pageWSURLFunc = oldPageWS
		openConnection = oldOpen
	})
	pageWSURLFunc = func(ctx context.Context, sandbox store.Sandbox, cdpPort int) (string, error) {
		return "ws://page", nil
	}
	calls := 0
	opens := 0
	openConnection = func(ctx context.Context, wsURL string) (Connection, error) {
		opens++
		return &flakyScreenshotConnection{calls: &calls}, nil
	}
	png, err := PageScreenshot(context.Background(), testSandbox("172.18.0.5", 9223), 9223, "png", 80)
	if err != nil {
		t.Fatal(err)
	}
	if string(png) != "retried-png" || calls != 2 || opens != 2 {
		t.Fatalf("png=%q calls=%d opens=%d", png, calls, opens)
	}
}

func TestPageScreenshotRejectsEmptyData(t *testing.T) {
	oldPageWS := pageWSURLFunc
	oldOpen := openConnection
	t.Cleanup(func() {
		pageWSURLFunc = oldPageWS
		openConnection = oldOpen
	})
	pageWSURLFunc = func(ctx context.Context, sandbox store.Sandbox, cdpPort int) (string, error) {
		return "ws://page", nil
	}
	openConnection = func(ctx context.Context, wsURL string) (Connection, error) {
		return &scriptedConnection{inner: &recordingConnection{}, screenshotData: ""}, nil
	}
	if _, err := PageScreenshot(context.Background(), testSandbox("172.18.0.5", 9223), 9223, "png", 80); err == nil || !strings.Contains(err.Error(), "empty screenshot") {
		t.Fatalf("expected empty screenshot error, got %v", err)
	}
}
