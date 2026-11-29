package auth

import (
	"errors"
	"net"
	"net/http"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/khaliullov/family-finance/internal/api/httpx"
)

type Handler struct {
	service        *Service
	limiter        RateLimiter
	rateLimits     RateLimitConfig
	trustedProxies []*net.IPNet
}

// NewHandler creates a new Handler with default in-memory rate limiting and no trusted proxies.
func NewHandler(service *Service) *Handler {
	return NewHandlerWithRateLimiter(service, nil, DefaultRateLimitConfig())
}

// NewHandlerWithRateLimiter creates a new Handler with custom rate limiter, config, and optional trusted proxy CIDRs/IPs.
func NewHandlerWithRateLimiter(service *Service, limiter RateLimiter, cfg RateLimitConfig, trustedProxies ...string) *Handler {
	if limiter == nil {
		limiter = NewBoundedMemoryRateLimiter(cfg.MaxEntries)
	}
	var parsedProxies []*net.IPNet
	for _, p := range trustedProxies {
		if ipNet, err := parseCIDRorIP(p); err == nil {
			parsedProxies = append(parsedProxies, ipNet)
		}
	}
	return &Handler{
		service:        service,
		limiter:        limiter,
		rateLimits:     cfg,
		trustedProxies: parsedProxies,
	}
}

// RegisterRoutes attaches authentication endpoints to the provided HTTP ServeMux.
func (h *Handler) RegisterRoutes(mux *http.ServeMux, authMw func(http.Handler) http.Handler) {
	register := func(prefix string) {
		mux.HandleFunc("POST "+prefix+"/register", h.HandleRegister)
		mux.HandleFunc("POST "+prefix+"/login", h.HandleLogin)
		mux.HandleFunc("POST "+prefix+"/refresh", h.HandleRefresh)
		mux.HandleFunc("POST "+prefix+"/logout", h.HandleLogout)

		// Authenticated user self-service endpoints (owner, partner, viewer)
		mux.Handle("GET "+prefix+"/me", authMw(RequireReadRole(http.HandlerFunc(h.HandleGetMe))))
		mux.Handle("GET "+prefix+"/sessions", authMw(RequireReadRole(http.HandlerFunc(h.HandleListSessions))))
		mux.Handle("DELETE "+prefix+"/sessions/{id}", authMw(RequireReadRole(http.HandlerFunc(h.HandleRevokeSession))))
	}

	register("/api/v1/auth")
	register("/auth")
}

func (h *Handler) HandleRegister(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		httpx.WriteAPIError(w, r, httpx.MethodNotAllowed("only POST is supported"))
		return
	}

	ip := h.extractClientIP(r)

	// Rate limit registration by IP
	if allowed, retryAfter := h.limiter.Allow(r.Context(), "register:ip:"+ip, h.rateLimits.RegisterPerIPLimit, h.rateLimits.RegisterPerIPWindow); !allowed {
		w.Header().Set("Retry-After", strconv.Itoa(int(retryAfter.Seconds())+1))
		httpx.WriteAPIError(w, r, httpx.TooManyRequests("registration rate limit exceeded; please try again later"))
		return
	}

	var req RegisterRequest
	if err := httpx.DecodeStrictJSON(w, r, httpx.DefaultMaxJSONBodyBytes, &req); err != nil {
		writeDecodeOrAPIError(w, r, err)
		return
	}

	ua := r.UserAgent()

	res, err := h.service.Register(r.Context(), req, ua, ip)
	if err != nil {
		switch {
		case errors.Is(err, ErrEmailAlreadyExists):
			httpx.WriteAPIError(w, r, httpx.Conflict("email is already registered"))
		case errors.Is(err, ErrInvalidEmail):
			httpx.WriteAPIError(w, r, httpx.BadRequest(httpx.CodeValidationError, "invalid email address", httpx.FieldError{Name: "email", Reason: "must be a valid email address"}))
		case errors.Is(err, ErrPasswordTooShort):
			httpx.WriteAPIError(w, r, httpx.BadRequest(httpx.CodeValidationError, "password must be at least 10 characters long", httpx.FieldError{Name: "password", Reason: "must be between 10 and 128 characters"}))
		case errors.Is(err, ErrPasswordTooLong):
			httpx.WriteAPIError(w, r, httpx.BadRequest(httpx.CodeValidationError, "password cannot exceed 128 characters", httpx.FieldError{Name: "password", Reason: "must be between 10 and 128 characters"}))
		case errors.Is(err, ErrMissingRequiredField):
			httpx.WriteAPIError(w, r, httpx.BadRequest(httpx.CodeValidationError, "missing required registration fields"))
		default:
			httpx.WriteAPIError(w, r, httpx.InternalError())
		}
		return
	}

	httpx.WriteJSON(w, http.StatusCreated, res)
}

func (h *Handler) HandleLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		httpx.WriteAPIError(w, r, httpx.MethodNotAllowed("only POST is supported"))
		return
	}

	ip := h.extractClientIP(r)

	// 1. Rate limit login by IP
	if allowed, retryAfter := h.limiter.Allow(r.Context(), "login:ip:"+ip, h.rateLimits.LoginPerIPLimit, h.rateLimits.LoginPerIPWindow); !allowed {
		w.Header().Set("Retry-After", strconv.Itoa(int(retryAfter.Seconds())+1))
		httpx.WriteAPIError(w, r, httpx.TooManyRequests("login rate limit exceeded for this IP; please try again later"))
		return
	}

	var req LoginRequest
	if err := httpx.DecodeStrictJSON(w, r, httpx.DefaultMaxJSONBodyBytes, &req); err != nil {
		writeDecodeOrAPIError(w, r, err)
		return
	}

	normEmail := strings.ToLower(strings.TrimSpace(req.Email))
	if normEmail != "" {
		// 2. Rate limit login by account identifier (anti-enumeration: applies whether account exists or not)
		if allowed, retryAfter := h.limiter.Allow(r.Context(), "login:account:"+normEmail, h.rateLimits.LoginPerAccountLimit, h.rateLimits.LoginPerAccountWindow); !allowed {
			w.Header().Set("Retry-After", strconv.Itoa(int(retryAfter.Seconds())+1))
			httpx.WriteAPIError(w, r, httpx.TooManyRequests("login rate limit exceeded for this account; please try again later"))
			return
		}
	}

	// 3. Drop invalid password lengths before triggering expensive Argon2id computations
	if len(req.Password) < 10 || len(req.Password) > 128 {
		httpx.WriteAPIError(w, r, httpx.Unauthorized("invalid email or password"))
		return
	}

	ua := r.UserAgent()

	res, err := h.service.Login(r.Context(), req, ua, ip)
	if err != nil {
		if errors.Is(err, ErrInvalidCredentials) || errors.Is(err, ErrUserInactive) {
			httpx.WriteAPIError(w, r, httpx.Unauthorized("invalid email or password"))
			return
		}
		httpx.WriteAPIError(w, r, httpx.InternalError())
		return
	}

	httpx.WriteJSON(w, http.StatusOK, res)
}

func (h *Handler) HandleRefresh(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		httpx.WriteAPIError(w, r, httpx.MethodNotAllowed("only POST is supported"))
		return
	}

	ip := h.extractClientIP(r)

	// 1. Rate limit refresh by IP
	if allowed, retryAfter := h.limiter.Allow(r.Context(), "refresh:ip:"+ip, h.rateLimits.RefreshPerIPLimit, h.rateLimits.RefreshPerIPWindow); !allowed {
		w.Header().Set("Retry-After", strconv.Itoa(int(retryAfter.Seconds())+1))
		httpx.WriteAPIError(w, r, httpx.TooManyRequests("refresh rate limit exceeded for this IP; please try again later"))
		return
	}

	var req RefreshRequest
	if err := httpx.DecodeStrictJSON(w, r, httpx.DefaultMaxJSONBodyBytes, &req); err != nil {
		writeDecodeOrAPIError(w, r, err)
		return
	}

	// 2. Rate limit refresh by session token prefix if token provided
	if req.RefreshToken != "" {
		tokenHashPrefix := HashSessionToken(req.RefreshToken)[:16]
		if allowed, retryAfter := h.limiter.Allow(r.Context(), "refresh:token:"+tokenHashPrefix, h.rateLimits.RefreshTokenLimit, h.rateLimits.RefreshTokenWindow); !allowed {
			w.Header().Set("Retry-After", strconv.Itoa(int(retryAfter.Seconds())+1))
			httpx.WriteAPIError(w, r, httpx.TooManyRequests("refresh rate limit exceeded for this session; please try again later"))
			return
		}
	}

	ua := r.UserAgent()

	res, err := h.service.RefreshToken(r.Context(), req.RefreshToken, ua, ip)
	if err != nil {
		switch {
		case errors.Is(err, ErrSessionReplayDetected):
			httpx.WriteAPIError(w, r, httpx.Unauthorized("session revoked due to token reuse"))
		case errors.Is(err, ErrSessionNotFound), errors.Is(err, ErrSessionRevoked), errors.Is(err, ErrSessionExpired), errors.Is(err, ErrUserInactive):
			httpx.WriteAPIError(w, r, httpx.Unauthorized("invalid or expired refresh token"))
		default:
			httpx.WriteAPIError(w, r, httpx.InternalError())
		}
		return
	}

	httpx.WriteJSON(w, http.StatusOK, res)
}

func (h *Handler) HandleLogout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		httpx.WriteAPIError(w, r, httpx.MethodNotAllowed("only POST is supported"))
		return
	}

	var req LogoutRequest
	if err := httpx.DecodeOptionalStrictJSON(w, r, httpx.DefaultMaxJSONBodyBytes, &req); err != nil {
		writeDecodeOrAPIError(w, r, err)
		return
	}

	if strings.TrimSpace(req.RefreshToken) != "" {
		_ = h.service.Logout(r.Context(), req.RefreshToken)
	}

	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) HandleGetMe(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		httpx.WriteAPIError(w, r, httpx.MethodNotAllowed("only GET is supported"))
		return
	}

	userID, ok := UserIDFromContext(r.Context())
	if !ok {
		httpx.WriteAPIError(w, r, httpx.Unauthorized("unauthenticated request"))
		return
	}

	familyID, ok := FamilyIDFromContext(r.Context())
	if !ok {
		httpx.WriteAPIError(w, r, httpx.Unauthorized("no active family context"))
		return
	}

	profile, err := h.service.GetMe(r.Context(), userID, familyID)
	if err != nil {
		if errors.Is(err, ErrUserNotFound) {
			httpx.WriteAPIError(w, r, httpx.Unauthorized("authenticated user not found"))
			return
		}
		httpx.WriteAPIError(w, r, httpx.InternalError())
		return
	}

	httpx.WriteJSON(w, http.StatusOK, profile)
}

func (h *Handler) HandleListSessions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		httpx.WriteAPIError(w, r, httpx.MethodNotAllowed("only GET is supported"))
		return
	}

	userID, ok := UserIDFromContext(r.Context())
	if !ok {
		httpx.WriteAPIError(w, r, httpx.Unauthorized("unauthenticated request"))
		return
	}

	sessions, err := h.service.ListSessions(r.Context(), userID)
	if err != nil {
		httpx.WriteAPIError(w, r, httpx.InternalError())
		return
	}

	if sessions == nil {
		sessions = []SessionDTO{}
	}

	httpx.WriteJSON(w, http.StatusOK, sessions)
}

func (h *Handler) HandleRevokeSession(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		httpx.WriteAPIError(w, r, httpx.MethodNotAllowed("only DELETE is supported"))
		return
	}

	userID, ok := UserIDFromContext(r.Context())
	if !ok {
		httpx.WriteAPIError(w, r, httpx.Unauthorized("unauthenticated request"))
		return
	}

	idStr := strings.TrimSpace(r.PathValue("id"))
	if idStr == "" {
		// Fallback extraction when handler is invoked directly without ServeMux pattern binding
		idx := strings.LastIndex(r.URL.Path, "/")
		if idx != -1 && idx < len(r.URL.Path)-1 {
			idStr = strings.TrimSpace(r.URL.Path[idx+1:])
		}
	}

	sessionID, err := uuid.Parse(idStr)
	if err != nil || sessionID == uuid.Nil {
		httpx.WriteAPIError(w, r, httpx.BadRequest(httpx.CodeInvalidUUID, "invalid session UUID", httpx.FieldError{
			Name:   "id",
			Reason: "must be a valid non-nil UUID",
		}))
		return
	}

	err = h.service.RevokeSession(r.Context(), userID, sessionID)
	if err != nil {
		if errors.Is(err, ErrSessionNotFound) {
			httpx.WriteAPIError(w, r, httpx.NotFound("session not found"))
			return
		}
		httpx.WriteAPIError(w, r, httpx.InternalError())
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

func writeDecodeOrAPIError(w http.ResponseWriter, r *http.Request, err error) {
	var apiErr *httpx.APIError
	if errors.As(err, &apiErr) {
		httpx.WriteAPIError(w, r, apiErr)
		return
	}
	httpx.WriteAPIError(w, r, httpx.BadRequest(httpx.CodeBadRequest, "malformed JSON request body"))
}

func (h *Handler) extractClientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = strings.TrimSpace(r.RemoteAddr)
	}

	remoteIP := net.ParseIP(host)

	// If no trusted proxies are configured or remote peer is not in trusted proxies,
	// do NOT trust X-Forwarded-For or X-Real-IP headers (prevents IP spoofing & rate-limit evasion).
	if len(h.trustedProxies) == 0 || remoteIP == nil || !h.isTrustedProxy(remoteIP) {
		return host
	}

	// Remote peer is a trusted reverse proxy (e.g. Caddy/NGINX). Inspect forwarding headers.
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		ips := strings.Split(xff, ",")
		if len(ips) > 0 {
			candidate := strings.TrimSpace(ips[0])
			if net.ParseIP(candidate) != nil {
				return candidate
			}
		}
	}

	if xrip := strings.TrimSpace(r.Header.Get("X-Real-IP")); xrip != "" {
		if net.ParseIP(xrip) != nil {
			return xrip
		}
	}

	return host
}

func (h *Handler) isTrustedProxy(ip net.IP) bool {
	for _, cidr := range h.trustedProxies {
		if cidr.Contains(ip) {
			return true
		}
	}
	return false
}
