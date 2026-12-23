package auth

import (
	"testing"
	"time"
)

const testSecret = "a-development-secret-that-is-long-enough-for-tests"

func TestIssueAndParseToken(t *testing.T) {
	t.Parallel()
	raw, err := IssueToken([]byte(testSecret), "actor-123", RoleRider, time.Minute)
	if err != nil {
		t.Fatalf("IssueToken() error = %v", err)
	}

	claims, err := ParseToken([]byte(testSecret), raw)
	if err != nil {
		t.Fatalf("ParseToken() error = %v", err)
	}
	if claims.Subject != "actor-123" || claims.Role != RoleRider {
		t.Fatalf("unexpected claims: subject=%q role=%q", claims.Subject, claims.Role)
	}
}

func TestParseTokenRejectsWrongSecret(t *testing.T) {
	t.Parallel()
	raw, err := IssueToken([]byte(testSecret), "actor-123", RoleCustomer, time.Minute)
	if err != nil {
		t.Fatalf("IssueToken() error = %v", err)
	}
	wrongSecret := "another-development-secret-that-is-long-enough"
	if _, err := ParseToken([]byte(wrongSecret), raw); err == nil {
		t.Fatal("ParseToken() succeeded with the wrong secret")
	}
}

func TestIssueTokenRejectsUnknownRole(t *testing.T) {
	t.Parallel()
	if _, err := IssueToken([]byte(testSecret), "actor-123", Role("superuser"), time.Minute); err == nil {
		t.Fatal("IssueToken() accepted an unknown role")
	}
}

func TestParseTokenRejectsShortSecret(t *testing.T) {
	t.Parallel()
	raw, err := IssueToken([]byte(testSecret), "actor-123", RoleCustomer, time.Minute)
	if err != nil {
		t.Fatalf("IssueToken() error = %v", err)
	}
	if _, err := ParseToken([]byte("short-secret"), raw); err == nil {
		t.Fatal("ParseToken() accepted a secret shorter than 32 bytes")
	}
}
