package httpapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type decodeTarget struct {
	A int `json:"a"`
}

// TestDecodeJSON covers the single-value contract of decodeJSON: one JSON
// object is accepted, and anything other than whitespace after it — a second
// value or plain junk — is rejected with the 400 validation envelope.
func TestDecodeJSON(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		body    string
		accept  bool
		wantA   int
		wantMsg string
	}{
		{"valid object", `{"a":41}`, true, 41, ""},
		{"empty body", ``, false, 0, "not valid JSON"},
		{"malformed json", `{"a":`, false, 0, "not valid JSON"},
		{"junk body", `nope`, false, 0, "not valid JSON"},
		{"two objects", `{"a":41}{"a":42}`, false, 0, "exactly one JSON value"},
		{"object then junk", `{"a":41} trailing`, false, 0, "exactly one JSON value"},
		{"object then number", `{"a":41} 12`, false, 0, "exactly one JSON value"},
		{"object then whitespace", "{\"a\":41}\n\t ", true, 41, ""},
	} {
		request := httptest.NewRequest(http.MethodPost, "/api/x", strings.NewReader(tc.body))
		recorder := httptest.NewRecorder()
		var target decodeTarget
		accepted := decodeJSON(recorder, request, &target)

		if accepted != tc.accept {
			t.Fatalf("%s: accepted = %v, want %v", tc.name, accepted, tc.accept)
		}
		if tc.accept {
			if target.A != tc.wantA {
				t.Fatalf("%s: target = %+v, want a = %d", tc.name, target, tc.wantA)
			}
			continue
		}
		if recorder.Code != http.StatusBadRequest {
			t.Fatalf("%s: status = %d, want 400 (%s)", tc.name, recorder.Code, recorder.Body.String())
		}
		if body := decodeErrorEnvelope(t, recorder); body.Code != "validation_failed" {
			t.Fatalf("%s: code = %q, want validation_failed", tc.name, body.Code)
		} else if !strings.Contains(body.Message, tc.wantMsg) {
			t.Fatalf("%s: message = %q, want it to mention %q", tc.name, body.Message, tc.wantMsg)
		}
	}
}

// The 1 MiB size limit still applies after the trailing-value fix.
func TestDecodeJSONKeepsSizeLimit(t *testing.T) {
	t.Parallel()
	big := `{"a":41}` + strings.Repeat(" ", maxBodyBytes)
	request := httptest.NewRequest(http.MethodPost, "/api/x", strings.NewReader(big))
	recorder := httptest.NewRecorder()
	var target decodeTarget
	if decodeJSON(recorder, request, &target) {
		t.Fatal("an oversized body was accepted")
	}
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (%s)", recorder.Code, recorder.Body.String())
	}
	if body := decodeErrorEnvelope(t, recorder); body.Code != "validation_failed" {
		t.Fatalf("code = %q, want validation_failed", body.Code)
	}
}
