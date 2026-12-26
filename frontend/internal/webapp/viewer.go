package webapp

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/quantadude/tomato/internal/auth"
)

// Viewer is the signed-in actor attached to a request context.
type Viewer struct {
	ID    uuid.UUID
	Role  auth.Role
	Email string
	Name  string
}

// viewerLoader resolves a token's subject to the account's display data.
type viewerLoader struct{ db *pgxpool.Pool }

func newViewerLoader(db *pgxpool.Pool) *viewerLoader { return &viewerLoader{db: db} }

// load reads the account's email and any profile name in one query. A
// rider or admin has no profile name, so the email stands in for display.
func (l *viewerLoader) load(ctx context.Context, id uuid.UUID, role auth.Role) (Viewer, error) {
	viewer := Viewer{ID: id, Role: role}
	// the name joins customers first so a customer's stored name wins over
	// the raw email when both exist
	err := l.db.QueryRow(ctx, `
                SELECT u.email, COALESCE(c.name, r.name, '')
                FROM users u
                LEFT JOIN customers c ON c.id = u.id
                LEFT JOIN restaurants r ON r.id = u.id
                WHERE u.id = $1`, id).Scan(&viewer.Email, &viewer.Name)
	if err != nil {
		return Viewer{}, err
	}
	return viewer, nil
}

type ctxKey int

const viewerKey ctxKey = iota

// withViewer stores the viewer in a request-scoped context.
func withViewer(ctx context.Context, v Viewer) context.Context {
	return context.WithValue(ctx, viewerKey, v)
}

// viewerFromContext reads the viewer stored by runWithViewer.
func viewerFromContext(ctx context.Context) (Viewer, bool) {
	v, ok := ctx.Value(viewerKey).(Viewer)
	return v, ok
}
