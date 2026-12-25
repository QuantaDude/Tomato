package payments

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"testing"
	"time"
)

const testSecret = "whsec_unit_test"

// sign renders the provider's header for one body at one time.
func sign(secret string, at time.Time, body string) string {
	return fmt.Sprintf("t=%d,v1=%s", at.Unix(), digest(secret, at, body))
}

// digest is the HMAC the provider computes: SHA-256 over "<t>.<body>".
func digest(secret string, at time.Time, body string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	fmt.Fprintf(mac, "%d.%s", at.Unix(), body)
	return hex.EncodeToString(mac.Sum(nil))
}

func TestVerifySignatureAcceptsTheProvidersShape(t *testing.T) {
	service := NewService(nil, []byte(testSecret))
	body := `{"id":"e","type":"payment.succeeded","data":{"order_id":"o","amount":250.00}}`
	now := time.Now()

	if err := service.VerifySignature(sign(testSecret, now, body), []byte(body), now); err != nil {
		t.Fatalf("a correctly signed webhook was rejected: %v", err)
	}
	// either edge of the window, just inside, still counts
	if err := service.VerifySignature(
		sign(testSecret, now.Add(-ReplayWindow+time.Second), body), []byte(body), now); err != nil {
		t.Fatalf("a signature at the window edge was rejected: %v", err)
	}
	if err := service.VerifySignature(
		sign(testSecret, now.Add(ReplayWindow-time.Second), body), []byte(body), now); err != nil {
		t.Fatalf("a slightly future signature was rejected: %v", err)
	}
}

func TestVerifySignatureRejectsForgeriesAndStaleness(t *testing.T) {
	service := NewService(nil, []byte(testSecret))
	body := `{"id":"e","type":"payment.succeeded","data":{"order_id":"o","amount":250.00}}`
	now := time.Now()
	validDigest := digest(testSecret, now, body)

	cases := []struct {
		name   string
		header string
		body   string
	}{
		{"missing header", "", body},
		{"only the timestamp", fmt.Sprintf("t=%d", now.Unix()), body},
		{"only the digest", "v1=" + validDigest, body},
		{"wrong secret", sign("whsec_other", now, body), body},
		{"tampered body", sign(testSecret, now, body), body + " "},
		{"stale", sign(testSecret, now.Add(-ReplayWindow-time.Second), body), body},
		{"from the far future", sign(testSecret, now.Add(2*ReplayWindow), body), body},
		{"bad hex", fmt.Sprintf("t=%d,v1=zz", now.Unix()), body},
		{"short digest", fmt.Sprintf("t=%d,v1=abcd", now.Unix()), body},
		{"unknown component", sign(testSecret, now, body) + ",v2=whatever", body},
		{"repeated timestamp", fmt.Sprintf("t=%d,t=%d,v1=%s", now.Unix(), now.Unix(), validDigest), body},
		{"non-numeric time", "t=soon,v1=" + validDigest, body},
		{"missing equals", fmt.Sprintf("t%d", now.Unix()), body},
	}
	for _, tc := range cases {
		if err := service.VerifySignature(tc.header, []byte(tc.body), now); err == nil {
			t.Fatalf("%s: the signature was accepted", tc.name)
		}
	}
}

func TestVerifySignatureRejectsASingleNibblesDifference(t *testing.T) {
	// the comparison must not short-circuit on a matching prefix
	service := NewService(nil, []byte(testSecret))
	body := `{}`
	now := time.Now()
	real := digest(testSecret, now, body)
	flipped := "0"
	if real[len(real)-1] == '0' {
		flipped = "1"
	}
	forged := fmt.Sprintf("t=%d,v1=%s", now.Unix(), real[:len(real)-1]+flipped)
	if err := service.VerifySignature(forged, []byte(body), now); err == nil {
		t.Fatal("a digest differing only in the last nibble was accepted")
	}
}
