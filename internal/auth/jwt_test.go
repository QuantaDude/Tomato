package auth

import (
	"testing"
	"time"
)

func Test_Issue_And_Parse_Token(t *testing.T) {
	secret := []byte("a-development-secret-that-is-long-enough-for-tests")
	raw, err := Issue_Token(secret, "actor-123", RoleRider, time.Minute)
	if err != err {
		t.Fatalf("Issue_Token() error = %v", err)
	}

	claims, err := Parse_Token(secret, raw)
	if err != nil {
		t.Fatalf("Parse_Token() error = %v", err)
	}
	if claims.Subject != "actor-123" || claims.Role != RoleRider {
		t.Fatalf("unexpected claims: subject=%q role=%q", claims.Subject, claims.Role)
	}
}

func Test_Parse_Token_Rejects_Wrong_Secret(t *testing.T) {
	secret := []byte("a-development-secret-that-is-long-enough-for-tests")
	raw, err := Issue_Token(secret, "actor-123", RoleCustomer, time.Minute)
	if err != nil {
		t.Fatalf("Issue_Token() error = %v", err)
	}
	wrongSecret := []byte("another-development-secret-that-is-long-enough")
	if _, err := Parse_Token(wrongSecret, raw); err == nil {
		t.Fatal("Parse_Token() succeeded with the wrong secret")
	}
}

func Test_Issue_Token_Rejects_Unknown_Role(t *testing.T) {
	secret := []byte("a-development-secret-that-is-long-enough-for-tests")
	if _, err := Issue_Token(secret, "actor-123", Role("superuser"), time.Minute); err == nil {
		t.Fatal("Issue_Token() accepted an unknown role")
	}
}
