package wsproxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

var testUpgrader = websocket.Upgrader{CheckOrigin: func(r *http.Request) bool { return true }}

func dialTest(t *testing.T, url string) *websocket.Conn {
	t.Helper()
	dialer := websocket.Dialer{HandshakeTimeout: 3 * time.Second, Proxy: nil}
	conn, _, err := dialer.Dial(url, nil)
	if err != nil {
		t.Fatal(err)
	}
	return conn
}

func TestProxyRelaysClientAndUpstreamMessages(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := testUpgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			messageType, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			if messageType == websocket.TextMessage {
				if err := conn.WriteMessage(websocket.TextMessage, []byte("echo:"+string(data))); err != nil {
					return
				}
			} else {
				if err := conn.WriteMessage(websocket.BinaryMessage, append([]byte{0x01}, data...)); err != nil {
					return
				}
			}
		}
	}))
	defer upstream.Close()

	proxyDone := make(chan struct{})
	proxyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := testUpgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		Proxy(conn, "ws"+strings.TrimPrefix(upstream.URL, "http"), 32*1024*1024)
		close(proxyDone)
	}))
	defer proxyServer.Close()

	client := dialTest(t, "ws"+strings.TrimPrefix(proxyServer.URL, "http"))
	defer client.Close()
	if err := client.WriteMessage(websocket.TextMessage, []byte("hello")); err != nil {
		t.Fatal(err)
	}
	messageType, data, err := client.ReadMessage()
	if err != nil {
		t.Fatal(err)
	}
	if messageType != websocket.TextMessage || string(data) != "echo:hello" {
		t.Fatalf("got type=%d data=%q", messageType, data)
	}
	if err := client.WriteMessage(websocket.BinaryMessage, []byte{1, 2, 3}); err != nil {
		t.Fatal(err)
	}
	messageType, data, err = client.ReadMessage()
	if err != nil {
		t.Fatal(err)
	}
	if messageType != websocket.BinaryMessage || string(data) != "\x01\x01\x02\x03" {
		t.Fatalf("got type=%d data=%q", messageType, data)
	}
	_ = client.Close()
	select {
	case <-proxyDone:
	case <-time.After(3 * time.Second):
		t.Fatal("proxy did not finish after client close")
	}
}

func TestProxyUpstreamConnectionFailureClosesClient1011(t *testing.T) {
	done := make(chan struct{})
	proxyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := testUpgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		Proxy(conn, "ws://127.0.0.1:1/not-there", 32*1024*1024)
		close(done)
	}))
	defer proxyServer.Close()

	client := dialTest(t, "ws"+strings.TrimPrefix(proxyServer.URL, "http"))
	defer client.Close()
	_, _, err := client.ReadMessage()
	if err == nil {
		t.Fatal("expected close error")
	}
	var closeErr *websocket.CloseError
	if !websocket.IsCloseError(err, 1011) && !asCloseError(err, &closeErr) {
		t.Fatalf("expected close error 1011, got %v", err)
	}
	if closeErr != nil && !strings.Contains(closeErr.Text, "upstream unavailable") {
		t.Fatalf("close reason = %q", closeErr.Text)
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("proxy did not finish after upstream failure")
	}
}

func asCloseError(err error, target **websocket.CloseError) bool {
	if closeErr, ok := err.(*websocket.CloseError); ok {
		*target = closeErr
		return true
	}
	return false
}

func TestProxyPropagatesUpstreamClose(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := testUpgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, "bye"), time.Now().Add(time.Second))
		_ = conn.Close()
	}))
	defer upstream.Close()

	done := make(chan struct{})
	proxyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := testUpgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		Proxy(conn, "ws"+strings.TrimPrefix(upstream.URL, "http"), 32*1024*1024)
		close(done)
	}))
	defer proxyServer.Close()

	client := dialTest(t, "ws"+strings.TrimPrefix(proxyServer.URL, "http"))
	defer client.Close()
	for {
		_, _, err := client.ReadMessage()
		if err != nil {
			break
		}
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("proxy did not finish after upstream close")
	}
}

func TestDialIgnoresProxyEnvironment(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := testUpgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.WriteMessage(websocket.TextMessage, []byte("ok"))
		_, _, _ = conn.ReadMessage()
	}))
	defer server.Close()
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	conn, err := Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), 1024)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_, data, err := conn.ReadMessage()
	if err != nil || string(data) != "ok" {
		t.Fatalf("data=%q err=%v", data, err)
	}

}
