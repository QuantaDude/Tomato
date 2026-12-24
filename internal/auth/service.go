package auth

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/crypto/bcrypt"

	"github.com/quantadude/tomato/internal/platform/postgres"
)

var (
	ErrEmailTaken         = errors.New("email is already registered")
	ErrInvalidCredentials = errors.New("invalid email or password")
	ErrNotConfigured      = errors.New("auth service is missing a database pool")
	ErrUnsupportedRole    = errors.New("unsupported role")
	ErrTooManyActors      = errors.New("actor count exceeds the maximum of 5000")
)

// Long enough for a full eval run, short enough to limit token leakage.
const TokenTTL = 24 * time.Hour

const maxActors = 5000

// Defaults fill the registration fields the request does not carry.
type Defaults struct {
	Lat           float64
	Lng           float64
	RiderCapacity int
}

type Service struct {
	db       *pgxpool.Pool
	secret   []byte
	defaults Defaults
}

func NewService(db *pgxpool.Pool, secret []byte, defaults Defaults) *Service {
	return &Service{db: db, secret: secret, defaults: defaults}
}

type RegisterInput struct {
	Email    string
	Password string
	Name     string
	Role     Role
	// Lat and Lng are the optional registration location for customers and
	// restaurants; nil means the configured defaults.
	Lat *float64
	Lng *float64
}

type LoginResult struct {
	Token string
	ID    uuid.UUID
	Role  Role
}

type ActorsInput struct {
	Riders        int
	Restaurants   int
	Customers     int
	Lat           float64
	Lng           float64
	RiderCapacity int
}

type ActorsResult struct {
	Riders      []Actor `json:"riders"`
	Restaurants []Actor `json:"restaurants"`
	Customers   []Actor `json:"customers"`
}

// Actor is one provisioned eval account. Capacity is only meaningful for
// riders, so it is omitted from the JSON of restaurants and customers.
type Actor struct {
	ID       uuid.UUID `json:"id"`
	Token    string    `json:"token"`
	Capacity int       `json:"capacity,omitempty"`
}

// Register creates the user plus its profile row in one transaction.
// The handler is expected to have validated the input already.
func (s *Service) Register(ctx context.Context, in RegisterInput) (uuid.UUID, error) {
	if s.db == nil {
		return uuid.Nil, ErrNotConfigured
	}
	// emails are case-insensitive identifiers: store and compare one spelling
	in.Email = strings.ToLower(strings.TrimSpace(in.Email))
	hash, err := bcrypt.GenerateFromPassword([]byte(in.Password), bcrypt.DefaultCost)
	if err != nil {
		return uuid.Nil, fmt.Errorf("hash password: %w", err)
	}
	var id uuid.UUID
	err = postgres.WithTx(ctx, s.db, func(ctx context.Context, tx pgx.Tx) error {
		err := tx.QueryRow(ctx,
			`INSERT INTO users (email, password_hash, role)
			 VALUES ($1, $2, $3) RETURNING id`,
			in.Email, string(hash), string(in.Role)).Scan(&id)
		if err != nil {
			if isUniqueViolation(err) {
				return ErrEmailTaken
			}
			return fmt.Errorf("insert user: %w", err)
		}
		return s.insertProfile(ctx, tx, id, in.Name, in.Role, in.Lat, in.Lng)
	})
	if err != nil {
		return uuid.Nil, err
	}
	return id, nil
}

// insertProfile writes the role row; customers and restaurants may carry a
// location, riders never do (their location lives in Redis).
func (s *Service) insertProfile(ctx context.Context, tx pgx.Tx, id uuid.UUID, name string, role Role, lat, lng *float64) error {
	var err error
	switch role {
	case RoleCustomer:
		_, err = tx.Exec(ctx,
			`INSERT INTO customers (id, name, lat, lng) VALUES ($1, $2, $3, $4)`,
			id, name, deref(lat, s.defaults.Lat), deref(lng, s.defaults.Lng))
	case RoleRestaurant:
		_, err = tx.Exec(ctx,
			`INSERT INTO restaurants (id, name, lat, lng) VALUES ($1, $2, $3, $4)`,
			id, name, deref(lat, s.defaults.Lat), deref(lng, s.defaults.Lng))
	case RoleRider:
		_, err = tx.Exec(ctx,
			`INSERT INTO riders (id, capacity) VALUES ($1, $2)`, id, s.defaults.RiderCapacity)
	default:
		return ErrUnsupportedRole
	}
	if err != nil {
		return fmt.Errorf("insert %s profile: %w", role, err)
	}
	return nil
}

func deref(value *float64, fallback float64) float64 {
	if value != nil {
		return *value
	}
	return fallback
}

// Login verifies the password and issues a JWT.
func (s *Service) Login(ctx context.Context, email, password string) (LoginResult, error) {
	if s.db == nil {
		return LoginResult{}, ErrNotConfigured
	}
	email = strings.ToLower(strings.TrimSpace(email))
	var (
		id   uuid.UUID
		hash string
		role string
	)
	err := s.db.QueryRow(ctx,
		`SELECT id, password_hash, role FROM users WHERE email = $1`, email).
		Scan(&id, &hash, &role)
	if errors.Is(err, pgx.ErrNoRows) {
		return LoginResult{}, ErrInvalidCredentials
	}
	if err != nil {
		return LoginResult{}, fmt.Errorf("load user: %w", err)
	}
	if bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) != nil {
		return LoginResult{}, ErrInvalidCredentials
	}
	token, err := IssueToken(s.secret, id.String(), Role(role), TokenTTL)
	if err != nil {
		return LoginResult{}, fmt.Errorf("issue token: %w", err)
	}
	return LoginResult{Token: token, ID: id, Role: Role(role)}, nil
}

// EnsureAdmin upserts the admin account from env. The WHERE clause keeps a
// regular account that happens to share the email untouched.
func EnsureAdmin(ctx context.Context, db *pgxpool.Pool, email, password string) error {
	email = strings.ToLower(strings.TrimSpace(email))
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return fmt.Errorf("hash admin password: %w", err)
	}
	var id uuid.UUID
	err = db.QueryRow(ctx, `
		INSERT INTO users (email, password_hash, role)
		VALUES ($1, $2, 'admin')
		ON CONFLICT (email) DO UPDATE
		    SET password_hash = EXCLUDED.password_hash, updated_at = now()
		    WHERE users.role = 'admin'
		RETURNING id`, email, string(hash)).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("email %q is already used by a non-admin account", email)
	}
	if err != nil {
		return fmt.Errorf("seed admin: %w", err)
	}
	return nil
}

// CreateActors provisions throwaway accounts for the eval harness. The
// passwords are random and discarded: actors authenticate with their tokens.
func (s *Service) CreateActors(ctx context.Context, in ActorsInput) (ActorsResult, error) {
	if s.db == nil {
		return ActorsResult{}, ErrNotConfigured
	}
	if in.Riders < 0 || in.Restaurants < 0 || in.Customers < 0 ||
		in.Riders > maxActors || in.Restaurants > maxActors || in.Customers > maxActors {
		return ActorsResult{}, ErrTooManyActors
	}
	if in.RiderCapacity < 1 {
		in.RiderCapacity = s.defaults.RiderCapacity
	}
	result := ActorsResult{
		Riders:      make([]Actor, 0, in.Riders),
		Restaurants: make([]Actor, 0, in.Restaurants),
		Customers:   make([]Actor, 0, in.Customers),
	}
	err := postgres.WithTx(ctx, s.db, func(ctx context.Context, tx pgx.Tx) error {
		for range in.Riders {
			actor, err := s.createActor(ctx, tx, RoleRider, in.RiderCapacity, in.Lat, in.Lng)
			if err != nil {
				return err
			}
			result.Riders = append(result.Riders, actor)
		}
		for range in.Restaurants {
			actor, err := s.createActor(ctx, tx, RoleRestaurant, 0, in.Lat, in.Lng)
			if err != nil {
				return err
			}
			result.Restaurants = append(result.Restaurants, actor)
		}
		// customers spread over a ~1 km grid around near so ETAs stay local
		for i := range in.Customers {
			dLat, dLng := evalCustomerOffset(i)
			lat := in.Lat + dLat
			lng := in.Lng + dLng
			actor, err := s.createActor(ctx, tx, RoleCustomer, 0, lat, lng)
			if err != nil {
				return err
			}
			result.Customers = append(result.Customers, actor)
		}
		return nil
	})
	if err != nil {
		return ActorsResult{}, err
	}
	return result, nil
}

// evalCustomerOffset places the i-th eval customer on a 100 x 100 grid of
// ~10 m steps centered on the anchor, so every customer stays within about
// 1 km of near instead of the old 11 km drift.
func evalCustomerOffset(i int) (dLat, dLng float64) {
	const step = 0.00009 // ~10 m
	return step * float64(i%100-49), step * float64(i/100-49)
}

func (s *Service) createActor(ctx context.Context, tx pgx.Tx, role Role, capacity int, lat, lng float64) (Actor, error) {
	password, err := randomHex(16)
	if err != nil {
		return Actor{}, fmt.Errorf("generate eval password: %w", err)
	}
	// throwaway accounts: MinCost keeps bulk provisioning fast
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.MinCost)
	if err != nil {
		return Actor{}, fmt.Errorf("hash eval password: %w", err)
	}
	email, err := randomHex(12)
	if err != nil {
		return Actor{}, fmt.Errorf("generate eval email: %w", err)
	}
	email = "eval-" + string(role) + "-" + email + "@tomato.test"

	var id uuid.UUID
	err = tx.QueryRow(ctx,
		`INSERT INTO users (email, password_hash, role)
		 VALUES ($1, $2, $3) RETURNING id`,
		email, string(hash), string(role)).Scan(&id)
	if err != nil {
		return Actor{}, fmt.Errorf("insert eval user: %w", err)
	}
	var name string
	switch role {
	case RoleRider:
		_, err = tx.Exec(ctx,
			`INSERT INTO riders (id, capacity) VALUES ($1, $2)`, id, capacity)
	case RoleRestaurant:
		name = "Eval Restaurant"
		_, err = tx.Exec(ctx,
			`INSERT INTO restaurants (id, name, lat, lng) VALUES ($1, $2, $3, $4)`,
			id, name, lat, lng)
	case RoleCustomer:
		name = "Eval Customer"
		_, err = tx.Exec(ctx,
			`INSERT INTO customers (id, name, lat, lng) VALUES ($1, $2, $3, $4)`,
			id, name, lat, lng)
	default:
		return Actor{}, ErrUnsupportedRole
	}
	if err != nil {
		return Actor{}, fmt.Errorf("insert eval profile: %w", err)
	}
	token, err := IssueToken(s.secret, id.String(), role, TokenTTL)
	if err != nil {
		return Actor{}, fmt.Errorf("issue eval token: %w", err)
	}
	return Actor{ID: id, Token: token, Capacity: capacity}, nil
}

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

func randomHex(n int) (string, error) {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("read random bytes: %w", err)
	}
	return hex.EncodeToString(buf), nil
}
