package auth

import (
	"errors"
	"fmt"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

type Role string

const (
	RoleCustomer   Role = "customer"
	RoleRestaurant Role = "restaurant"
	RoleRider      Role = "rider"
	RoleAdmin      Role = "admin"
)

const issuer = "tomato"

type Claims struct {
	Role Role `json:"role"`
	jwt.RegisteredClaims
}

func Issue_Token(secret []byte, subject string, role Role, ttl time.Duration) (string, error) {
	if len(secret) < 32 {
		return "", errors.New("JWT secret must be at least 32 bytes")
	}
	if subject == "" {
		return "", errors.New("JWT subject must not be empty")
	}
	if !valid_Role(role) {
		return "", fmt.Errorf("unsupported role %q", role)
	}
	if ttl <= 0 {
		return "", errors.New("JWT lifetime must be positive")
	}
	now := time.Now()
	claims := Claims{
		Role: role,
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    issuer,
			Subject:   subject,
			IssuedAt:  jwt.NewNumericDate(now),
			NotBefore: jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(ttl)),
		},
	}
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	return token.SignedString(secret)
}

func Parse_Token(secret []byte, raw string) (*Claims, error) {
	if len(secret) < 32 {
		return nil, errors.New("JWT secret must be at least 32 bytes")
	}
	claims := new(Claims)
	token, err := jwt.ParseWithClaims(raw, claims, func(token *jwt.Token) (any, error) {
		if token.Method != jwt.SigningMethodHS256 {
			return nil, fmt.Errorf("unexpected JWT signing method %q", token.Method.Alg())
		}
		return secret, nil
	}, jwt.WithIssuer(issuer), jwt.WithExpirationRequired(), jwt.WithIssuedAt())
	if err != nil {
		return nil, fmt.Errorf("Parse JWT: %w", err)
	}
	if !token.Valid || !valid_Role(claims.Role) || claims.Subject == "" {
		return nil, errors.New("invalid JWT claims")
	}
	return claims, nil
}

func valid_Role(role Role) bool {
	switch role {
	case RoleCustomer, RoleRestaurant, RoleRider, RoleAdmin:
		return true
	default:
		return false
	}
}
