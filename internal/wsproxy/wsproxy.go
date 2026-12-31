package wsproxy

import (
	"context"
	"log"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

const DefaultMaxSize = 32 * 1024 * 1024

// Dial opens an upstream WebSocket, ignoring HTTP proxy environment variables
// just like the previous controller did.
func Dial(ctx context.Context, url string, maxSize int64) (*websocket.Conn, error) {
	if maxSize <= 0 {
		maxSize = DefaultMaxSize
	}
	dialer := websocket.Dialer{
		HandshakeTimeout: 10 * time.Second,
		Proxy:            nil,
		ReadBufferSize:   4096,
		WriteBufferSize:  4096,
	}
	conn, resp, err := dialer.DialContext(ctx, url, nil)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		return nil, err
	}
	conn.SetReadLimit(maxSize)
	return conn, nil
}

func closeClientWithCode(conn *websocket.Conn, code int, reason string) {
	if conn == nil {
		return
	}
	_ = conn.WriteControl(
		websocket.CloseMessage,
		websocket.FormatCloseMessage(code, reason),
		time.Now().Add(2*time.Second),
	)
	_ = conn.Close()
}

// Proxy relays frames between an accepted client connection and an upstream
// WebSocket URL until either side closes.
func Proxy(client *websocket.Conn, upstreamURL string, maxSize int64) {
	if maxSize <= 0 {
		maxSize = DefaultMaxSize
	}
	client.SetReadLimit(maxSize)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	upstream, err := Dial(ctx, upstreamURL, maxSize)
	cancel()
	if err != nil {
		log.Printf("Upstream WebSocket connection failed (%s): %v", upstreamURL, err)
		closeClientWithCode(client, 1011, "upstream unavailable")
		return
	}
	defer upstream.Close()
	defer client.Close()

	var once sync.Once
	done := make(chan error, 2)
	closeBoth := func() {
		once.Do(func() {
			_ = upstream.Close()
			_ = client.Close()
		})
	}
	relay := func(dst, src *websocket.Conn) {
		for {
			messageType, data, err := src.ReadMessage()
			if err != nil {
				done <- err
				return
			}
			if err := dst.WriteMessage(messageType, data); err != nil {
				done <- err
				return
			}
		}
	}
	go relay(upstream, client)
	go relay(client, upstream)

	firstErr := <-done
	// If the upstream sent a normal/close frame, tell the client politely
	// before tearing down both sides.
	if websocket.IsCloseError(firstErr, websocket.CloseNormalClosure, websocket.CloseGoingAway, websocket.CloseNoStatusReceived) {
		_ = client.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(2*time.Second))
	}
	closeBoth()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
	}
}
