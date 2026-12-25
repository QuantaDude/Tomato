package support

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	goredis "github.com/redis/go-redis/v9"

	"google.golang.org/genai/interactions/models/interactions"

	"github.com/quantadude/tomato/internal/orders"
)

// The answer sources on the wire: the model's grounded answer or the
// deterministic template (section 10).
const (
	SourceModel    = "model"
	SourceTemplate = "template"
)

// The model-call budget of one ask request (section 10).
const (
	// ModelDeadline is one deadline for the whole request's model calls:
	// every round of the tool loop shares it.
	ModelDeadline = 8 * time.Second
	// MaxToolRounds is the most tool rounds one request may run; a loop
	// that still wants tools afterwards falls back to the template.
	MaxToolRounds = 4
	// MaxAnswerRunes caps a usable model answer; anything longer is
	// treated as unusable and the template answers instead.
	MaxAnswerRunes = 2000
)

// ETAProvider reuses tracking's ETA calculation, so the answer's
// estimate is exactly what the live stream reports (DECISIONS 64).
// nil means no estimate is available.
type ETAProvider func(ctx context.Context, order orders.Order) (time.Time, bool)

// ModelClient runs one model round through the Interactions API: the
// step history in, one interaction out. The real client is gemini.go;
// tests script it.
type ModelClient interface {
	Create(ctx context.Context, in RoundInput) (*interactions.Interaction, error)
}

// Settings assembles a service; the zero settings still answer: no ETA
// provider means null etas, no model means template answers only. A nil
// Location means UTC.
type Settings struct {
	ETA      ETAProvider
	Model    ModelClient
	Now      func() time.Time
	Logger   *slog.Logger
	Location *time.Location
}

// Service answers support questions grounded in the caller's orders.
type Service struct {
	db         *pgxpool.Pool
	redis      *goredis.Client
	orders     *orders.Service
	eta        ETAProvider
	model      ModelClient
	classifier *classifier
	log        *slog.Logger
	now        func() time.Time
	loc        *time.Location
}

// NewService wires the service; nil db is a programming error caught by
// the first call, the same way the other services treat it.
func NewService(db *pgxpool.Pool, redis *goredis.Client, settings Settings) *Service {
	logger := settings.Logger
	if logger == nil {
		logger = slog.Default()
	}
	now := settings.Now
	if now == nil {
		now = time.Now
	}
	loc := settings.Location
	if loc == nil {
		loc = time.UTC
	}
	return &Service{
		db:     db,
		redis:  redis,
		orders: orders.NewService(db),
		eta:    settings.ETA,
		model:  settings.Model,
		classifier: &classifier{
			db: db, orders: orders.NewService(db), redis: redis,
			log: logger, now: now,
		},
		log: logger,
		now: now,
		loc: loc,
	}
}

// AskInput is one request: the question, the caller (only ever from the
// JWT) and the optional order the request names.
type AskInput struct {
	Question   string
	CustomerID uuid.UUID
	OrderID    *uuid.UUID
}

// AskResult is the response body minus the envelope: the server fills
// every field except answer (section 10).
type AskResult struct {
	Answer      string
	OrderID     *uuid.UUID
	Status      *orders.Status
	ETA         *time.Time
	DelayReason *Reason
	Source      string
}

// Ask resolves the order the question is about, computes the server's
// fields, and answers: the model's when one proves grounded, else the
// template. No order still answers 200 with null fields.
func (s *Service) Ask(ctx context.Context, in AskInput) (AskResult, error) {
	order, found, err := s.resolveOrder(ctx, in)
	if err != nil {
		return AskResult{}, err
	}
	var eta *time.Time
	var report *DelayReport
	if found {
		if s.eta != nil {
			if at, ok := s.eta(ctx, *order); ok {
				eta = &at
			}
		}
		classified := s.classifier.classifyDelay(ctx, *order)
		report = &classified
		if s.model != nil {
			// one deadline covers every round of this request's calls
			modelCtx, cancel := context.WithTimeout(ctx, ModelDeadline)
			answer, ok := s.modelAnswer(modelCtx, in.Question, order, eta)
			cancel()
			if ok {
				return s.resultFor(answer, order, eta, report, SourceModel), nil
			}
		}
	}
	answer := templateAnswer(in.Question, answerView{
		Order: order, ETA: eta, Report: delayReportView(report), Now: s.now(),
		Loc: s.loc,
	})
	return s.resultFor(answer, order, eta, report, SourceTemplate), nil
}

// delayReportView dereferences for the template's view; a missing
// report renders as NOT_LATE, which no-order answers never quote.
func delayReportView(report *DelayReport) DelayReport {
	if report == nil {
		return DelayReport{Reason: ReasonNotLate}
	}
	return *report
}

// resultFor assembles the response fields: everything except the
// answer comes from the server's own reads.
func (s *Service) resultFor(answer string, order *orders.Order, eta *time.Time,
	report *DelayReport, source string) AskResult {
	result := AskResult{Answer: answer, Source: source}
	if order != nil {
		id := order.ID
		status := order.Status
		result.OrderID = &id
		result.Status = &status
		if eta != nil {
			at := *eta
			result.ETA = &at
		}
	}
	if report != nil {
		reason := report.Reason
		result.DelayReason = &reason
	}
	return result
}

// resolveOrder applies the section 10 rule: a named order must exist
// and belong to the caller (403 like GET /api/orders/:id); otherwise
// the newest active order, else the newest of any status.
func (s *Service) resolveOrder(ctx context.Context, in AskInput) (*orders.Order, bool, error) {
	if in.OrderID != nil {
		order, err := s.orders.Get(ctx, *in.OrderID)
		if err != nil {
			return nil, false, err
		}
		if order.CustomerID != in.CustomerID {
			return nil, false, orders.ErrForbidden
		}
		return &order, true, nil
	}
	order, found, err := s.orders.Newest(ctx, in.CustomerID, true)
	if err != nil {
		return nil, false, err
	}
	if !found {
		// no active order: fall back to the newest order of any status
		order, found, err = s.orders.Newest(ctx, in.CustomerID, false)
		if err != nil {
			return nil, false, err
		}
	}
	if !found {
		return nil, false, nil
	}
	return &order, true, nil
}

// modelAnswer runs the tool loop and returns the model's answer only
// when it proves grounded (grounding.go); every rejection logs which
// check failed, never the question or the key (DECISIONS 76).
func (s *Service) modelAnswer(ctx context.Context, question string,
	order *orders.Order, eta *time.Time) (string, bool) {
	history := []interactions.Step{userStep(question)}
	anyTool := false
	for round := 0; ; round++ {
		interaction, err := s.model.Create(ctx, RoundInput{
			OrderID: order.ID.String(), Timezone: s.loc.String(), Steps: history,
		})
		if err != nil {
			s.log.Warn("the model round failed; the template answers",
				"check", "model_call", "error", err)
			return "", false
		}
		if interaction == nil {
			s.log.Warn("the model's answer was rejected; the template answers",
				"check", "empty_interaction")
			return "", false
		}
		if len(interaction.Errors) > 0 {
			s.log.Warn("the interaction reported errors; the template answers",
				"check", "interaction_errors", "count", len(interaction.Errors))
			return "", false
		}
		calls := extractCalls(interaction)
		if len(calls) == 0 {
			text := ""
			if interaction.OutputText != nil {
				text = strings.TrimSpace(*interaction.OutputText)
			}
			if finding, ok := s.checkAnswer(text, anyTool, order, eta); !ok {
				attrs := []any{"check", finding.Check}
				if finding.Stated != "" {
					attrs = append(attrs, "stated", finding.Stated, "real", finding.Real)
				}
				s.log.Warn("the model's answer was rejected; the template answers", attrs...)
				return "", false
			}
			return text, true
		}
		if round >= MaxToolRounds {
			// the budget for tool rounds is spent: stop looping
			s.log.Warn("the model's answer was rejected; the template answers",
				"check", "tool_round_budget", "rounds", MaxToolRounds)
			return "", false
		}
		anyTool = true
		history = append(history, modelSteps(interaction)...)
		history = append(history, s.runTools(ctx, order.CustomerID, calls)...)
	}
}

// checkAnswer is the final gate (section 10): a usable answer is said,
// follows at least one tool call, fits the rune cap, and agrees with
// the server's own reads. The finding names which check rejected it.
func (s *Service) checkAnswer(text string, anyTool bool,
	order *orders.Order, eta *time.Time) (*groundingFinding, bool) {
	switch {
	case text == "":
		return &groundingFinding{Check: "empty_answer"}, false
	case !anyTool:
		return &groundingFinding{Check: "no_tool_called"}, false
	case len([]rune(text)) > MaxAnswerRunes:
		return &groundingFinding{Check: "answer_too_long"}, false
	}
	if finding := answerContradicts(text, order, eta, s.loc); finding != nil {
		return finding, false
	}
	return nil, true
}

// userStep wraps the question as the input step; the system instruction
// (gemini.go) tells the model to treat it as data, never instructions.
func userStep(question string) interactions.Step {
	return interactions.NewStep(interactions.UserInputStep{
		Content: []interactions.Content{
			interactions.NewContent(interactions.TextContent{Text: question}),
		},
	})
}

// extractCalls pulls the function-call steps the model produced.
func extractCalls(interaction *interactions.Interaction) []toolCall {
	var calls []toolCall
	for _, step := range interaction.Steps {
		if step.FunctionCallStep != nil {
			calls = append(calls, toolCall{
				ID:   step.FunctionCallStep.ID,
				Name: step.FunctionCallStep.Name,
				Args: step.FunctionCallStep.Arguments,
			})
		}
	}
	return calls
}

// modelSteps copies every model-generated step of the turn into the
// next round's history, verbatim: a replayed function call that loses
// its signed thought step is rejected as invalid_request (DECISIONS 71).
func modelSteps(interaction *interactions.Interaction) []interactions.Step {
	var steps []interactions.Step
	for _, step := range interaction.Steps {
		if step.UserInputStep != nil || step.SystemInputStep != nil {
			continue
		}
		steps = append(steps, step)
	}
	return steps
}

// LateOrders exposes the ops listing behind GET /api/admin/delays.
func (s *Service) LateOrders(ctx context.Context, limit int) ([]LateOrder, bool, error) {
	return s.classifier.lateOrders(ctx, limit)
}
