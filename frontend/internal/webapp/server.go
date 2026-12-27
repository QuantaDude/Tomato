package webapp

import (
        "errors"
        "fmt"
        "io/fs"
        "log/slog"
        "net/http"
        "os"
        "sync"
        "time"

        "github.com/go-chi/chi/v5"
        "github.com/go-chi/chi/v5/middleware"
        "github.com/google/uuid"
        "github.com/jackc/pgx/v5/pgxpool"
        goredis "github.com/redis/go-redis/v9"

        "github.com/quantadude/tomato/frontend"
        "github.com/quantadude/tomato/internal/auth"
        "github.com/quantadude/tomato/internal/dispatch"
        "github.com/quantadude/tomato/internal/orders"
        "github.com/quantadude/tomato/internal/payments"
        "github.com/quantadude/tomato/internal/ratelimit"
        "github.com/quantadude/tomato/internal/support"
        "github.com/quantadude/tomato/internal/tracking"
)

// Dependencies are the shared services the web binary calls directly.
type Dependencies struct {
        DB    *pgxpool.Pool
        Redis *goredis.Client
        // JWTSecret signs and verifies the session cookie's token; the same
        // secret as the API, so one user account works on both surfaces.
        JWTSecret    []byte
        AuthDefaults auth.Defaults
        // The services below are built once in cmd/web and shared as in api.
        Orders        *orders.Service
        Tracking      *tracking.Service
        Support       *support.Service
        Payments      *payments.Service
        Dispatch      *dispatch.Service
        Enqueue       dispatch.Enqueuer
        CityLat       float64
        CityLng       float64
        SupportPerMin int64
        MockPay       bool
        DisplayZone   *time.Location
}

// Server renders every page; it owns the router, the templates and the
// login and register windows.
type Server struct {
        cfg           Config
        log           *slog.Logger
        auth          *auth.Service
        limiter       *ratelimit.Limiter
        csrf          http.CrossOriginProtection
        jwtSecret     []byte
        db            *pgxpool.Pool
        redis         *goredis.Client
        orders        *orders.Service
        tracking      *tracking.Service
        supportSvc    *support.Service
        payments      *payments.Service
        dispatchSvc   *dispatch.Service
        enqueue       dispatch.Enqueuer
        supportPerMin int64
        mockPay       bool
        displayZone   *time.Location
        cityLat       float64
        cityLng       float64
        templates     *Templates
        routes        http.Handler
        viewLoader    *viewerLoader
        // sseShutdown closes every open stream at graceful shutdown.
        sseShutdown chan struct{}
        sseOnce     sync.Once
}

// New builds the server: templates parsed, icons loaded, router mounted.
func New(deps Dependencies, cfg Config) (*Server, error) {
        if deps.DB == nil {
                return nil, errors.New("webapp needs a database pool")
        }
        if len(deps.JWTSecret) == 0 {
                return nil, errors.New("webapp needs the JWT secret")
        }
        if cfg.Logger == nil {
                cfg.Logger = slog.New(slog.NewJSONHandler(os.Stdout, nil))
        }
        templates, err := loadTemplates(frontend.Files(), cfg.DisplayZone)
        if err != nil {
                return nil, err
        }
        s := &Server{
                cfg:           cfg,
                log:           cfg.Logger,
                auth:          auth.NewService(deps.DB, deps.JWTSecret, deps.AuthDefaults),
                limiter:       ratelimit.New(deps.Redis, cfg.Logger),
                jwtSecret:     deps.JWTSecret,
                db:            deps.DB,
                redis:         deps.Redis,
                orders:        deps.Orders,
                tracking:      deps.Tracking,
                supportSvc:    deps.Support,
                payments:      deps.Payments,
                dispatchSvc:   deps.Dispatch,
                enqueue:       deps.Enqueue,
                supportPerMin: deps.SupportPerMin,
                mockPay:       deps.MockPay,
                displayZone:   deps.DisplayZone,
                cityLat:       deps.CityLat,
                cityLng:       deps.CityLng,
                templates:     templates,
                viewLoader:    newViewerLoader(deps.DB),
                sseShutdown:   make(chan struct{}),
        }
        s.routes = s.buildRouter()
        return s, nil
}

// ShutdownSSE closes the shared stream-shutdown channel exactly once;
// the http server calls it from RegisterOnShutdown.
func (s *Server) ShutdownSSE() {
        s.sseOnce.Do(func() { close(s.sseShutdown) })
}

// Handler exposes the finished router for ListenAndServe and tests.
func (s *Server) Handler() http.Handler { return s.routes }

// buildRouter wires the whole web surface: the static bundle, the CSRF
// guard on every route, public auth pages, the admin area, error pages.
func (s *Server) buildRouter() http.Handler {
        r := chi.NewRouter()
        r.Use(middleware.RequestID)
        r.Use(s.requestLogger)
        r.Use(middleware.Recoverer)
        // every state-changing request passes the cross-origin check; safe
        // methods are always allowed (Go's CrossOriginProtection contract)
        r.Use(s.csrf.Handler)

        r.Get("/healthz", func(w http.ResponseWriter, r *http.Request) {
                w.WriteHeader(http.StatusOK)
                _, _ = w.Write([]byte("ok"))
        })
        r.Mount("/static", s.staticRoutes())

        // customer surface at the root: the browse list is the landing page
        r.Get("/", s.withViewer(s.browsePage))
        r.Get("/signup", s.withViewer(s.signupPage))
        r.Post("/signup", s.signupSubmit)
        r.Get("/signin", s.withViewer(s.signinPage))
        r.Post("/signin", s.signinSubmit)
        r.Post("/signout", s.signoutSubmit)
        r.Get("/cart", s.withViewer(s.cartPage))

        // patch 2: catalog browsing, cart, checkout, orders, support
        r.Get("/restaurants/{id}", s.withViewer(s.menuPage))
        r.Post("/cart/summary", s.withViewer(s.cartSummaryFragment))
        r.Get("/checkout", s.withViewer(s.checkoutPage))
        r.Post("/checkout", s.withViewer(s.checkoutSubmit))
        r.Get("/orders", s.withViewer(s.ordersPage))
        r.Get("/orders/{id}", s.withViewer(s.orderPage))
        r.Post("/orders/{id}/cancel", s.withViewer(s.orderCancel))
        r.Get("/orders/{id}/stream", s.withViewer(s.orderStream))
        r.Get("/support", s.withViewer(s.supportPage))
        r.Post("/support/ask", s.withViewer(s.supportAsk))

        // admin surface under /admin
        r.Get("/admin/login", s.withViewer(s.adminLoginPage))
        r.Post("/admin/login", s.adminLoginSubmit)
        r.Post("/admin/signout", s.signoutSubmit)
        r.Get("/admin", s.requireAdmin(s.adminHome))

        r.NotFound(s.notFound)
        return r
}

// staticRoutes serves the embedded bundle; the tree is pinned per
// deployment, so browsers may keep it for a day.
func (s *Server) staticRoutes() http.Handler {
        sub, err := fs.Sub(frontend.Files(), "static")
        if err != nil {
                // an embedded tree that misses its own subdirectory cannot boot
                panic(fmt.Sprintf("embed static tree: %v", err))
        }
        fileServer := http.StripPrefix("/static", http.FileServerFS(sub))
        return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
                w.Header().Set("Cache-Control", "public, max-age=86400")
                fileServer.ServeHTTP(w, r)
        })
}

// withViewer resolves the signed-in actor for every rendered page.
func (s *Server) withViewer(next http.HandlerFunc) http.HandlerFunc {
        return func(w http.ResponseWriter, r *http.Request) {
                s.runWithViewer(w, r, next)
        }
}

// requireAdmin answers 403 for signed-in non-admins and redirects the
// anonymous to the admin login with a return path.
func (s *Server) requireAdmin(next http.HandlerFunc) http.HandlerFunc {
        return func(w http.ResponseWriter, r *http.Request) {
                s.runWithViewer(w, r, func(w http.ResponseWriter, r *http.Request) {
                        viewer, ok := viewerFromContext(r.Context())
                        if !ok {
                                target := safeNext("/admin", r.URL.Query().Get("next"))
                                http.Redirect(w, r, "/admin/login?next="+urlQueryEscape(target), http.StatusSeeOther)
                                return
                        }
                        if viewer.Role != auth.RoleAdmin {
                                s.renderError(w, r, http.StatusForbidden, "You need an administrator account for this page.")
                                return
                        }
                        next(w, r)
                })
        }
}

// runWithViewer loads the viewer from the session cookie into the request
// context; a broken cookie degrades to anonymous.
func (s *Server) runWithViewer(w http.ResponseWriter, r *http.Request, next http.HandlerFunc) {
        ctx := r.Context()
        if raw, err := r.Cookie(sessionCookie); err == nil && raw.Value != "" {
                if claims, err := auth.ParseToken(s.jwtSecret, raw.Value); err == nil {
                        if id, err := uuid.Parse(claims.Subject); err == nil {
                                if viewer, err := s.viewLoader.load(r.Context(), id, claims.Role); err == nil {
                                        ctx = withViewer(ctx, viewer)
                                }
                        }
                }
        }
        next(w, r.WithContext(ctx))
}

// requestLogger logs one line per request at debug level; production
// noise stays off unless LOG_LEVEL=debug.
func (s *Server) requestLogger(next http.Handler) http.Handler {
        return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
                if s.log.Enabled(r.Context(), slog.LevelDebug) {
                        s.log.Debug("web request", "method", r.Method, "path", r.URL.Path,
                                "request_id", middleware.GetReqID(r.Context()))
                }
                next.ServeHTTP(w, r)
        })
}
