package cdp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/cainiaocome/docker-browser/src/internal/store"
	"github.com/cainiaocome/docker-browser/src/internal/wsproxy"
	"github.com/chromedp/cdproto/cdp"
	cdpjson "github.com/chromedp/cdproto/cdp/jsonv2"
	"github.com/chromedp/cdproto/input"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/target"
	"github.com/gorilla/websocket"
)

const (
	CDPTimeout    = 20 * time.Second
	MaxMessageLen = 32 * 1024 * 1024
)

type Caller interface {
	Call(ctx context.Context, method string, params map[string]interface{}, timeout time.Duration) (map[string]interface{}, error)
}

type Connection interface {
	Caller
	Close() error
}

type openConnectionFunc func(ctx context.Context, wsURL string) (Connection, error)

var openConnection openConnectionFunc = defaultOpenConnection

func defaultOpenConnection(ctx context.Context, wsURL string) (Connection, error) {
	conn, err := wsproxy.Dial(ctx, wsURL, MaxMessageLen)
	if err != nil {
		return nil, err
	}
	return &CdpConnection{wsURL: wsURL, conn: conn, timeout: CDPTimeout}, nil
}

var jsonGetFunc = jsonGet
var pageWSURLFunc = PageWSURL

func NormalizeCDPURL(rawURL, host string, port int) string {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		parsed = &url.URL{}
	}
	scheme := "wss"
	switch parsed.Scheme {
	case "ws", "http", "":
		scheme = "ws"
	}
	normalized := &url.URL{
		Scheme:   scheme,
		Host:     host + ":" + strconv.Itoa(port),
		Path:     parsed.Path,
		RawPath:  parsed.RawPath,
		RawQuery: parsed.RawQuery,
		Fragment: parsed.Fragment,
	}
	return normalized.String()
}

func sandboxHost(sandbox store.Sandbox) string {
	if sandbox.Host == nil {
		return ""
	}
	return *sandbox.Host
}

func CDPBaseURL(sandbox store.Sandbox, port int) string {
	return fmt.Sprintf("http://%s:%d", sandboxHost(sandbox), port)
}

func jsonGet(ctx context.Context, targetURL string, timeout time.Duration) (interface{}, error) {
	client := &http.Client{
		Timeout:   timeout,
		Transport: &http.Transport{Proxy: nil},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	var payload interface{}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, err
	}
	return payload, nil
}

func BrowserWSURL(ctx context.Context, sandbox store.Sandbox, cdpPort int) (string, error) {
	version, err := jsonGetFunc(ctx, CDPBaseURL(sandbox, cdpPort)+"/json/version", 4*time.Second)
	if err != nil {
		return "", err
	}
	payload, ok := version.(map[string]interface{})
	if !ok {
		return "", errors.New("browser did not report a CDP WebSocket URL")
	}
	wsURL, ok := payload["webSocketDebuggerUrl"].(string)
	if !ok || wsURL == "" {
		return "", errors.New("browser did not report a CDP WebSocket URL")
	}
	return NormalizeCDPURL(wsURL, sandboxHost(sandbox), cdpPort), nil
}

func pageTargets(ctx context.Context, sandbox store.Sandbox, cdpPort int) []map[string]interface{} {
	listing, err := jsonGetFunc(ctx, CDPBaseURL(sandbox, cdpPort)+"/json/list", 4*time.Second)
	if err != nil {
		return nil
	}
	items, ok := listing.([]interface{})
	if !ok {
		return nil
	}
	targets := make([]map[string]interface{}, 0)
	for _, item := range items {
		target, ok := item.(map[string]interface{})
		if !ok || target["type"] != "page" {
			continue
		}
		targets = append(targets, target)
	}
	return targets
}

func PageWSURL(ctx context.Context, sandbox store.Sandbox, cdpPort int) (string, error) {
	targets := pageTargets(ctx, sandbox, cdpPort)
	if len(targets) == 0 {
		browserURL, err := BrowserWSURL(ctx, sandbox, cdpPort)
		if err == nil {
			conn, openErr := openConnection(ctx, browserURL)
			if openErr != nil {
				err = openErr
			} else {
				_, callErr := callTyped(ctx, conn, 0, target.CreateTarget, target.CreateTargetParams{URL: "about:blank"})
				_ = conn.Close()
				err = callErr
			}
		}
		if err != nil {
			return "", fmt.Errorf("no browser page is open and a new one could not be created: %v", err)
		}
		targets = pageTargets(ctx, sandbox, cdpPort)
	}
	if len(targets) == 0 {
		return "", errors.New("no browser page is open")
	}
	targetInfo := targets[0]
	wsURL, ok := targetInfo["webSocketDebuggerUrl"].(string)
	if !ok || wsURL == "" {
		return "", errors.New("page target has no WebSocket debugger URL")
	}
	return NormalizeCDPURL(wsURL, sandboxHost(sandbox), cdpPort), nil
}

type CdpConnection struct {
	wsURL   string
	conn    *websocket.Conn
	counter int
	timeout time.Duration
}

func (c *CdpConnection) Close() error {
	if c.conn == nil {
		return nil
	}
	err := c.conn.Close()
	c.conn = nil
	return err
}

func (c *CdpConnection) Call(ctx context.Context, method string, params map[string]interface{}, timeout time.Duration) (map[string]interface{}, error) {
	if c.conn == nil {
		return nil, errors.New("CDP connection is not open")
	}
	if params == nil {
		params = map[string]interface{}{}
	}
	c.counter++
	id := c.counter
	message, err := json.Marshal(map[string]interface{}{
		"id":     id,
		"method": method,
		"params": params,
	})
	if err != nil {
		return nil, err
	}
	_ = c.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	if err := c.conn.WriteMessage(websocket.TextMessage, message); err != nil {
		return nil, fmt.Errorf("CDP connection closed: %w", err)
	}
	if timeout <= 0 {
		timeout = c.timeout
	}
	if timeout <= 0 {
		timeout = CDPTimeout
	}
	deadline := time.Now().Add(timeout)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	for {
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("CDP call timed out: %s", method)
		}
		_ = c.conn.SetReadDeadline(deadline)
		messageType, data, err := c.conn.ReadMessage()
		if err != nil {
			var netErr interface{ Timeout() bool }
			if errors.As(err, &netErr) && netErr.Timeout() {
				return nil, fmt.Errorf("CDP call timed out: %s", method)
			}
			if websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway, websocket.CloseNoStatusReceived) || strings.Contains(strings.ToLower(err.Error()), "close") {
				return nil, errors.New("CDP connection closed")
			}
			return nil, fmt.Errorf("CDP connection closed: %w", err)
		}
		if messageType != websocket.TextMessage && messageType != websocket.BinaryMessage {
			continue
		}
		var response map[string]interface{}
		if err := json.Unmarshal(data, &response); err != nil {
			continue
		}
		idValue, ok := response["id"]
		if !ok {
			continue
		}
		responseID, err := numericID(idValue)
		if err != nil || int(responseID) != id {
			continue
		}
		if errorValue, exists := response["error"]; exists {
			switch typed := errorValue.(type) {
			case map[string]interface{}:
				if message, ok := typed["message"].(string); ok {
					return nil, errors.New(message)
				}
				return nil, errors.New(fmt.Sprint(errorValue))
			case string:
				return nil, errors.New(typed)
			default:
				return nil, errors.New(fmt.Sprint(errorValue))
			}
		}
		if result, ok := response["result"].(map[string]interface{}); ok {
			return result, nil
		}
		return map[string]interface{}{}, nil
	}
}

func numericID(value interface{}) (float64, error) {
	switch typed := value.(type) {
	case float64:
		return typed, nil
	case json.Number:
		parsed, err := typed.Float64()
		return parsed, err
	case int:
		return float64(typed), nil
	default:
		return 0, errors.New("invalid id")
	}
}

// sessionAdapter adapts the map-based CDP connection to the typed cdproto
// Session interface. Helpers use cdproto command definitions, while raw
// commands continue to pass arbitrary JSON through the same connection.
type sessionAdapter struct {
	caller  Caller
	timeout time.Duration
}

func (s *sessionAdapter) Call(ctx context.Context, method string, params, result any) error {
	paramsMap, err := paramsToMap(params)
	if err != nil {
		return err
	}
	response, err := s.caller.Call(ctx, method, paramsMap, s.timeout)
	if err != nil {
		return err
	}
	if result == nil {
		return nil
	}
	encoded, err := json.Marshal(response)
	if err != nil {
		return err
	}
	return json.Unmarshal(encoded, result)
}

func (s *sessionAdapter) Subscribe(string) (<-chan cdpjson.Value, func()) {
	events := make(chan cdpjson.Value)
	close(events)
	return events, func() {}
}

func paramsToMap(params any) (map[string]interface{}, error) {
	if params == nil {
		return map[string]interface{}{}, nil
	}
	if typed, ok := params.(map[string]interface{}); ok {
		if typed == nil {
			return map[string]interface{}{}, nil
		}
		return typed, nil
	}
	encoded, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	var out map[string]interface{}
	if err := json.Unmarshal(encoded, &out); err != nil {
		return nil, err
	}
	if out == nil {
		out = map[string]interface{}{}
	}
	// Mouse wheel events require both delta fields; omitzero drops zero values.
	if mouse, ok := params.(input.DispatchMouseEventParams); ok && mouse.Type == input.DispatchMouseEventTypeMouseWheel {
		out["deltaX"] = mouse.DeltaX
		out["deltaY"] = mouse.DeltaY
	}
	return out, nil
}

func resultToMap(result any) (map[string]interface{}, error) {
	encoded, err := json.Marshal(result)
	if err != nil {
		return nil, err
	}
	var out map[string]interface{}
	if err := json.Unmarshal(encoded, &out); err != nil {
		return nil, err
	}
	if out == nil {
		out = map[string]interface{}{}
	}
	return out, nil
}

func callTyped[P, R any](ctx context.Context, caller Caller, timeout time.Duration, command cdp.Command[P, R], params P) (R, error) {
	return cdp.Call(ctx, &sessionAdapter{caller: caller, timeout: timeout}, command, params)
}

func Navigate(ctx context.Context, sandbox store.Sandbox, cdpPort int, targetURL string) (map[string]interface{}, error) {
	wsURL, err := pageWSURLFunc(ctx, sandbox, cdpPort)
	if err != nil {
		return nil, err
	}
	conn, err := openConnection(ctx, wsURL)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	result, err := callTyped(ctx, conn, 0, page.Navigate, page.NavigateParams{URL: targetURL})
	if err != nil {
		return nil, err
	}
	return resultToMap(result)
}

func PageScreenshot(ctx context.Context, sandbox store.Sandbox, cdpPort int, imageFormat string, quality int) ([]byte, error) {
	wsURL, err := pageWSURLFunc(ctx, sandbox, cdpPort)
	if err != nil {
		return nil, err
	}
	fromSurface := true
	params := page.CaptureScreenshotParams{
		Format:      page.CaptureScreenshotFormat(imageFormat),
		FromSurface: &fromSurface,
	}
	if imageFormat == "jpeg" {
		q := int64(quality)
		params.Quality = &q
	}
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		conn, err := openConnection(ctx, wsURL)
		if err != nil {
			return nil, err
		}
		result, callErr := callTyped(ctx, conn, 25*time.Second, page.CaptureScreenshot, params)
		_ = conn.Close()
		if callErr == nil {
			if len(result.Data) == 0 {
				return nil, errors.New("browser returned an empty screenshot")
			}
			return result.Data, nil
		}
		lastErr = callErr
		if !strings.Contains(strings.ToLower(callErr.Error()), "not attached to an active page") {
			return nil, callErr
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Duration(attempt+1) * 50 * time.Millisecond):
		}
	}
	return nil, lastErr
}

func RawCommand(ctx context.Context, sandbox store.Sandbox, cdpPort int, method string, params map[string]interface{}) (map[string]interface{}, error) {
	wsURL, err := pageWSURLFunc(ctx, sandbox, cdpPort)
	if err != nil {
		return nil, err
	}
	conn, err := openConnection(ctx, wsURL)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if params == nil {
		params = map[string]interface{}{}
	}
	return conn.Call(ctx, method, params, 0)
}

var specialKeys = map[string]struct {
	key  string
	code string
	vk   int64
}{
	"enter":      {"Enter", "Enter", 13},
	"return":     {"Enter", "Enter", 13},
	"tab":        {"Tab", "Tab", 9},
	"escape":     {"Escape", "Escape", 27},
	"esc":        {"Escape", "Escape", 27},
	"backspace":  {"Backspace", "Backspace", 8},
	"delete":     {"Delete", "Delete", 46},
	"arrowup":    {"ArrowUp", "ArrowUp", 38},
	"up":         {"ArrowUp", "ArrowUp", 38},
	"arrowdown":  {"ArrowDown", "ArrowDown", 40},
	"down":       {"ArrowDown", "ArrowDown", 40},
	"arrowleft":  {"ArrowLeft", "ArrowLeft", 37},
	"left":       {"ArrowLeft", "ArrowLeft", 37},
	"arrowright": {"ArrowRight", "ArrowRight", 39},
	"right":      {"ArrowRight", "ArrowRight", 39},
	"home":       {"Home", "Home", 36},
	"end":        {"End", "End", 35},
	"pageup":     {"PageUp", "PageUp", 33},
	"pagedown":   {"PageDown", "PageDown", 34},
	"space":      {" ", "Space", 32},
	" ":          {" ", "Space", 32},
}

var modifierBits = map[string]int{
	"alt":     1,
	"control": 2,
	"ctrl":    2,
	"meta":    4,
	"cmd":     4,
	"command": 4,
	"shift":   8,
}

var buttonBits = map[string]int64{"left": 1, "right": 2, "middle": 4}

func keyEventPayload(keySpec string) ([]input.DispatchKeyEventParams, error) {
	var parts []string
	if keySpec == " " {
		parts = []string{" "}
	} else {
		for _, part := range strings.Split(keySpec, "+") {
			part = strings.TrimSpace(part)
			if part != "" {
				parts = append(parts, part)
			}
		}
	}
	if len(parts) == 0 {
		return nil, errors.New("key action requires a key")
	}
	keyName := parts[len(parts)-1]
	modifiers := 0
	for _, modifier := range parts[:len(parts)-1] {
		bit, ok := modifierBits[strings.ToLower(modifier)]
		if !ok {
			return nil, fmt.Errorf("unsupported modifier %q", modifier)
		}
		modifiers |= bit
	}
	lookup := strings.ToLower(keyName)
	key := ""
	code := ""
	vk := int64(0)
	text := ""
	if special, ok := specialKeys[lookup]; ok {
		key = special.key
		code = special.code
		vk = special.vk
		if key == "Enter" {
			text = "\r"
		} else if key == " " {
			text = " "
		}
	} else if len([]rune(keyName)) == 1 {
		r := []rune(keyName)[0]
		key = keyName
		switch {
		case unicode.IsLetter(r):
			upper := unicode.ToUpper(r)
			code = "Key" + string(upper)
			vk = int64(upper)
			if modifiers&8 != 0 {
				key = string(upper)
			}
		case unicode.IsDigit(r):
			code = "Digit" + keyName
			vk = int64(r)
		default:
			code = ""
			vk = int64(r)
		}
		if modifiers&(1|2|4) != 0 {
			text = ""
		} else {
			text = key
		}
	} else {
		return nil, fmt.Errorf("unsupported key %q", keyName)
	}
	downType := input.DispatchKeyEventTypeRawKeyDown
	if modifiers != 0 || text != "" {
		downType = input.DispatchKeyEventTypeKeyDown
	}
	down := input.DispatchKeyEventParams{
		Type:                  downType,
		Key:                   key,
		Code:                  code,
		WindowsVirtualKeyCode: vk,
		NativeVirtualKeyCode:  vk,
		Modifiers:             int64(modifiers),
	}
	if text != "" {
		down.Text = text
		down.UnmodifiedText = text
	}
	up := input.DispatchKeyEventParams{
		Type:                  input.DispatchKeyEventTypeKeyUp,
		Key:                   key,
		Code:                  code,
		WindowsVirtualKeyCode: vk,
		NativeVirtualKeyCode:  vk,
		Modifiers:             int64(modifiers),
	}
	return []input.DispatchKeyEventParams{down, up}, nil
}

type Action struct {
	Type   string   `json:"type"`
	URL    *string  `json:"url"`
	X      *float64 `json:"x"`
	Y      *float64 `json:"y"`
	Text   *string  `json:"text"`
	Key    *string  `json:"key"`
	Button *string  `json:"button"`
	DeltaX *float64 `json:"delta_x"`
	DeltaY *float64 `json:"delta_y"`
	MS     *int     `json:"ms"`
}

func dispatchAction(ctx context.Context, conn Caller, action Action) error {
	actionType := strings.ToLower(action.Type)
	if actionType == "wait" {
		ms := 500
		if action.MS != nil {
			ms = *action.MS
		}
		if ms > 0 {
			select {
			case <-time.After(time.Duration(ms) * time.Millisecond):
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	}
	if actionType == "goto" || actionType == "navigate" {
		if action.URL == nil || *action.URL == "" {
			return errors.New("goto action requires url")
		}
		_, err := callTyped(ctx, conn, 0, page.Navigate, page.NavigateParams{URL: *action.URL})
		return err
	}
	if actionType == "reload" {
		_, err := callTyped(ctx, conn, 0, page.Reload, page.ReloadParams{})
		return err
	}
	if actionType == "click" {
		if action.X == nil || action.Y == nil {
			return errors.New("click action requires x and y")
		}
		buttonName := "left"
		if action.Button != nil && *action.Button != "" {
			buttonName = strings.ToLower(*action.Button)
		}
		buttons, ok := buttonBits[buttonName]
		if !ok {
			buttonName = "left"
			buttons = buttonBits["left"]
		}
		button := input.MouseButton(buttonName)
		x, y := *action.X, *action.Y
		if _, err := callTyped(ctx, conn, 0, input.DispatchMouseEvent, input.DispatchMouseEventParams{
			Type:   input.DispatchMouseEventTypeMouseMoved,
			X:      x,
			Y:      y,
			Button: input.MouseButtonNone,
		}); err != nil {
			return err
		}
		if _, err := callTyped(ctx, conn, 0, input.DispatchMouseEvent, input.DispatchMouseEventParams{
			Type:       input.DispatchMouseEventTypeMousePressed,
			X:          x,
			Y:          y,
			Button:     button,
			Buttons:    buttons,
			ClickCount: 1,
		}); err != nil {
			return err
		}
		_, err := callTyped(ctx, conn, 0, input.DispatchMouseEvent, input.DispatchMouseEventParams{
			Type:       input.DispatchMouseEventTypeMouseReleased,
			X:          x,
			Y:          y,
			Button:     button,
			ClickCount: 1,
		})
		return err
	}
	if actionType == "type" || actionType == "insert_text" {
		if action.Text == nil {
			return errors.New("type action requires text")
		}
		if *action.Text == "" {
			return nil
		}
		_, err := callTyped(ctx, conn, 0, input.InsertText, input.InsertTextParams{Text: *action.Text})
		return err
	}
	if actionType == "key" {
		if action.Key == nil || *action.Key == "" {
			return errors.New("key action requires key")
		}
		events, err := keyEventPayload(*action.Key)
		if err != nil {
			return err
		}
		for _, event := range events {
			if _, err := callTyped(ctx, conn, 0, input.DispatchKeyEvent, event); err != nil {
				return err
			}
		}
		return nil
	}
	if actionType == "scroll" {
		x := 100.0
		y := 100.0
		if action.X != nil {
			x = *action.X
		}
		if action.Y != nil {
			y = *action.Y
		}
		deltaX := 0.0
		if action.DeltaX != nil {
			deltaX = *action.DeltaX
		}
		deltaY := 500.0
		if action.DeltaY != nil {
			deltaY = *action.DeltaY
		}
		_, err := callTyped(ctx, conn, 0, input.DispatchMouseEvent, input.DispatchMouseEventParams{
			Type:   input.DispatchMouseEventTypeMouseWheel,
			X:      x,
			Y:      y,
			DeltaX: deltaX,
			DeltaY: deltaY,
		})
		return err
	}
	return fmt.Errorf("unsupported action type %q", action.Type)
}

type ActionsResult struct {
	OK       bool     `json:"ok"`
	Executed int      `json:"executed"`
	Errors   []string `json:"errors"`
}

func ExecuteActions(ctx context.Context, sandbox store.Sandbox, cdpPort int, actions []Action, continueOnError bool) (ActionsResult, error) {
	wsURL, err := pageWSURLFunc(ctx, sandbox, cdpPort)
	if err != nil {
		return ActionsResult{}, err
	}
	conn, err := openConnection(ctx, wsURL)
	if err != nil {
		return ActionsResult{}, err
	}
	defer conn.Close()
	executed := 0
	errs := make([]string, 0)
	for index, action := range actions {
		if err := dispatchAction(ctx, conn, action); err != nil {
			errs = append(errs, fmt.Sprintf("action %d (%s): %v", index, action.Type, err))
			if !continueOnError {
				break
			}
			continue
		}
		executed++
		actionType := strings.ToLower(action.Type)
		if index+1 < len(actions) && (actionType == "goto" || actionType == "navigate" || actionType == "reload") {
			// Reconnect after navigation so the next action starts on the new
			// document's CDP session rather than the old renderer.
			_ = conn.Close()
			nextURL, urlErr := pageWSURLFunc(ctx, sandbox, cdpPort)
			if urlErr != nil {
				errs = append(errs, fmt.Sprintf("action %d (%s): reconnect failed: %v", index, action.Type, urlErr))
				if !continueOnError {
					break
				}
				continue
			}
			nextConn, openErr := openConnection(ctx, nextURL)
			if openErr != nil {
				errs = append(errs, fmt.Sprintf("action %d (%s): reconnect failed: %v", index, action.Type, openErr))
				if !continueOnError {
					break
				}
				continue
			}
			conn = nextConn
		}
	}
	return ActionsResult{OK: len(errs) == 0, Executed: executed, Errors: errs}, nil
}
