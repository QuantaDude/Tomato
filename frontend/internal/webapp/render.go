package webapp

import (
        "fmt"
        "html/template"
        "io/fs"
        "net/http"
        "path"
        "strings"
        "time"

        "github.com/quantadude/tomato/internal/auth"
)

// pageFiles are the templates the router renders; every one pairs with the
// base layouts and shared partials.
var pageFiles = []string{
        "templates/pages/signup.gohtml",
        "templates/pages/signin.gohtml",
        "templates/pages/admin-login.gohtml",
        "templates/pages/admin-home.gohtml",
        "templates/pages/error.gohtml",
        "templates/pages/browse.gohtml",
        "templates/pages/menu.gohtml",
        "templates/pages/cart.gohtml",
        "templates/pages/checkout.gohtml",
        "templates/pages/orders.gohtml",
        "templates/pages/order.gohtml",
        "templates/pages/support.gohtml",
}

// fragmentFiles are swap targets rendered without a layout.
var fragmentFiles = []string{
        "templates/fragments/cart-summary.gohtml",
        "templates/fragments/chat-turn.gohtml",
}

// baseFiles are the layouts and shared partials every page set parses.
var baseFiles = []string{
        "templates/layouts/base.gohtml",
        "templates/layouts/admin-base.gohtml",
        "templates/partials/field.gohtml",
        "templates/partials/summary.gohtml",
}

// Templates holds one parsed template set per page plus the icon set.
type Templates struct {
        pages     map[string]*template.Template
        fragments map[string]*template.Template
        icons     map[string]template.HTML
}

// loadTemplates parses the base layouts, the shared partials, every
// page and every fragment into separate template sets, and reads the
// icon SVGs for inlining. The zone feeds the `when` time function.
func loadTemplates(fsys fs.FS, zone *time.Location) (*Templates, error) {
        if zone == nil {
                zone = time.UTC
        }
        icons, err := loadIcons(fsys, "static/assets/icons")
        if err != nil {
                return nil, err
        }
        t := &Templates{
                pages:     map[string]*template.Template{},
                fragments: map[string]*template.Template{},
                icons:     icons,
        }
        funcs := func() template.FuncMap {
                return template.FuncMap{
                        "icon": t.iconFunc,
                        "dict": dict,
                        "inr":  inrMoney,
                        "when": func(ts time.Time) string { return formatWhen(ts, zone) },
                }
        }
        for _, page := range pageFiles {
                set := template.New(path.Base(page)).Funcs(funcs())
                files := append(append([]string{}, baseFiles...), page)
                if _, err := set.ParseFS(fsys, files...); err != nil {
                        return nil, fmt.Errorf("parse %s: %w", page, err)
                }
                t.pages[path.Base(page)] = set
        }
        for _, fragment := range fragmentFiles {
                set := template.New(path.Base(fragment)).Funcs(funcs())
                if _, err := set.ParseFS(fsys, fragment); err != nil {
                        return nil, fmt.Errorf("parse %s: %w", fragment, err)
                }
                t.fragments[path.Base(fragment)] = set
        }
        return t, nil
}

// dict builds a map from alternating key and value pairs, the usual Go
// template trick for passing many arguments into a partial.
func dict(kv ...any) map[string]any {
        out := make(map[string]any, len(kv)/2)
        for i := 0; i+1 < len(kv); i += 2 {
                if key, ok := kv[i].(string); ok {
                        out[key] = kv[i+1]
                }
        }
        return out
}

// loadIcons reads every icon SVG as safe HTML; the files are our own
// vendored assets, so no untrusted markup can enter through them.
func loadIcons(fsys fs.FS, dir string) (map[string]template.HTML, error) {
        icons := map[string]template.HTML{}
        matches, err := fs.Glob(fsys, dir+"/*.svg")
        if err != nil {
                return nil, err
        }
        for _, file := range matches {
                raw, err := fs.ReadFile(fsys, file)
                if err != nil {
                        return nil, err
                }
                name := strings.TrimSuffix(path.Base(file), ".svg")
                icons[name] = template.HTML(raw)
        }
        return icons, nil
}

// iconFunc returns the named icon's inline SVG; an unknown name renders
// nothing rather than failing the whole page.
func (t *Templates) iconFunc(name string) template.HTML { return t.icons[name] }

// renderPage writes a page with its status before the body.
func (s *Server) renderPage(w http.ResponseWriter, page string, status int, data any) {
        set, ok := s.templates.pages[page]
        if !ok {
                // a route naming a missing page is a programming error
                panic("webapp: unknown page template " + page)
        }
        w.WriteHeader(status)
        if err := set.ExecuteTemplate(w, page, data); err != nil {
                s.log.Error("render page", "page", page, "error", err)
        }
}

// renderFragment writes a layout-free swap target with its status.
func (s *Server) renderFragment(w http.ResponseWriter, fragment string, status int, data any) {
        set, ok := s.templates.fragments[fragment]
        if !ok {
                panic("webapp: unknown fragment template " + fragment)
        }
        w.WriteHeader(status)
        if err := set.ExecuteTemplate(w, fragment, data); err != nil {
                s.log.Error("render fragment", "fragment", fragment, "error", err)
        }
}

// renderError writes the shared error page with its status code.
func (s *Server) renderError(w http.ResponseWriter, r *http.Request, status int, message string) {
        s.renderPage(w, "error.gohtml", status, errorPage{
                Common:  s.common(r, "Error"),
                Status:  status,
                Message: message,
        })
}

// Common is the data every page template receives.
type Common struct {
        Title    string
        Viewer   *Viewer
        SignedIn bool
        IsAdmin  bool
}

// FormData carries submitted values and field errors back into a form.
type FormData struct {
        Values map[string]string
        Errors map[string]string
        // General is a form-level failure that belongs to no one field.
        General string
}

// HasErrors reports whether any field or form-level error exists.
func (f FormData) HasErrors() bool { return len(f.Errors) > 0 || f.General != "" }

// common builds the shared page data from the request's viewer.
func (s *Server) common(r *http.Request, title string) Common {
        c := Common{Title: title}
        if viewer, ok := viewerFromContext(r.Context()); ok {
                c.Viewer = &viewer
                c.SignedIn = true
                c.IsAdmin = viewer.Role == auth.RoleAdmin
        }
        return c
}

// formPage wraps a page that renders a form: common data plus the form.
type formPage struct {
        Common
        Form FormData
        Next string
}

// errorPage renders a plain-language error page.

// adminHomePage is the admin shell's data.
type adminHomePage struct{ Common }

type errorPage struct {
        Common
        Status  int
        Message string
}
