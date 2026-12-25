// Package payments verifies and applies the mock provider's signed
// webhooks (ARCHITECTURE section 9): HMAC over "<t>.<raw body>", a
// 300 s replay window, event-id idempotency and the amount check.
package payments

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/quantadude/tomato/internal/orders"
	"github.com/quantadude/tomato/internal/platform/postgres"
)

// ReplayWindow is how far the signature's timestamp may sit from the
// server clock before the event counts as stale (DECISIONS 3).
const ReplayWindow = 300 * time.Second

// The outcomes the HTTP layer maps onto the section 9 codes. Every
// signature failure is one error: the answer never says which half
// was wrong.
var (
	ErrInvalidSignature = errors.New("invalid webhook signature")
	ErrUnknownOrder     = errors.New("webhook names an unknown order")
	ErrAmountMismatch   = errors.New("webhook amount does not equal the order total")
	ErrEventIDReused    = errors.New("webhook event id was used with a different payload")
)

// Service verifies and applies payment webhooks.
type Service struct {
	db     *pgxpool.Pool
	secret []byte
}

func NewService(db *pgxpool.Pool, secret []byte) *Service {
	return &Service{db: db, secret: secret}
}

// Event is one parsed and validated webhook body. The id is the
// provider's own string, any non-empty shape (DECISIONS 60): the brief
// only says "id" and the column is TEXT.
type Event struct {
	ID      string
	OrderID uuid.UUID
	Amount  string // canonical two-decimal string
}

// Result reports what Process did, in the shape the response carries.
type Result struct {
	Duplicate     bool
	PaymentStatus orders.PaymentStatus
}

// VerifySignature checks X-Signature against the raw body: the
// timestamp must sit inside ReplayWindow of now and the HMAC must
// match, compared in constant time (section 9).
func (s *Service) VerifySignature(header string, body []byte, now time.Time) error {
	signedAt, rawT, provided, err := parseSignature(header)
	if err != nil {
		return err
	}
	if drift := now.Sub(signedAt); drift > ReplayWindow || -drift > ReplayWindow {
		return fmt.Errorf("%w: timestamp outside the %s window", ErrInvalidSignature, ReplayWindow)
	}
	// the message is the literal t component plus the raw body, exactly
	// the bytes the provider signed
	mac := hmac.New(sha256.New, s.secret)
	mac.Write([]byte(rawT))
	mac.Write([]byte("."))
	mac.Write(body)
	if !hmac.Equal(mac.Sum(nil), provided) {
		return fmt.Errorf("%w: HMAC mismatch", ErrInvalidSignature)
	}
	return nil
}

// parseSignature splits "t=<unix seconds>,v1=<hex>" into its parts;
// anything else — missing halves, unknown components, repeated keys,
// bad hex — is one invalid signature.
func parseSignature(header string) (signedAt time.Time, rawT string, v1 []byte, err error) {
	var haveT, haveV1 bool
	for _, part := range strings.Split(header, ",") {
		key, value, found := strings.Cut(strings.TrimSpace(part), "=")
		if !found {
			return time.Time{}, "", nil, ErrInvalidSignature
		}
		switch key {
		case "t":
			if haveT {
				return time.Time{}, "", nil, ErrInvalidSignature
			}
			seconds, perr := strconv.ParseInt(value, 10, 64)
			if perr != nil {
				return time.Time{}, "", nil, ErrInvalidSignature
			}
			signedAt, rawT, haveT = time.Unix(seconds, 0), value, true
		case "v1":
			if haveV1 {
				return time.Time{}, "", nil, ErrInvalidSignature
			}
			digest, derr := hex.DecodeString(value)
			if derr != nil || len(digest) != sha256.Size {
				return time.Time{}, "", nil, ErrInvalidSignature
			}
			v1, haveV1 = digest, true
		default:
			return time.Time{}, "", nil, ErrInvalidSignature
		}
	}
	if !haveT || !haveV1 {
		return time.Time{}, "", nil, ErrInvalidSignature
	}
	return signedAt, rawT, v1, nil
}

// Process applies one verified event in one transaction: the event id
// first (decision 33), then the order and amount check, then the
// record and the payment_status flip (decision 53 has the details).
func (s *Service) Process(ctx context.Context, event Event, rawBody []byte) (Result, error) {
	if s.db == nil {
		return Result{}, errors.New("payments: no database")
	}
	hash := fmt.Sprintf("%x", sha256.Sum256(rawBody))
	var result Result
	err := postgres.WithTx(ctx, s.db, func(ctx context.Context, tx pgx.Tx) error {
		var stored *string
		err := tx.QueryRow(ctx,
			`SELECT payload_hash FROM payment_events WHERE provider_event_id = $1`,
			event.ID).Scan(&stored)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("look up the payment event: %w", err)
		}
		if stored != nil {
			if *stored != hash {
				return ErrEventIDReused
			}
			result = Result{Duplicate: true}
			return nil
		}
		var status orders.Status
		var amountMatches bool
		err = tx.QueryRow(ctx, `
                        SELECT status, total = $2::numeric
                          FROM orders WHERE id = $1 FOR UPDATE`,
			event.OrderID, event.Amount).Scan(&status, &amountMatches)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrUnknownOrder
		}
		if err != nil {
			return fmt.Errorf("load the order for payment: %w", err)
		}
		if !amountMatches {
			return ErrAmountMismatch
		}
		tag, err := tx.Exec(ctx, `
                        INSERT INTO payment_events (provider_event_id, order_id, event_type, amount, payload_hash)
                        VALUES ($1, $2, 'payment.succeeded', $3::numeric, $4)
                        ON CONFLICT (provider_event_id) DO NOTHING`,
			event.ID, event.OrderID, event.Amount, hash)
		if err != nil {
			return fmt.Errorf("record the payment event: %w", err)
		}
		if tag.RowsAffected() == 0 {
			// a concurrent twin recorded the id between the lookup and
			// here: identical bytes are a replay, anything else reuses it
			var concurrent string
			if err := tx.QueryRow(ctx,
				`SELECT payload_hash FROM payment_events WHERE provider_event_id = $1`,
				event.ID).Scan(&concurrent); err != nil {
				return fmt.Errorf("load the known payment event: %w", err)
			}
			if concurrent != hash {
				return ErrEventIDReused
			}
			result = Result{Duplicate: true}
			return nil
		}
		target := orders.PaymentSucceeded
		if status == orders.StatusCancelled {
			target = orders.PaymentRefundReq
		}
		if _, err := tx.Exec(ctx,
			`UPDATE orders SET payment_status = $1, updated_at = now() WHERE id = $2`,
			target, event.OrderID); err != nil {
			return fmt.Errorf("set payment_status: %w", err)
		}
		result = Result{PaymentStatus: target}
		return nil
	})
	if err != nil {
		return Result{}, err
	}
	return result, nil
}
