package auth

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/quantadude/tomato/internal/platform/postgres"
)

// The pool is created once per binary; each test uses random emails, so runs
// never collide. Migrations must already be applied (CI and scripts do it).
func testPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	databaseURL := os.Getenv("TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping database test")
	}
	pool, err := postgres.Open(context.Background(), databaseURL)
	if err != nil {
		t.Fatalf("open test database: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func testService(t *testing.T) *Service {
	t.Helper()
	pool := testPool(t)
	return NewService(pool, []byte(testSecret), Defaults{Lat: 28.6139, Lng: 77.209, RiderCapacity: 2})
}

func uniqueEmail(t *testing.T) string {
	t.Helper()
	suffix, err := randomHex(8)
	if err != nil {
		t.Fatalf("randomHex() error = %v", err)
	}
	return "step1-" + suffix + "@tomato.test"
}

func TestRegisterCreatesUserAndProfile(t *testing.T) {
	t.Parallel()
	service := testService(t)
	ctx := context.Background()
	email := uniqueEmail(t)

	for _, tc := range []struct {
		role    Role
		profile string
	}{
		{RoleCustomer, `SELECT 1 FROM customers WHERE id = $1`},
		{RoleRestaurant, `SELECT 1 FROM restaurants WHERE id = $1`},
		{RoleRider, `SELECT 1 FROM riders WHERE id = $1`},
	} {
		id, err := service.Register(ctx, RegisterInput{
			Email: "p-" + string(tc.role) + "-" + email, Password: "password123", Name: "Step One", Role: tc.role,
		})
		if err != nil {
			t.Fatalf("Register(%s) error = %v", tc.role, err)
		}
		if err := service.db.QueryRow(ctx, tc.profile, id).Scan(new(int)); err != nil {
			t.Fatalf("profile row for %s: %v", tc.role, err)
		}
	}
}

func TestRegisterDuplicateEmail(t *testing.T) {
	t.Parallel()
	service := testService(t)
	email := uniqueEmail(t)
	in := RegisterInput{Email: email, Password: "password123", Name: "Step One", Role: RoleCustomer}
	if _, err := service.Register(context.Background(), in); err != nil {
		t.Fatalf("first Register() error = %v", err)
	}
	if _, err := service.Register(context.Background(), in); err != ErrEmailTaken {
		t.Fatalf("second Register() error = %v, want ErrEmailTaken", err)
	}
}

func TestRegisterFailureRollsBack(t *testing.T) {
	t.Parallel()
	service := testService(t)
	ctx := context.Background()
	// the user insert succeeds but the profile switch rejects the role, so
	// withTx must roll the user row back
	email := uniqueEmail(t)
	_, err := service.Register(ctx, RegisterInput{
		Email: email, Password: "password123", Name: "Step One", Role: RoleAdmin,
	})
	if err != ErrUnsupportedRole {
		t.Fatalf("Register() error = %v, want ErrUnsupportedRole", err)
	}
	if err := service.db.QueryRow(ctx,
		`SELECT 1 FROM users WHERE email = $1`, email).Scan(new(int)); err == nil {
		t.Fatal("user row survived a rolled-back register")
	}
}

func TestLoginRoundTrip(t *testing.T) {
	t.Parallel()
	service := testService(t)
	ctx := context.Background()
	email := uniqueEmail(t)
	id, err := service.Register(ctx, RegisterInput{
		Email: email, Password: "password123", Name: "Step One", Role: RoleCustomer,
	})
	if err != nil {
		t.Fatalf("Register() error = %v", err)
	}

	result, err := service.Login(ctx, email, "password123")
	if err != nil {
		t.Fatalf("Login() error = %v", err)
	}
	if result.ID != id || result.Role != RoleCustomer || result.Token == "" {
		t.Fatalf("unexpected login result: %+v", result)
	}
	claims, err := ParseToken([]byte(testSecret), result.Token)
	if err != nil {
		t.Fatalf("ParseToken() error = %v", err)
	}
	if claims.Subject != id.String() || claims.Role != RoleCustomer {
		t.Fatalf("unexpected claims: subject=%q role=%q", claims.Subject, claims.Role)
	}

	if _, err := service.Login(ctx, email, "wrong-password"); err != ErrInvalidCredentials {
		t.Fatalf("Login(wrong password) error = %v, want ErrInvalidCredentials", err)
	}
	if _, err := service.Login(ctx, "nobody@tomato.test", "password123"); err != ErrInvalidCredentials {
		t.Fatalf("Login(unknown email) error = %v, want ErrInvalidCredentials", err)
	}
}

func TestEnsureAdminReseedsPassword(t *testing.T) {
	t.Parallel()
	pool := testPool(t)
	ctx := context.Background()
	email := uniqueEmail(t)

	if err := EnsureAdmin(ctx, pool, email, "first-password"); err != nil {
		t.Fatalf("EnsureAdmin() error = %v", err)
	}
	// reseed with a new password: login must accept the new one only
	if err := EnsureAdmin(ctx, pool, email, "second-password"); err != nil {
		t.Fatalf("reseed EnsureAdmin() error = %v", err)
	}
	service := NewService(pool, []byte(testSecret), Defaults{})
	result, err := service.Login(ctx, email, "second-password")
	if err != nil {
		t.Fatalf("Login(new password) error = %v", err)
	}
	if result.Role != RoleAdmin {
		t.Fatalf("role = %q, want admin", result.Role)
	}
	if _, err := service.Login(ctx, email, "first-password"); err != ErrInvalidCredentials {
		t.Fatalf("Login(old password) error = %v, want ErrInvalidCredentials", err)
	}

	// an email owned by a regular account must never be taken over
	customerEmail := uniqueEmail(t)
	_, err = service.Register(ctx, RegisterInput{
		Email: customerEmail, Password: "password123", Name: "Step One", Role: RoleCustomer,
	})
	if err != nil {
		t.Fatalf("Register() error = %v", err)
	}
	if err := EnsureAdmin(ctx, pool, customerEmail, "admin-password"); err == nil {
		t.Fatal("EnsureAdmin() succeeded for a non-admin account email")
	}
}

func TestCreateActors(t *testing.T) {
	t.Parallel()
	service := testService(t)
	ctx := context.Background()

	result, err := service.CreateActors(ctx, ActorsInput{
		Riders: 3, Restaurants: 2, Customers: 4, Lat: 28.6, Lng: 77.2, RiderCapacity: 2,
	})
	if err != nil {
		t.Fatalf("CreateActors() error = %v", err)
	}
	if len(result.Riders) != 3 || len(result.Restaurants) != 2 || len(result.Customers) != 4 {
		t.Fatalf("unexpected counts: %d/%d/%d", len(result.Riders), len(result.Restaurants), len(result.Customers))
	}

	issueTime := time.Now()
	for _, actor := range result.Riders {
		if actor.Capacity != 2 {
			t.Fatalf("rider capacity = %d, want 2", actor.Capacity)
		}
		claims, err := ParseToken([]byte(testSecret), actor.Token)
		if err != nil {
			t.Fatalf("ParseToken() error = %v", err)
		}
		if claims.Subject != actor.ID.String() || claims.Role != RoleRider {
			t.Fatalf("unexpected rider claims: %+v", claims)
		}
		if expiry := claims.ExpiresAt.Time; expiry.Sub(issueTime) > TokenTTL {
			t.Fatalf("token TTL = %v, want at most %v", expiry.Sub(issueTime), TokenTTL)
		}
		var capacity int
		if err := service.db.QueryRow(ctx,
			`SELECT capacity FROM riders WHERE id = $1`, actor.ID).Scan(&capacity); err != nil {
			t.Fatalf("load rider row: %v", err)
		}
		if capacity != 2 {
			t.Fatalf("stored rider capacity = %d, want 2", capacity)
		}
	}

	// restaurants sit exactly at near; customers stay within a small band
	var lat, lng float64
	for _, actor := range result.Restaurants {
		if err := service.db.QueryRow(ctx,
			`SELECT lat, lng FROM restaurants WHERE id = $1`, actor.ID).Scan(&lat, &lng); err != nil {
			t.Fatalf("load restaurant row: %v", err)
		}
		if lat != 28.6 || lng != 77.2 {
			t.Fatalf("restaurant at (%v, %v), want (28.6, 77.2)", lat, lng)
		}
	}
	for i, actor := range result.Customers {
		if err := service.db.QueryRow(ctx,
			`SELECT lat, lng FROM customers WHERE id = $1`, actor.ID).Scan(&lat, &lng); err != nil {
			t.Fatalf("load customer row: %v", err)
		}
		wantLat := 28.6 + 0.001*float64(i%100)
		wantLng := 77.2 + 0.001*float64(i/100)
		if lat != wantLat || lng != wantLng {
			t.Fatalf("customer %d at (%v, %v), want (%v, %v)", i, lat, lng, wantLat, wantLng)
		}
	}
}

func TestCreateActorsRejectsTooMany(t *testing.T) {
	t.Parallel()
	service := testService(t)
	_, err := service.CreateActors(context.Background(), ActorsInput{Riders: maxActors + 1})
	if err != ErrTooManyActors {
		t.Fatalf("error = %v, want ErrTooManyActors", err)
	}
}
