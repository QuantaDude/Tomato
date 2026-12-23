package orders

import (
	"testing"

	"github.com/google/uuid"

	"github.com/quantadude/tomato/internal/auth"
)

func mustUUID(t *testing.T, raw string) uuid.UUID {
	t.Helper()
	id, err := uuid.Parse(raw)
	if err != nil {
		t.Fatalf("parse uuid %q: %v", raw, err)
	}
	return id
}

// The full legal matrix from ARCHITECTURE section 5, expressed once here and
// asserted against the table for every (from, to, role) combination.
func TestTransitionMatrix(t *testing.T) {
	t.Parallel()
	legal := map[Status]map[Status][]auth.Role{
		StatusPlaced: {
			StatusAccepted:  {auth.RoleRestaurant, auth.RoleAdmin},
			StatusCancelled: {auth.RoleCustomer, auth.RoleRestaurant, auth.RoleAdmin},
		},
		StatusAccepted: {
			StatusReady:     {auth.RoleRestaurant, auth.RoleAdmin},
			StatusCancelled: {auth.RoleRestaurant, auth.RoleAdmin},
		},
		StatusReady: {
			StatusPickedUp:  {auth.RoleRider},
			StatusCancelled: {auth.RoleAdmin},
		},
		StatusPickedUp: {
			StatusDelivered: {auth.RoleRider},
		},
	}

	roles := []auth.Role{auth.RoleCustomer, auth.RoleRestaurant, auth.RoleRider, auth.RoleAdmin}
	for _, from := range AllStatuses() {
		for _, to := range AllStatuses() {
			wantRoles := legal[from][to]
			for _, role := range roles {
				allowed, err := AllowedRoles(from, to)
				_, expectEdge := legal[from][to]
				if !expectEdge {
					if err == nil {
						t.Fatalf("%s -> %s: expected an illegal edge, got roles %v", from, to, allowed)
					}
					continue
				}
				if err != nil {
					t.Fatalf("%s -> %s: unexpected error %v", from, to, err)
				}
				want := false
				for _, r := range wantRoles {
					if r == role {
						want = true
					}
				}
				if roleIn(allowed, role) != want {
					t.Fatalf("%s -> %s: role %s allowed = %v, want %v", from, to, role, !want, want)
				}
			}
		}
	}
}

func TestErrIllegalTransitionMessage(t *testing.T) {
	t.Parallel()
	err := &ErrIllegalTransition{From: StatusPlaced, To: StatusReady}
	if err.Error() != "PLACED cannot move to READY" {
		t.Fatalf("message = %q", err.Error())
	}
}

func TestCanView(t *testing.T) {
	t.Parallel()
	customer := mustUUID(t, "11111111-1111-1111-1111-111111111111")
	restaurant := mustUUID(t, "22222222-2222-2222-2222-222222222222")
	rider := mustUUID(t, "33333333-3333-3333-3333-333333333333")
	assigned := rider
	order := &Order{
		CustomerID:      customer,
		RestaurantID:    restaurant,
		AssignedRiderID: &assigned,
	}

	for _, tc := range []struct {
		role  auth.Role
		actor string
		want  bool
	}{
		{auth.RoleCustomer, "11111111-1111-1111-1111-111111111111", true},
		{auth.RoleCustomer, "44444444-4444-4444-4444-444444444444", false},
		{auth.RoleRestaurant, "22222222-2222-2222-2222-222222222222", true},
		{auth.RoleRestaurant, "44444444-4444-4444-4444-444444444444", false},
		{auth.RoleRider, "33333333-3333-3333-3333-333333333333", true},
		{auth.RoleRider, "44444444-4444-4444-4444-444444444444", false},
		{auth.RoleAdmin, "44444444-4444-4444-4444-444444444444", true},
	} {
		if got := CanView(order, tc.role, mustUUID(t, tc.actor)); got != tc.want {
			t.Fatalf("CanView(%s) = %v, want %v", tc.actor, got, tc.want)
		}
	}

	unassigned := &Order{CustomerID: customer, RestaurantID: restaurant}
	if CanView(unassigned, auth.RoleRider, rider) {
		t.Fatal("CanView() let a rider see an unassigned order")
	}
}

func TestCanonicalJSONIsStable(t *testing.T) {
	t.Parallel()
	restaurant := mustUUID(t, "22222222-2222-2222-2222-222222222222")
	items := []Item{
		{Name: "Biryani", Qty: 2, Price: num("250.00")},
		{Name: "Naan", Qty: 1, Price: num("40.50")},
	}
	drop := &Drop{Lat: 28.67, Lng: 77.45}
	first, err := canonicalJSON(restaurant, items, drop)
	if err != nil {
		t.Fatalf("canonicalJSON() error = %v", err)
	}
	second, err := canonicalJSON(restaurant, items, drop)
	if err != nil {
		t.Fatalf("canonicalJSON() error = %v", err)
	}
	if string(first) != string(second) {
		t.Fatalf("canonical JSON is not deterministic:\n%s\n%s", first, second)
	}
	// a different drop must change the digest input
	other, err := canonicalJSON(restaurant, items, &Drop{Lat: 28.68, Lng: 77.45})
	if err != nil {
		t.Fatalf("canonicalJSON() error = %v", err)
	}
	if string(first) == string(other) {
		t.Fatal("canonical JSON ignored the drop location")
	}
	// a different restaurant must change the digest input
	other, err = canonicalJSON(mustUUID(t, "55555555-5555-5555-5555-555555555555"), items, drop)
	if err != nil {
		t.Fatalf("canonicalJSON() error = %v", err)
	}
	if string(first) == string(other) {
		t.Fatal("canonical JSON ignored the restaurant ID")
	}
}
