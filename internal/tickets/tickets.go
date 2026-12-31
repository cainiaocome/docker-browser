package tickets

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// InvalidTicket is returned when a signed ticket or cookie is invalid.
type InvalidTicket struct {
	Message string
}

func (e *InvalidTicket) Error() string {
	return e.Message
}

var nowFunc = time.Now

func b64encode(data []byte) string {
	return base64.RawURLEncoding.EncodeToString(data)
}

func b64decode(data string) ([]byte, error) {
	if decoded, err := base64.RawURLEncoding.DecodeString(data); err == nil {
		return decoded, nil
	}
	padding := strings.Repeat("=", (4-len(data)%4)%4)
	// Python's urlsafe_b64decode accepts padding; try it for compatibility.
	decoded, err := base64.URLEncoding.DecodeString(data + padding)
	if err != nil {
		return nil, err
	}
	return decoded, nil
}

func signature(secret string, payload []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(payload)
	return hex.EncodeToString(mac.Sum(nil))
}

func randomJTI() string {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf)
}

// IssueTicket creates an HMAC-signed ticket compatible with the previous
// Python implementation's token format.
func IssueTicket(secret, sandboxID, ticketKind string, ttlSec int, subject string) (string, int64) {
	if subject == "" {
		subject = "admin"
	}
	if ttlSec < 1 {
		ttlSec = 1
	}
	iat := nowFunc().Unix()
	expiresAt := iat + int64(ttlSec)
	payload := map[string]interface{}{
		"sid":  sandboxID,
		"kind": ticketKind,
		"sub":  subject,
		"iat":  iat,
		"exp":  expiresAt,
		"jti":  randomJTI(),
	}
	raw, _ := json.Marshal(payload)
	token := b64encode(raw) + "." + signature(secret, raw)
	return token, expiresAt
}

// VerifyTicket validates a ticket's signature, scope, sandbox, and expiry.
func VerifyTicket(secret, token, sandboxID, ticketKind string) (map[string]interface{}, error) {
	if token == "" || !strings.Contains(token, ".") {
		return nil, &InvalidTicket{Message: "missing or malformed ticket"}
	}
	parts := strings.SplitN(token, ".", 2)
	raw, err := b64decode(parts[0])
	if err != nil {
		return nil, &InvalidTicket{Message: "malformed ticket encoding"}
	}
	expected := signature(secret, raw)
	if !hmac.Equal([]byte(parts[1]), []byte(expected)) {
		return nil, &InvalidTicket{Message: "invalid ticket signature"}
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber()
	var payload map[string]interface{}
	if err := dec.Decode(&payload); err != nil || payload == nil {
		return nil, &InvalidTicket{Message: "malformed ticket payload"}
	}
	if sid, _ := payload["sid"].(string); sid != sandboxID {
		return nil, &InvalidTicket{Message: "ticket does not belong to this sandbox"}
	}
	if kind, _ := payload["kind"].(string); kind != ticketKind {
		return nil, &InvalidTicket{Message: "ticket has the wrong scope"}
	}
	expValue, ok := payload["exp"].(json.Number)
	expiresAt, expErr := expValue.Int64()
	nowSeconds := float64(nowFunc().UnixNano()) / 1e9
	if !ok || expErr != nil || nowSeconds > float64(expiresAt) {
		return nil, &InvalidTicket{Message: "ticket expired"}
	}
	payload["exp"] = expiresAt
	if iatValue, ok := payload["iat"].(json.Number); ok {
		if iat, err := iatValue.Int64(); err == nil {
			payload["iat"] = iat
		}
	}
	return payload, nil
}

// ErrInvalidTicket is a helper for callers that want to detect invalid tickets.
func IsInvalidTicket(err error) bool {
	var invalid *InvalidTicket
	return errors.As(err, &invalid)
}
