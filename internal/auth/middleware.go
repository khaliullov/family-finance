package auth

import (
	"context"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"github.com/khaliullov/family-finance/internal/api/httpx"
)

type contextKey string

const (
	claimsCtxKey   contextKey = "auth_claims"
	familyIDCtxKey contextKey = "auth_family_id"
	roleCtxKey     contextKey = "auth_role"
)

// Canonical family membership roles persisted in public.family_members.role.
const (
	RoleOwner   = "owner"
	RolePartner = "partner"
	RoleViewer  = "viewer"
)

// ClaimsFromContext extracts the parsed JWT Claims from request context.
func ClaimsFromContext(ctx context.Context) (*Claims, bool) {
	c, ok := ctx.Value(claimsCtxKey).(*Claims)
	return c, ok
}

// UserIDFromContext extracts authenticated UserID from request context.
func UserIDFromContext(ctx context.Context) (uuid.UUID, bool) {
	c, ok := ClaimsFromContext(ctx)
	if !ok || c == nil || c.UserID == uuid.Nil {
		return uuid.Nil, false
	}
	return c.UserID, true
}

// FamilyIDFromContext extracts current active FamilyID from request context.
func FamilyIDFromContext(ctx context.Context) (uuid.UUID, bool) {
	fID, ok := ctx.Value(familyIDCtxKey).(uuid.UUID)
	return fID, ok && fID != uuid.Nil
}

// RoleFromContext extracts current active family Role from request context.
func RoleFromContext(ctx context.Context) (string, bool) {
	r, ok := ctx.Value(roleCtxKey).(string)
	r = strings.ToLower(strings.TrimSpace(r))
	return r, ok && r != ""
}

// HasAllowedRole reports whether role (case-insensitive) matches any entry in allowed.
func HasAllowedRole(role string, allowed ...string) bool {
	norm := strings.ToLower(strings.TrimSpace(role))
	if norm == "" {
		return false
	}
	for _, candidate := range allowed {
		if norm == strings.ToLower(strings.TrimSpace(candidate)) {
			return true
		}
	}
	return false
}

// ContextWithFamilyAndUser attaches authenticated family and user identities to context for testing or internal dispatch.
func ContextWithFamilyAndUser(ctx context.Context, familyID, userID uuid.UUID, role string) context.Context {
	ctx = context.WithValue(ctx, familyIDCtxKey, familyID)
	ctx = context.WithValue(ctx, roleCtxKey, strings.ToLower(strings.TrimSpace(role)))
	ctx = context.WithValue(ctx, claimsCtxKey, &Claims{
		UserID:   userID,
		FamilyID: familyID,
		Role:     strings.ToLower(strings.TrimSpace(role)),
	})
	return ctx
}

// AuthMiddleware validates the Bearer access token and enforces tenant membership boundaries.
func AuthMiddleware(jwtMgr *JWTManager, repo Repository) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			authHeader := r.Header.Get("Authorization")
			if authHeader == "" {
				httpx.WriteAPIError(w, r, httpx.Unauthorized("missing Authorization header"))
				return
			}

			parts := strings.SplitN(authHeader, " ", 2)
			if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
				httpx.WriteAPIError(w, r, httpx.Unauthorized("invalid Authorization header format; expected Bearer <token>"))
				return
			}

			tokenStr := strings.TrimSpace(parts[1])
			if tokenStr == "" {
				httpx.WriteAPIError(w, r, httpx.Unauthorized("invalid or expired access token"))
				return
			}

			claims, err := jwtMgr.ValidateToken(tokenStr)
			if err != nil {
				httpx.WriteAPIError(w, r, httpx.Unauthorized("invalid or expired access token"))
				return
			}

			activeFamilyID := claims.FamilyID

			// Client-specified family context switching via X-Family-ID header (selector only; verified against DB below)
			targetFamilyHeader := strings.TrimSpace(r.Header.Get("X-Family-ID"))
			if targetFamilyHeader != "" {
				parsedFamilyID, err := uuid.Parse(targetFamilyHeader)
				if err != nil || parsedFamilyID == uuid.Nil {
					httpx.WriteAPIError(w, r, httpx.BadRequest(httpx.CodeInvalidUUID, "invalid X-Family-ID header format; expected non-nil UUID", httpx.FieldError{
						Name:   "X-Family-ID",
						Reason: "must be a valid non-nil UUID",
					}))
					return
				}
				activeFamilyID = parsedFamilyID
			}

			// Validate active family membership against database - never rely exclusively on potentially stale JWT claims!
			memberships, err := repo.GetFamilyMemberships(r.Context(), claims.UserID)
			if err != nil {
				httpx.WriteAPIError(w, r, httpx.InternalError())
				return
			}

			var isMember bool
			var activeRole string
			for _, m := range memberships {
				if m.FamilyID == activeFamilyID {
					isMember = true
					activeRole = strings.ToLower(strings.TrimSpace(m.Role))
					break
				}
			}

			if !isMember {
				httpx.WriteAPIError(w, r, httpx.Forbidden("user is not a member of the requested family"))
				return
			}

			ctx := context.WithValue(r.Context(), claimsCtxKey, claims)
			ctx = context.WithValue(ctx, familyIDCtxKey, activeFamilyID)
			ctx = context.WithValue(ctx, roleCtxKey, activeRole)

			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// RequireRoles enforces explicit family role authorization at the HTTP middleware boundary.
// Must be composed inside AuthMiddleware so user, family, and role are database-verified.
func RequireRoles(allowed ...string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if _, ok := UserIDFromContext(r.Context()); !ok {
				httpx.WriteAPIError(w, r, httpx.Unauthorized("authentication required"))
				return
			}
			if _, ok := FamilyIDFromContext(r.Context()); !ok {
				httpx.WriteAPIError(w, r, httpx.Unauthorized("missing active family context"))
				return
			}
			role, ok := RoleFromContext(r.Context())
			if !ok || !HasAllowedRole(role, allowed...) {
				httpx.WriteAPIError(w, r, httpx.Forbidden("insufficient family role permissions for this operation"))
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// RequireReadRole permits owner, partner, and viewer members of the verified active family.
func RequireReadRole(next http.Handler) http.Handler {
	return RequireRoles(RoleOwner, RolePartner, RoleViewer)(next)
}

// RequireWriteRole permits owner and partner members and explicitly denies viewer or unknown roles.
func RequireWriteRole(next http.Handler) http.Handler {
	return RequireRoles(RoleOwner, RolePartner)(next)
}

// RequireOwnerRole permits only family owners.
func RequireOwnerRole(next http.Handler) http.Handler {
	return RequireRoles(RoleOwner)(next)
}
