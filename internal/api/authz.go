package api

import (
	"context"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"github.com/khaliullov/family-finance/internal/auth"
)

// Family membership roles stored in public.family_members.role.
const (
	RoleOwner   = "owner"
	RolePartner = "partner"
	RoleViewer  = "viewer"
)

// Principal represents the verified actor identity and active family context established
// exclusively by internal/auth.AuthMiddleware (never from client request bodies).
type Principal struct {
	UserID   uuid.UUID
	FamilyID uuid.UUID
	Role     string
}

// RequirePrincipal extracts the verified Principal from ctx or returns 401 Unauthorized.
func RequirePrincipal(ctx context.Context) (Principal, error) {
	userID, okUser := auth.UserIDFromContext(ctx)
	familyID, okFamily := auth.FamilyIDFromContext(ctx)
	if !okUser || !okFamily || userID == uuid.Nil || familyID == uuid.Nil {
		return Principal{}, Unauthorized("authentication and verified family membership required")
	}
	role, _ := auth.RoleFromContext(ctx)
	role = strings.ToLower(strings.TrimSpace(role))
	return Principal{
		UserID:   userID,
		FamilyID: familyID,
		Role:     role,
	}, nil
}

// RequireRoles verifies that p.Role is explicitly listed in allowed.
func RequireRoles(p Principal, allowed ...string) error {
	if p.UserID == uuid.Nil || p.FamilyID == uuid.Nil {
		return Unauthorized("authentication required")
	}
	for _, r := range allowed {
		if p.Role == strings.ToLower(strings.TrimSpace(r)) {
			return nil
		}
	}
	return Forbidden("insufficient family role permissions for this operation")
}

// RequireWriteAccess allows owner and partner roles and rejects viewer or unknown roles.
func RequireWriteAccess(p Principal) error {
	return RequireRoles(p, RoleOwner, RolePartner)
}

// RequireOwner allows only the family owner role.
func RequireOwner(p Principal) error {
	return RequireRoles(p, RoleOwner)
}

// CanMutatePersonalResource enforces personal resource ownership:
// family owners or the resource owner may mutate; viewers are always denied;
// partners cannot mutate another member's personal resource.
func CanMutatePersonalResource(p Principal, resourceOwnerUserID uuid.UUID) bool {
	if p.UserID == uuid.Nil || p.FamilyID == uuid.Nil {
		return false
	}
	switch p.Role {
	case RoleOwner:
		return true
	case RolePartner:
		return resourceOwnerUserID != uuid.Nil && p.UserID == resourceOwnerUserID
	default:
		return false
	}
}

// RequireRolesMiddleware wraps an authenticated handler and enforces explicit role authorization
// before handler logic executes.
func RequireRolesMiddleware(allowed ...string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			p, err := RequirePrincipal(r.Context())
			if err != nil {
				WriteError(w, r, err)
				return
			}
			if err := RequireRoles(p, allowed...); err != nil {
				WriteError(w, r, err)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}
