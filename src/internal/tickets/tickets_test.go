package tickets

import (
	"strings"
	"testing"
	"time"
)

const testSecret = "test-ticket-secret-0123456789"

func setNow(t *testing.T, now time.Time) {
	t.Helper()
	old := nowFunc
	nowFunc = func() time.Time { return now }
	t.Cleanup(func() { nowFunc = old })
}

func TestIssueAndVerifyRoundtrip(t *testing.T) {
	setNow(t, time.Unix(1000, 0))
	token, expiresAt := IssueTicket(testSecret, "sb_1234", "cdp", 120, "tester")
	if strings.Count(token, ".") != 1 {
		t.Fatalf("token = %q", token)
	}
	payload, err := VerifyTicket(testSecret, token, "sb_1234", "cdp")
	if err != nil {
		t.Fatal(err)
	}
	if payload["sid"] != "sb_1234" || payload["kind"] != "cdp" || payload["sub"] != "tester" {
		t.Fatalf("payload = %#v", payload)
	}
	if expiresAt != 1120 {
		t.Fatalf("expiresAt = %d", expiresAt)
	}
	if payload["exp"].(int64) != expiresAt {
		t.Fatalf("exp = %v", payload["exp"])
	}
	if len(payload["jti"].(string)) != 16 {
		t.Fatalf("jti = %v", payload["jti"])
	}
}

func TestDefaultSubjectAndMinimumTTL(t *testing.T) {
	setNow(t, time.Unix(1000, 0))
	token, expiresAt := IssueTicket(testSecret, "sb_1", "session", 0, "")
	if expiresAt != 1001 {
		t.Fatalf("expiresAt = %d", expiresAt)
	}
	payload, err := VerifyTicket(testSecret, token, "sb_1", "session")
	if err != nil {
		t.Fatal(err)
	}
	if payload["sub"] != "admin" {
		t.Fatalf("subject = %v", payload["sub"])
	}
	_, expiresAt2 := IssueTicket(testSecret, "sb_1", "session", -100, "")
	if expiresAt2 != 1001 {
		t.Fatalf("expiresAt2 = %d", expiresAt2)
	}
	second, _ := IssueTicket(testSecret, "sb_1", "session", 0, "")
	if token == second {
		t.Fatal("expected unique tokens")
	}
}

func TestTicketsAreUnique(t *testing.T) {
	first, _ := IssueTicket(testSecret, "sb_1", "cdp", 60, "admin")
	second, _ := IssueTicket(testSecret, "sb_1", "cdp", 60, "admin")
	if first == second {
		t.Fatal("expected unique tickets")
	}
}

func TestVerifyTicketTimeBoundary(t *testing.T) {
	base := time.Unix(1000, 0)
	setNow(t, base)
	token, expiresAt := IssueTicket(testSecret, "sb_1", "cdp", 10, "admin")
	if expiresAt != 1010 {
		t.Fatalf("expiresAt = %d", expiresAt)
	}
	setNow(t, time.Unix(1010, 0))
	if _, err := VerifyTicket(testSecret, token, "sb_1", "cdp"); err != nil {
		t.Fatalf("at boundary: %v", err)
	}
	setNow(t, time.Unix(1010, 100_000_000)) // 1010.1
	if _, err := VerifyTicket(testSecret, token, "sb_1", "cdp"); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("expected expiry at 1010.1, got %v", err)
	}
}

func TestVerifyRejectsMissingOrMalformedTokens(t *testing.T) {
	for _, token := range []string{"", "abc", ".", "a.b.c"} {
		if _, err := VerifyTicket(testSecret, token, "sb_1", "cdp"); err == nil {
			t.Errorf("expected rejection for %q", token)
		}
	}
}

func TestVerifyRejectsTamperedPayload(t *testing.T) {
	token, _ := IssueTicket(testSecret, "sb_1", "cdp", 60, "admin")
	parts := strings.SplitN(token, ".", 2)
	last := parts[0][len(parts[0])-1]
	replacement := "A"
	if last == 'A' {
		replacement = "B"
	}
	tampered := parts[0][:len(parts[0])-1] + replacement + "." + parts[1]
	if _, err := VerifyTicket(testSecret, tampered, "sb_1", "cdp"); err == nil {
		t.Fatal("expected tampered payload rejection")
	}
}

func TestVerifyRejectsWrongSignature(t *testing.T) {
	token, _ := IssueTicket(testSecret, "sb_1", "cdp", 60, "admin")
	parts := strings.SplitN(token, ".", 2)
	first := "0"
	if parts[1][0] == '0' {
		first = "1"
	}
	wrong := first + parts[1][1:]
	if _, err := VerifyTicket(testSecret, parts[0]+"."+wrong, "sb_1", "cdp"); err == nil || !strings.Contains(err.Error(), "signature") {
		t.Fatalf("expected signature error, got %v", err)
	}
}

func TestVerifyRejectsWrongScopeAndSandbox(t *testing.T) {
	token, _ := IssueTicket(testSecret, "sb_1", "cdp", 60, "admin")
	if _, err := VerifyTicket(testSecret, token, "sb_2", "cdp"); err == nil || !strings.Contains(err.Error(), "sandbox") {
		t.Fatalf("expected sandbox error, got %v", err)
	}
	if _, err := VerifyTicket(testSecret, token, "sb_1", "session"); err == nil || !strings.Contains(err.Error(), "scope") {
		t.Fatalf("expected scope error, got %v", err)
	}
}

func TestVerifyRejectsMalformedSignedPayloads(t *testing.T) {
	raw := []byte("not-json")
	token := b64encode(raw) + "." + signature(testSecret, raw)
	if _, err := VerifyTicket(testSecret, token, "sb_1", "cdp"); err == nil || !strings.Contains(err.Error(), "payload") {
		t.Fatalf("expected payload error, got %v", err)
	}
	raw = []byte(`{"sid":"sb_1","kind":"cdp","exp":"tomorrow"}`)
	token = b64encode(raw) + "." + signature(testSecret, raw)
	if _, err := VerifyTicket(testSecret, token, "sb_1", "cdp"); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("expected expired error, got %v", err)
	}
}

func TestVerifyRejectsInvalidBase64(t *testing.T) {
	if _, err := VerifyTicket(testSecret, "A.deadbeef", "sb_1", "cdp"); err == nil || !strings.Contains(err.Error(), "encoding") {
		t.Fatalf("expected encoding error, got %v", err)
	}
	if _, err := VerifyTicket(testSecret, "!!!!.deadbeef", "sb_1", "cdp"); err == nil {
		t.Fatal("expected invalid base64 rejection")
	}
}

func TestBase64HelpersRoundtrip(t *testing.T) {
	for _, length := range []int{0, 1, 2, 3, 4, 5, 31, 32, 33} {
		data := make([]byte, length)
		for i := range data {
			data[i] = byte(i)
		}
		encoded := b64encode(data)
		if strings.Contains(encoded, "=") {
			t.Errorf("encoded contains padding: %q", encoded)
		}
		decoded, err := b64decode(encoded)
		if err != nil {
			t.Fatal(err)
		}
		if string(decoded) != string(data) {
			t.Errorf("roundtrip mismatch for length %d", length)
		}
	}
}
