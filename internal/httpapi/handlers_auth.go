package httpapi

import (
	"errors"
	"net/http"
	"strings"

	"github.com/google/uuid"

	"github.com/quantadude/tomato/internal/auth"
)

type registerRequest struct {
	Email    string   `json:"email"`
	Password string   `json:"password"`
	Role     string   `json:"role"`
	Name     string   `json:"name"`
	Lat      *float64 `json:"lat"`
	Lng      *float64 `json:"lng"`
}

type registerResponse struct {
	ID   uuid.UUID `json:"id"`
	Role auth.Role `json:"role"`
}

type loginRequest struct {
	Email    string `json:"email"`
	Password string `json:"password"`
}

type loginResponse struct {
	Token string    `json:"token"`
	ID    uuid.UUID `json:"id"`
	Role  auth.Role `json:"role"`
}

type meResponse struct {
	ID   uuid.UUID `json:"id"`
	Role auth.Role `json:"role"`
}

func (s *Server) register(w http.ResponseWriter, r *http.Request) {
	var req registerRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	req.Email = strings.TrimSpace(req.Email)
	req.Name = strings.TrimSpace(req.Name)
	role := auth.Role(strings.TrimSpace(req.Role))

	var fields []string
	if !validEmail(req.Email) {
		fields = append(fields, "email")
	}
	// bcrypt hashes at most 72 bytes of input
	if len(req.Password) < 8 || len(req.Password) > 72 {
		fields = append(fields, "password")
	}
	if req.Name == "" || len(req.Name) > 200 {
		fields = append(fields, "name")
	}
	if role != auth.RoleCustomer && role != auth.RoleRestaurant && role != auth.RoleRider {
		fields = append(fields, "role")
	}
	// optional location, customers and restaurants only: both coordinates,
	// in range; a rider's location lives in Redis and is rejected here
	if req.Lat != nil || req.Lng != nil {
		badLocation := role == auth.RoleRider || req.Lat == nil || req.Lng == nil
		if !badLocation &&
			(*req.Lat < -90 || *req.Lat > 90 || *req.Lng < -180 || *req.Lng > 180) {
			badLocation = true
		}
		if badLocation {
			fields = append(fields, "lat", "lng")
		}
	}
	if len(fields) > 0 {
		writeError(w, r, http.StatusBadRequest, "validation_failed",
			"request body failed validation", map[string]any{"fields": fields})
		return
	}

	id, err := s.authService.Register(r.Context(), auth.RegisterInput{
		Email: req.Email, Password: req.Password, Name: req.Name, Role: role,
		Lat: req.Lat, Lng: req.Lng,
	})
	switch {
	case errors.Is(err, auth.ErrEmailTaken):
		writeError(w, r, http.StatusConflict, "email_taken", "email is already registered", nil)
	case errors.Is(err, auth.ErrNotConfigured):
		writeError(w, r, http.StatusInternalServerError, "internal_error", "registration is not configured", nil)
	case err != nil:
		s.log.Error("register failed", "error", err)
		writeError(w, r, http.StatusInternalServerError, "internal_error", "registration failed", nil)
	default:
		writeJSON(w, http.StatusCreated, registerResponse{ID: id, Role: role})
	}
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	var req loginRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	req.Email = strings.TrimSpace(req.Email)

	var fields []string
	if req.Email == "" {
		fields = append(fields, "email")
	}
	if req.Password == "" {
		fields = append(fields, "password")
	}
	if len(fields) > 0 {
		writeError(w, r, http.StatusBadRequest, "validation_failed",
			"request body failed validation", map[string]any{"fields": fields})
		return
	}
	// the login window is keyed by client IP plus email, so one account
	// being hammered from one address is capped without touching any
	// other login (DECISIONS 80)
	if !s.rateLimitLogin(w, r, req.Email) {
		return
	}

	result, err := s.authService.Login(r.Context(), req.Email, req.Password)
	switch {
	case errors.Is(err, auth.ErrInvalidCredentials):
		writeError(w, r, http.StatusUnauthorized, "unauthenticated", "invalid email or password", nil)
	case errors.Is(err, auth.ErrNotConfigured):
		writeError(w, r, http.StatusInternalServerError, "internal_error", "login is not configured", nil)
	case err != nil:
		s.log.Error("login failed", "error", err)
		writeError(w, r, http.StatusInternalServerError, "internal_error", "login failed", nil)
	default:
		writeJSON(w, http.StatusOK, loginResponse{Token: result.Token, ID: result.ID, Role: result.Role})
	}
}

func (s *Server) me(w http.ResponseWriter, r *http.Request) {
	claims, ok := auth.ClaimsFromContext(r.Context())
	if !ok {
		s.log.Error("me handler reached without authenticator")
		writeError(w, r, http.StatusInternalServerError, "internal_error", "authentication is misconfigured", nil)
		return
	}
	id, err := uuid.Parse(claims.Subject)
	if err != nil {
		writeError(w, r, http.StatusUnauthorized, "unauthenticated", "token subject is not a UUID", nil)
		return
	}
	writeJSON(w, http.StatusOK, meResponse{ID: id, Role: claims.Role})
}
