package server

import (
	"database/sql"
	"encoding/json"
	"log"
	"net"
	"net/http"

	"github.com/bpfel/nafin-toolbox/internal/apierror"
	"os"
	"strings"
	"time"

	"github.com/bpfel/nafin-toolbox/internal/auth"
	"github.com/bpfel/nafin-toolbox/internal/email"
	"github.com/bpfel/nafin-toolbox/internal/household"
	"github.com/bpfel/nafin-toolbox/internal/upkeep"
	"github.com/bpfel/nafin-toolbox/internal/vault"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/go-chi/cors"
)

type Server struct {
	router *chi.Mux
	db     *sql.DB
}

func New(db *sql.DB, emailSender email.Sender, encryptionKey []byte, appURL string) *Server {
	s := &Server{
		router: chi.NewRouter(),
		db:     db,
	}
	s.routes(emailSender, encryptionKey, appURL)
	return s
}

func (s *Server) routes(emailSender email.Sender, encryptionKey []byte, appURL string) {
	if encryptionKey == nil {
		log.Printf("WARNING: no ENCRYPTION_KEY, so 2FA cannot be enabled — and administrators, who must use it wherever it can be enabled, act on a password alone. Set ENCRYPTION_KEY (openssl rand -hex 32).")
	}
	allowedOrigins := getAllowedOrigins()

	s.router.Use(middleware.Logger)
	s.router.Use(middleware.Recoverer)
	s.router.Use(securityHeaders)
	s.router.Use(cors.Handler(cors.Options{
		AllowedOrigins:   allowedOrigins,
		AllowedMethods:   []string{"GET", "POST", "PUT", "DELETE", "OPTIONS"},
		AllowedHeaders:   []string{"Content-Type", "Authorization"},
		AllowCredentials: true,
	}))
	s.router.Use(originCheck(allowedOrigins))

	authStore := auth.NewStore(s.db)
	// Five tries at one account, twenty across all of them, per client per
	// quarter hour. See HandlerDeps.
	loginLimiter := auth.NewLoginRateLimiter(20, 15*time.Minute)
	loginAccountLimiter := auth.NewLoginRateLimiter(5, 15*time.Minute)
	setupLimiter := auth.NewLoginRateLimiter(5, 15*time.Minute)
	verifyEmailLimiter := auth.NewLoginRateLimiter(5, 15*time.Minute)
	verify2FALimiter := auth.NewLoginRateLimiter(10, 15*time.Minute)
	// Keyed by address or by account rather than by client, so none of these
	// three reads a forwarding header or needs the trusted proxies below.
	loginEmailLimiter := auth.NewLoginRateLimiter(30, time.Hour)
	verify2FAUserLimiter := auth.NewLoginRateLimiter(10, 15*time.Minute)
	passwordCheckLimiter := auth.NewLoginRateLimiter(5, 15*time.Minute)
	deviceLimiter := auth.NewLoginRateLimiter(5, 15*time.Minute)
	preloginLimiter := auth.NewLoginRateLimiter(100, 15*time.Minute)
	// Four figures change about four times a year between them; six sends an
	// hour is room to retry a bounced one without leaving a mail button open.
	remindLimiter := auth.NewLoginRateLimiter(6, time.Hour)
	if proxies := os.Getenv("TRUSTED_PROXIES"); proxies != "" {
		var cidrs []string
		for _, c := range strings.Split(proxies, ",") {
			c = strings.TrimSpace(c)
			if c == "" {
				continue
			}
			// A typo here used to be skipped without a word, and the proxy it
			// meant went untrusted: every visitor then looked like the proxy.
			if _, _, err := net.ParseCIDR(c); err != nil {
				log.Printf("TRUSTED_PROXIES: ignoring %q, which is not a CIDR such as 203.0.113.10/32", c)
				continue
			}
			cidrs = append(cidrs, c)
		}
		// Said once at start: an operator reading why every visitor shares one
		// address, or why a forged one was believed, starts here.
		log.Printf("trusting forwarded-for headers from %s", strings.Join(cidrs, ", "))
		authStore.SetTrustedProxies(cidrs)
		loginLimiter.SetTrustedProxies(cidrs)
		setupLimiter.SetTrustedProxies(cidrs)
		verifyEmailLimiter.SetTrustedProxies(cidrs)
		verify2FALimiter.SetTrustedProxies(cidrs)
		remindLimiter.SetTrustedProxies(cidrs)
		preloginLimiter.SetTrustedProxies(cidrs)
	}

	deps := &auth.HandlerDeps{
		Store:                authStore,
		LoginLimiter:         loginLimiter,
		LoginAccountLimiter:  loginAccountLimiter,
		SetupLimiter:         setupLimiter,
		VerifyEmailLimiter:   verifyEmailLimiter,
		Verify2FALimiter:     verify2FALimiter,
		LoginEmailLimiter:    loginEmailLimiter,
		Verify2FAUserLimiter: verify2FAUserLimiter,
		PasswordCheckLimiter: passwordCheckLimiter,
		DeviceLimiter:        deviceLimiter,
		PreloginLimiter:      preloginLimiter,
		EmailSender:          emailSender,
		EncryptionKey:        encryptionKey,
		AppURL:               appURL,
	}
	if wa, err := auth.NewWebAuthn(appURL); err != nil {
		log.Printf("passkeys unavailable at %s: %v", appURL, err)
	} else {
		deps.WebAuthn = wa
	}

	s.router.Route("/api", func(r chi.Router) {
		r.Use(maxBodySize(1 << 20)) // 1 MB

		// Public routes (no auth required)
		r.Get("/health", s.handleHealth)
		r.Post("/auth/prelogin", auth.HandlePrelogin(deps))
		r.Post("/auth/login", auth.HandleLogin(deps))
		r.Get("/auth/needs-setup", auth.HandleNeedsSetup(deps))
		r.Post("/auth/setup", auth.HandleSetup(deps))
		r.Post("/auth/verify-email", auth.HandleVerifyEmail(deps))
		r.Post("/auth/invitation", auth.HandleInvitationEmail(deps))
		r.Post("/auth/verify-2fa", auth.HandleVerify2FA(deps))
		r.With(auth.RequirePasskeys(deps)).Post("/auth/passkeys/login/begin", auth.HandlePasskeyLoginBegin(deps))
		r.With(auth.RequirePasskeys(deps)).Post("/auth/passkeys/login/finish", auth.HandlePasskeyLoginFinish(deps))

		// Protected routes (require auth)
		r.Group(func(r chi.Router) {
			r.Use(auth.RequireAuth(authStore))
			r.Use(auth.RequireEnrolment(deps))
			r.Get("/auth/me", auth.HandleMe)
			r.Post("/auth/logout", auth.HandleLogout(deps))
			r.Post("/auth/logout-everywhere", auth.HandleLogoutEverywhere(deps))
			r.Post("/auth/change-password", auth.HandleChangePassword(deps))
			r.Post("/auth/upgrade", auth.HandleUpgrade(deps))
			r.Post("/auth/renew-keys", auth.HandleRenewKeys(deps))
			r.Get("/auth/settings", auth.HandleGetSettings(deps))

			// 2FA management
			r.Post("/auth/2fa/setup", auth.HandleSetup2FA(deps))
			r.Post("/auth/2fa/confirm", auth.HandleConfirm2FA(deps))
			r.Delete("/auth/2fa", auth.HandleDisable2FA(deps))
			r.Post("/auth/2fa/recovery-codes", auth.HandleRegenerateRecoveryCodes(deps))

			// Passkeys, once an admin has allowed them. Removing one is
			// always possible, so nobody is stuck with a passkey they no
			// longer want because the switch went off.
			r.Delete("/auth/passkeys/{id}", auth.HandleDeletePasskey(deps))
			r.Group(func(r chi.Router) {
				r.Use(auth.RequirePasskeys(deps))
				r.Get("/auth/passkeys", auth.HandleListPasskeys(deps))
				r.Post("/auth/passkeys/register/begin", auth.HandlePasskeyRegisterBegin(deps))
				r.Post("/auth/passkeys/register/finish", auth.HandlePasskeyRegisterFinish(deps))
				r.Post("/auth/passkeys/unlock/begin", auth.HandlePasskeyUnlockBegin(deps))
				r.Post("/auth/passkeys/unlock/finish", auth.HandlePasskeyUnlockFinish(deps))
				r.Put("/auth/passkeys/{id}/vault-key", auth.HandlePasskeyVaultKey(deps))
			})

			// Account management
			r.Delete("/auth/account", auth.HandleDeleteAccount(deps))

			// Admin routes
			r.Post("/auth/invite", auth.HandleInvite(deps))
			r.Get("/auth/users", auth.HandleListUsers(deps))
			r.Delete("/auth/users/{id}", auth.HandleAdminDeleteUser(deps))
			r.Post("/auth/users/{id}/reset-password", auth.HandleAdminResetPassword(deps))
			r.Delete("/auth/users/{id}/2fa", auth.HandleAdminRemove2FA(deps))
			r.Post("/auth/resend-verification/{id}", auth.HandleResendVerification(deps))
			r.Post("/auth/settings/require-2fa", auth.HandleAdminRequire2FA(deps))
			r.Post("/auth/settings/allow-passkeys", auth.HandleAdminAllowPasskeys(deps))
			r.Get("/auth/audit-logs", auth.HandleListAuditLogs(deps))
			r.Get("/auth/lockouts", auth.HandleListLockouts(deps))
			r.Post("/auth/lockouts/clear", auth.HandleClearLockouts(deps))

			r.Post("/upkeep/remind", upkeep.Handle(deps, remindLimiter))

			r.Route("/vault", vault.Routes(s.db))
			r.Route("/households", household.Routes(s.db))
		})
	})
}

func (s *Server) ListenAndServe(addr string) error {
	return http.ListenAndServe(addr, s.router)
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

// getAllowedOrigins reads CORS_ORIGINS env var (comma-separated) or defaults to localhost:3000.
func getAllowedOrigins() []string {
	env := os.Getenv("CORS_ORIGINS")
	if env == "" {
		return []string{"http://localhost:3000"}
	}
	var origins []string
	for _, o := range strings.Split(env, ",") {
		o = strings.TrimSpace(o)
		if o != "" {
			origins = append(origins, o)
		}
	}
	if len(origins) == 0 {
		return []string{"http://localhost:3000"}
	}
	return origins
}

// originCheck rejects state-changing requests (POST/PUT/DELETE) whose Origin header
// is present but not in the allowed list. This is the OWASP-recommended CSRF
// defense for SPA + JSON APIs using SameSite cookies.
func originCheck(allowed []string) func(http.Handler) http.Handler {
	set := make(map[string]struct{}, len(allowed))
	for _, o := range allowed {
		set[o] = struct{}{}
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions {
				next.ServeHTTP(w, r)
				return
			}
			origin := r.Header.Get("Origin")
			if origin == "" {
				// No Origin header (e.g. same-origin, curl) — allow
				next.ServeHTTP(w, r)
				return
			}
			if _, ok := set[origin]; !ok {
				apierror.Write(w, apierror.Server, http.StatusForbidden, "origin not allowed")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "strict-origin-when-cross-origin")
		w.Header().Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
		next.ServeHTTP(w, r)
	})
}

func maxBodySize(n int64) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r.Body = http.MaxBytesReader(w, r.Body, n)
			next.ServeHTTP(w, r)
		})
	}
}
