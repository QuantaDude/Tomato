package webapp

import (
        "errors"
        "net/http"
        "regexp"
        "strings"

        "github.com/quantadude/tomato/internal/auth"
)

// emailPattern mirrors the API's register validation so the same address
// passes both surfaces (internal/httpapi keeps its own copy unexported).
var emailPattern = regexp.MustCompile(`^[^@\s]+@[^@\s]+\.[^@\s]+$`)

// validEmail matches the API's rule: an @, a dot and no spaces, 254 max.
func validEmail(email string) bool { return len(email) <= 254 && emailPattern.MatchString(email) }

// formValue reads one submitted field, trimmed like the API trims it.
func formValue(r *http.Request, name string) string {
        return strings.TrimSpace(r.PostFormValue(name))
}

// signupPage renders the customer registration form.
func (s *Server) signupPage(w http.ResponseWriter, r *http.Request) {
        next := safeNext("/", r.URL.Query().Get("next"))
        s.renderPage(w, "signup.gohtml", http.StatusOK, formPage{
                Common: s.common(r, "Create your account"),
                Next:   next,
        })
}

// signupSubmit validates and creates a customer, then signs them in. The
// role is fixed on the server: web registration never creates anything
// but customer accounts.
func (s *Server) signupSubmit(w http.ResponseWriter, r *http.Request) {
        next := safeNext("/", formValue(r, "next"))
        form := FormData{Values: map[string]string{
                "name":     formValue(r, "name"),
                "email":    strings.ToLower(formValue(r, "email")),
                "password": r.PostFormValue("password"),
        }}
        status := http.StatusBadRequest
        render := func() {
                s.renderPage(w, "signup.gohtml", status, formPage{
                        Common: s.common(r, "Create your account"),
                        Form:   form,
                        Next:   next,
                })
        }
        if !s.allowRegister(w, r) {
                return
        }

        // the API's exact register rules, minus the role (fixed customer)
        // and the optional location (the profile default covers it)
        form.Errors = map[string]string{}
        if form.Values["name"] == "" || len(form.Values["name"]) > 200 {
                form.Errors["name"] = "Enter your name (up to 200 characters)."
        }
        if !validEmail(form.Values["email"]) {
                form.Errors["email"] = "Enter a valid email address."
        }
        // bcrypt hashes at most 72 bytes of input
        if len(form.Values["password"]) < 8 || len(form.Values["password"]) > 72 {
                form.Errors["password"] = "Use 8 to 72 characters."
        }
        if len(form.Errors) > 0 {
                render()
                return
        }

        _, err := s.auth.Register(r.Context(), auth.RegisterInput{
                Email:    form.Values["email"],
                Password: form.Values["password"],
                Name:     form.Values["name"],
                Role:     auth.RoleCustomer,
        })
        if errors.Is(err, auth.ErrEmailTaken) {
                status = http.StatusConflict
                form.Errors["email"] = "This email is already registered — try signing in."
                render()
                return
        }
        if err != nil {
                s.log.Error("web register failed", "error", err)
                s.renderError(w, r, http.StatusInternalServerError, "We could not create your account. Please try again.")
                return
        }

        // registration succeeded: sign the new customer straight in
        result, err := s.auth.Login(r.Context(), form.Values["email"], form.Values["password"])
        if err != nil {
                // the account exists; landing on sign-in is the honest fallback
                http.Redirect(w, r, "/signin?next="+urlQueryEscape(next), http.StatusSeeOther)
                return
        }
        setSessionCookie(w, result.Token, s.cfg.CookieSecure)
        http.Redirect(w, r, next, http.StatusSeeOther)
}

// signinPage renders the customer sign-in form.
func (s *Server) signinPage(w http.ResponseWriter, r *http.Request) {
        next := safeNext("/", r.URL.Query().Get("next"))
        s.renderPage(w, "signin.gohtml", http.StatusOK, formPage{
                Common: s.common(r, "Sign in"),
                Next:   next,
        })
}

// signinSubmit verifies credentials and sets the session cookie. A failed
// attempt re-renders the form with the credentials kept out of the page.
func (s *Server) signinSubmit(w http.ResponseWriter, r *http.Request) {
        next := safeNext("/", formValue(r, "next"))
        email := strings.ToLower(formValue(r, "email"))
        password := r.PostFormValue("password")

        // the login window is keyed by client IP plus email, folded to
        // lowercase exactly as Login does (DECISIONS 80, 90)
        if !s.allowLogin(w, r, email, "signin.gohtml", "Sign in") {
                return
        }

        var form FormData
        if email == "" || password == "" {
                form = FormData{Values: map[string]string{"email": email}, Errors: map[string]string{}}
                if email == "" {
                        form.Errors["email"] = "Enter your email address."
                }
                if password == "" {
                        form.Errors["password"] = "Enter your password."
                }
                s.renderPage(w, "signin.gohtml", http.StatusBadRequest, formPage{
                        Common: s.common(r, "Sign in"),
                        Form:   form,
                        Next:   next,
                })
                return
        }

        result, err := s.auth.Login(r.Context(), email, password)
        if errors.Is(err, auth.ErrInvalidCredentials) {
                form = FormData{
                        Values:  map[string]string{"email": email},
                        Errors:  map[string]string{},
                        General: "That email and password combination is not right.",
                }
                s.renderPage(w, "signin.gohtml", http.StatusUnauthorized, formPage{
                        Common: s.common(r, "Sign in"),
                        Form:   form,
                        Next:   next,
                })
                return
        }
        if err != nil {
                s.log.Error("web login failed", "error", err)
                s.renderError(w, r, http.StatusInternalServerError, "We could not sign you in. Please try again.")
                return
        }
        setSessionCookie(w, result.Token, s.cfg.CookieSecure)
        http.Redirect(w, r, next, http.StatusSeeOther)
}

// signoutSubmit clears the session cookie from any signed-in role.
func (s *Server) signoutSubmit(w http.ResponseWriter, r *http.Request) {
        clearSessionCookie(w, s.cfg.CookieSecure)
        http.Redirect(w, r, "/", http.StatusSeeOther)
}

// adminLoginPage renders the administrator sign-in form.
func (s *Server) adminLoginPage(w http.ResponseWriter, r *http.Request) {
        next := safeNext("/admin", r.URL.Query().Get("next"))
        s.renderPage(w, "admin-login.gohtml", http.StatusOK, formPage{
                Common: s.common(r, "Admin sign in"),
                Next:   next,
        })
}

// adminLoginSubmit signs an administrator in; any other role is refused
// with the cookie unset.
func (s *Server) adminLoginSubmit(w http.ResponseWriter, r *http.Request) {
        next := safeNext("/admin", formValue(r, "next"))
        email := strings.ToLower(formValue(r, "email"))
        password := r.PostFormValue("password")
        render := func(status int, form FormData) {
                s.renderPage(w, "admin-login.gohtml", status, formPage{
                        Common: s.common(r, "Admin sign in"),
                        Form:   form,
                        Next:   next,
                })
        }

        if !s.allowLogin(w, r, email, "admin-login.gohtml", "Admin sign in") {
                return
        }
        if email == "" || password == "" {
                form := FormData{Values: map[string]string{"email": email}, Errors: map[string]string{}}
                if email == "" {
                        form.Errors["email"] = "Enter your administrator email."
                }
                if password == "" {
                        form.Errors["password"] = "Enter the password."
                }
                render(http.StatusBadRequest, form)
                return
        }

        result, err := s.auth.Login(r.Context(), email, password)
        if errors.Is(err, auth.ErrInvalidCredentials) {
                render(http.StatusUnauthorized, FormData{
                        Values:  map[string]string{"email": email},
                        Errors:  map[string]string{},
                        General: "That email and password combination is not right.",
                })
                return
        }
        if err != nil {
                s.log.Error("web admin login failed", "error", err)
                s.renderError(w, r, http.StatusInternalServerError, "We could not sign you in. Please try again.")
                return
        }
        if result.Role != auth.RoleAdmin {
                render(http.StatusForbidden, FormData{
                        Values:  map[string]string{"email": email},
                        Errors:  map[string]string{},
                        General: "This account is not an administrator.",
                })
                return
        }
        setSessionCookie(w, result.Token, s.cfg.CookieSecure)
        http.Redirect(w, r, next, http.StatusSeeOther)
}

// adminHome renders the admin shell: the dashboard panels arrive in the
// admin patch; the shell, sign-in and role gate live here already.
func (s *Server) adminHome(w http.ResponseWriter, r *http.Request) {
        s.renderPage(w, "admin-home.gohtml", http.StatusOK, adminHomePage{Common: s.common(r, "Operations")})
}

// notFound renders the shared 404 page.
func (s *Server) notFound(w http.ResponseWriter, r *http.Request) {
        s.renderError(w, r, http.StatusNotFound, "We can't find that page.")
}
