package account

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/khaliullov/family-finance/internal/api/httpx"
	"github.com/khaliullov/family-finance/internal/auth"
	"github.com/khaliullov/family-finance/internal/domain"
)

// Handler exposes HTTP REST endpoints for account and card operations.
type Handler struct {
	service *Service
}

// NewHandler creates a new account HTTP Handler.
func NewHandler(service *Service) *Handler {
	return &Handler{service: service}
}

// RegisterRoutes registers all account and card endpoints on the provided ServeMux.
// Read routes permit owner, partner, and viewer; write routes strictly permit owner and partner.
func (h *Handler) RegisterRoutes(mux *http.ServeMux, authMw func(http.Handler) http.Handler) {
	readGuard := func(fn http.HandlerFunc) http.Handler {
		return authMw(auth.RequireReadRole(fn))
	}
	writeGuard := func(fn http.HandlerFunc) http.Handler {
		return authMw(auth.RequireWriteRole(fn))
	}

	register := func(prefix string) {
		// Accounts
		mux.Handle("GET "+prefix+"/accounts", readGuard(h.HandleListAccounts))
		mux.Handle("POST "+prefix+"/accounts", writeGuard(h.HandleCreateAccount))
		mux.Handle("GET "+prefix+"/accounts/{id}", readGuard(h.HandleGetAccount))
		mux.Handle("PATCH "+prefix+"/accounts/{id}", writeGuard(h.HandleUpdateAccount))
		mux.Handle("POST "+prefix+"/accounts/{id}/archive", writeGuard(h.HandleArchiveAccount))
		mux.Handle("DELETE "+prefix+"/accounts/{id}", writeGuard(h.HandleArchiveAccount))
		mux.Handle("GET "+prefix+"/accounts/{id}/balance", readGuard(h.HandleGetAccountBalance))

		// Cards linked to an account
		mux.Handle("GET "+prefix+"/accounts/{id}/cards", readGuard(h.HandleListAccountCards))
		mux.Handle("POST "+prefix+"/accounts/{id}/cards", writeGuard(h.HandleCreateCard))

		// Standalone Card operations
		mux.Handle("GET "+prefix+"/cards/{id}", readGuard(h.HandleGetCard))
		mux.Handle("PATCH "+prefix+"/cards/{id}", writeGuard(h.HandleUpdateCard))
		mux.Handle("POST "+prefix+"/cards/{id}/close", writeGuard(h.HandleCloseCard))
		mux.Handle("DELETE "+prefix+"/cards/{id}", writeGuard(h.HandleCloseCard))
	}

	register("/api/v1")
	register("")
}

func requireFamilyAndWriteRole(w http.ResponseWriter, r *http.Request) (familyID, userID uuid.UUID, role string, ok bool) {
	familyID, okFam := auth.FamilyIDFromContext(r.Context())
	userID, okUser := auth.UserIDFromContext(r.Context())
	if !okFam || !okUser || familyID == uuid.Nil || userID == uuid.Nil {
		httpx.WriteAPIError(w, r, httpx.Unauthorized("missing or invalid tenant family context"))
		return uuid.Nil, uuid.Nil, "", false
	}
	role, hasRole := auth.RoleFromContext(r.Context())
	if !hasRole || !auth.HasAllowedRole(role, auth.RoleOwner, auth.RolePartner) {
		httpx.WriteAPIError(w, r, httpx.Forbidden("insufficient family role permissions for this operation"))
		return uuid.Nil, uuid.Nil, "", false
	}
	return familyID, userID, role, true
}

func requireFamilyReadRole(w http.ResponseWriter, r *http.Request) (familyID uuid.UUID, ok bool) {
	familyID, okFam := auth.FamilyIDFromContext(r.Context())
	if !okFam || familyID == uuid.Nil {
		httpx.WriteAPIError(w, r, httpx.Unauthorized("missing or invalid tenant family context"))
		return uuid.Nil, false
	}
	role, hasRole := auth.RoleFromContext(r.Context())
	if !hasRole || !auth.HasAllowedRole(role, auth.RoleOwner, auth.RolePartner, auth.RoleViewer) {
		httpx.WriteAPIError(w, r, httpx.Forbidden("insufficient family role permissions for this operation"))
		return uuid.Nil, false
	}
	return familyID, true
}

// CreateAccountRequestBody represents the JSON payload to create an account.
type CreateAccountRequestBody struct {
	OwnerUserID      *uuid.UUID  `json:"owner_user_id,omitempty"`
	BankConnectionID *uuid.UUID  `json:"bank_connection_id,omitempty"`
	ExternalID       *string     `json:"external_id,omitempty"`
	Name             string      `json:"name"`
	Type             AccountType `json:"type"`
	Currency         string      `json:"currency"`
	CreditLimitMinor *int64      `json:"credit_limit_minor,omitempty"`
}

// HandleCreateAccount creates a new account for the authenticated family.
func (h *Handler) HandleCreateAccount(w http.ResponseWriter, r *http.Request) {
	familyID, currentUserID, role, ok := requireFamilyAndWriteRole(w, r)
	if !ok {
		return
	}

	var body CreateAccountRequestBody
	if err := httpx.DecodeStrictJSON(w, r, httpx.DefaultMaxJSONBodyBytes, &body); err != nil {
		handleError(w, r, err)
		return
	}

	ownerID := currentUserID
	if body.OwnerUserID != nil && *body.OwnerUserID != uuid.Nil {
		if *body.OwnerUserID != currentUserID && role != auth.RoleOwner {
			httpx.WriteAPIError(w, r, httpx.Forbidden("only family owners can create accounts attributed to another family member"))
			return
		}
		ownerID = *body.OwnerUserID
	}

	params := CreateAccountParams{
		BankConnectionID: body.BankConnectionID,
		OwnerUserID:      ownerID,
		ExternalID:       body.ExternalID,
		Name:             body.Name,
		Type:             body.Type,
		Currency:         body.Currency,
		CreditLimitMinor: body.CreditLimitMinor,
	}

	acc, err := h.service.CreateAccount(r.Context(), familyID, params)
	if err != nil {
		handleError(w, r, err)
		return
	}

	httpx.WriteJSON(w, http.StatusCreated, acc)
}

// HandleListAccounts lists accounts for the authenticated family.
func (h *Handler) HandleListAccounts(w http.ResponseWriter, r *http.Request) {
	familyID, ok := requireFamilyReadRole(w, r)
	if !ok {
		return
	}

	includeArchived := false
	if raw := strings.TrimSpace(r.URL.Query().Get("include_archived")); raw != "" {
		parsed, err := strconv.ParseBool(raw)
		if err != nil {
			httpx.WriteAPIError(w, r, httpx.BadRequest(httpx.CodeInvalidFilter, "invalid include_archived parameter", httpx.FieldError{
				Name:   "include_archived",
				Reason: "must be true or false",
			}))
			return
		}
		includeArchived = parsed
	}

	accounts, err := h.service.ListAccounts(r.Context(), familyID, includeArchived)
	if err != nil {
		handleError(w, r, err)
		return
	}

	if accounts == nil {
		accounts = []Account{}
	}

	httpx.WriteJSON(w, http.StatusOK, accounts)
}

// HandleGetAccount retrieves an account by ID.
func (h *Handler) HandleGetAccount(w http.ResponseWriter, r *http.Request) {
	familyID, ok := requireFamilyReadRole(w, r)
	if !ok {
		return
	}

	accountID, err := extractUUID(r, "id")
	if err != nil {
		httpx.WriteAPIError(w, r, httpx.BadRequest(httpx.CodeInvalidUUID, "invalid account UUID format", httpx.FieldError{
			Name:   "id",
			Reason: "must be a valid non-nil UUID",
		}))
		return
	}

	acc, err := h.service.GetAccount(r.Context(), familyID, accountID)
	if err != nil {
		handleError(w, r, err)
		return
	}

	httpx.WriteJSON(w, http.StatusOK, acc)
}

// HandleUpdateAccount updates mutable fields of an account.
func (h *Handler) HandleUpdateAccount(w http.ResponseWriter, r *http.Request) {
	familyID, _, _, ok := requireFamilyAndWriteRole(w, r)
	if !ok {
		return
	}

	accountID, err := extractUUID(r, "id")
	if err != nil {
		httpx.WriteAPIError(w, r, httpx.BadRequest(httpx.CodeInvalidUUID, "invalid account UUID format", httpx.FieldError{
			Name:   "id",
			Reason: "must be a valid non-nil UUID",
		}))
		return
	}

	var params UpdateAccountParams
	if err := httpx.DecodeStrictJSON(w, r, httpx.DefaultMaxJSONBodyBytes, &params); err != nil {
		handleError(w, r, err)
		return
	}

	acc, err := h.service.UpdateAccount(r.Context(), familyID, accountID, params)
	if err != nil {
		handleError(w, r, err)
		return
	}

	httpx.WriteJSON(w, http.StatusOK, acc)
}

// HandleArchiveAccount marks an account as archived.
func (h *Handler) HandleArchiveAccount(w http.ResponseWriter, r *http.Request) {
	familyID, _, _, ok := requireFamilyAndWriteRole(w, r)
	if !ok {
		return
	}

	accountID, err := extractUUID(r, "id")
	if err != nil {
		httpx.WriteAPIError(w, r, httpx.BadRequest(httpx.CodeInvalidUUID, "invalid account UUID format", httpx.FieldError{
			Name:   "id",
			Reason: "must be a valid non-nil UUID",
		}))
		return
	}

	if err := h.service.ArchiveAccount(r.Context(), familyID, accountID); err != nil {
		handleError(w, r, err)
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// HandleGetAccountBalance retrieves the balance breakdown for an account.
func (h *Handler) HandleGetAccountBalance(w http.ResponseWriter, r *http.Request) {
	familyID, ok := requireFamilyReadRole(w, r)
	if !ok {
		return
	}

	accountID, err := extractUUID(r, "id")
	if err != nil {
		httpx.WriteAPIError(w, r, httpx.BadRequest(httpx.CodeInvalidUUID, "invalid account UUID format", httpx.FieldError{
			Name:   "id",
			Reason: "must be a valid non-nil UUID",
		}))
		return
	}

	balance, err := h.service.GetBalance(r.Context(), familyID, accountID)
	if err != nil {
		handleError(w, r, err)
		return
	}

	httpx.WriteJSON(w, http.StatusOK, balance)
}

// CreateCardRequestBody represents the JSON payload to create a card.
type CreateCardRequestBody struct {
	OwnerUserID   *uuid.UUID    `json:"owner_user_id,omitempty"`
	ExternalID    *string       `json:"external_id,omitempty"`
	MaskedPAN     string        `json:"masked_pan"`
	DisplayName   string        `json:"display_name"`
	PaymentSystem PaymentSystem `json:"payment_system"`
	IsVirtual     bool          `json:"is_virtual"`
	IsPrimary     bool          `json:"is_primary"`
}

// HandleCreateCard creates a new card linked to an account.
func (h *Handler) HandleCreateCard(w http.ResponseWriter, r *http.Request) {
	familyID, currentUserID, role, ok := requireFamilyAndWriteRole(w, r)
	if !ok {
		return
	}

	accountID, err := extractUUID(r, "id")
	if err != nil {
		httpx.WriteAPIError(w, r, httpx.BadRequest(httpx.CodeInvalidUUID, "invalid account UUID format", httpx.FieldError{
			Name:   "id",
			Reason: "must be a valid non-nil UUID",
		}))
		return
	}

	var body CreateCardRequestBody
	if err := httpx.DecodeStrictJSON(w, r, httpx.DefaultMaxJSONBodyBytes, &body); err != nil {
		handleError(w, r, err)
		return
	}

	ownerID := currentUserID
	if body.OwnerUserID != nil && *body.OwnerUserID != uuid.Nil {
		if *body.OwnerUserID != currentUserID && role != auth.RoleOwner {
			httpx.WriteAPIError(w, r, httpx.Forbidden("only family owners can create cards attributed to another family member"))
			return
		}
		ownerID = *body.OwnerUserID
	}

	params := CreateCardParams{
		AccountID:     accountID,
		OwnerUserID:   ownerID,
		ExternalID:    body.ExternalID,
		MaskedPAN:     body.MaskedPAN,
		DisplayName:   body.DisplayName,
		PaymentSystem: body.PaymentSystem,
		IsVirtual:     body.IsVirtual,
		IsPrimary:     body.IsPrimary,
	}

	card, err := h.service.CreateCard(r.Context(), familyID, params)
	if err != nil {
		handleError(w, r, err)
		return
	}

	httpx.WriteJSON(w, http.StatusCreated, card)
}

// HandleListAccountCards lists cards linked to an account.
func (h *Handler) HandleListAccountCards(w http.ResponseWriter, r *http.Request) {
	familyID, ok := requireFamilyReadRole(w, r)
	if !ok {
		return
	}

	accountID, err := extractUUID(r, "id")
	if err != nil {
		httpx.WriteAPIError(w, r, httpx.BadRequest(httpx.CodeInvalidUUID, "invalid account UUID format", httpx.FieldError{
			Name:   "id",
			Reason: "must be a valid non-nil UUID",
		}))
		return
	}

	cards, err := h.service.ListCards(r.Context(), familyID, accountID)
	if err != nil {
		handleError(w, r, err)
		return
	}

	if cards == nil {
		cards = []Card{}
	}

	httpx.WriteJSON(w, http.StatusOK, cards)
}

// HandleGetCard retrieves a single card by ID.
func (h *Handler) HandleGetCard(w http.ResponseWriter, r *http.Request) {
	familyID, ok := requireFamilyReadRole(w, r)
	if !ok {
		return
	}

	cardID, err := extractUUID(r, "id")
	if err != nil {
		httpx.WriteAPIError(w, r, httpx.BadRequest(httpx.CodeInvalidUUID, "invalid card UUID format", httpx.FieldError{
			Name:   "id",
			Reason: "must be a valid non-nil UUID",
		}))
		return
	}

	card, err := h.service.GetCard(r.Context(), familyID, cardID)
	if err != nil {
		handleError(w, r, err)
		return
	}

	httpx.WriteJSON(w, http.StatusOK, card)
}

// HandleUpdateCard updates editable card attributes.
func (h *Handler) HandleUpdateCard(w http.ResponseWriter, r *http.Request) {
	familyID, _, _, ok := requireFamilyAndWriteRole(w, r)
	if !ok {
		return
	}

	cardID, err := extractUUID(r, "id")
	if err != nil {
		httpx.WriteAPIError(w, r, httpx.BadRequest(httpx.CodeInvalidUUID, "invalid card UUID format", httpx.FieldError{
			Name:   "id",
			Reason: "must be a valid non-nil UUID",
		}))
		return
	}

	var params UpdateCardParams
	if err := httpx.DecodeStrictJSON(w, r, httpx.DefaultMaxJSONBodyBytes, &params); err != nil {
		handleError(w, r, err)
		return
	}

	card, err := h.service.UpdateCard(r.Context(), familyID, cardID, params)
	if err != nil {
		handleError(w, r, err)
		return
	}

	httpx.WriteJSON(w, http.StatusOK, card)
}

// HandleCloseCard transitions a card to CLOSED status.
func (h *Handler) HandleCloseCard(w http.ResponseWriter, r *http.Request) {
	familyID, _, _, ok := requireFamilyAndWriteRole(w, r)
	if !ok {
		return
	}

	cardID, err := extractUUID(r, "id")
	if err != nil {
		httpx.WriteAPIError(w, r, httpx.BadRequest(httpx.CodeInvalidUUID, "invalid card UUID format", httpx.FieldError{
			Name:   "id",
			Reason: "must be a valid non-nil UUID",
		}))
		return
	}

	if err := h.service.CloseCard(r.Context(), familyID, cardID); err != nil {
		handleError(w, r, err)
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

func extractUUID(r *http.Request, paramName string) (uuid.UUID, error) {
	val := strings.TrimSpace(r.PathValue(paramName))
	if val == "" {
		// Fallback for direct handler invocation in unit tests
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		if len(parts) > 0 {
			val = parts[len(parts)-1]
			if (val == "balance" || val == "archive" || val == "cards" || val == "close") && len(parts) > 1 {
				val = parts[len(parts)-2]
			}
		}
	}
	id, err := uuid.Parse(val)
	if err != nil || id == uuid.Nil {
		return uuid.Nil, errors.New("invalid non-nil UUID")
	}
	return id, nil
}

func handleError(w http.ResponseWriter, r *http.Request, err error) {
	var apiErr *httpx.APIError
	if errors.As(err, &apiErr) {
		httpx.WriteAPIError(w, r, apiErr)
		return
	}

	switch {
	case errors.Is(err, ErrUnauthorized):
		httpx.WriteAPIError(w, r, httpx.Unauthorized("unauthorized family operation"))
	case errors.Is(err, ErrAccountNotFound):
		httpx.WriteAPIError(w, r, httpx.NotFound("account not found"))
	case errors.Is(err, ErrCardNotFound):
		httpx.WriteAPIError(w, r, httpx.NotFound("card not found"))
	case errors.Is(err, ErrAccountArchived):
		httpx.WriteAPIError(w, r, httpx.Conflict("account is archived"))
	case errors.Is(err, ErrCardClosed):
		httpx.WriteAPIError(w, r, httpx.Conflict("card is closed"))
	case errors.Is(err, ErrHasFinancialHistory):
		httpx.WriteAPIError(w, r, httpx.Conflict("operation is not allowed on an entity with financial history"))
	case errors.Is(err, ErrInvalidAccountName):
		httpx.WriteAPIError(w, r, httpx.BadRequest(httpx.CodeValidationError, "invalid account name", httpx.FieldError{Name: "name", Reason: "must be 1 to 100 characters"}))
	case errors.Is(err, ErrInvalidAccountType):
		httpx.WriteAPIError(w, r, httpx.BadRequest(httpx.CodeValidationError, "invalid account type", httpx.FieldError{Name: "type", Reason: "unsupported account type"}))
	case errors.Is(err, ErrInvalidCardName):
		httpx.WriteAPIError(w, r, httpx.BadRequest(httpx.CodeValidationError, "invalid card display name", httpx.FieldError{Name: "display_name", Reason: "must not be empty"}))
	case errors.Is(err, ErrInvalidCardStatus):
		httpx.WriteAPIError(w, r, httpx.BadRequest(httpx.CodeValidationError, "invalid card status", httpx.FieldError{Name: "status", Reason: "must be ACTIVE, BLOCKED, or CLOSED"}))
	case errors.Is(err, ErrInvalidPaymentSystem):
		httpx.WriteAPIError(w, r, httpx.BadRequest(httpx.CodeValidationError, "invalid payment system", httpx.FieldError{Name: "payment_system", Reason: "must be MIR, VISA, MASTERCARD, or OTHER"}))
	case errors.Is(err, ErrInvalidMaskedPAN):
		httpx.WriteAPIError(w, r, httpx.BadRequest(httpx.CodeValidationError, "invalid masked PAN format", httpx.FieldError{Name: "masked_pan", Reason: "must be masked (e.g. *1234) and never a full card number"}))
	case errors.Is(err, ErrInvalidOwner), errors.Is(err, ErrCrossFamilyReference):
		httpx.WriteAPIError(w, r, httpx.BadRequest(httpx.CodeValidationError, "owner must be an active member of the family", httpx.FieldError{Name: "owner_user_id", Reason: "must reference an active family member"}))
	case errors.Is(err, ErrCurrencyMismatch):
		httpx.WriteAPIError(w, r, httpx.BadRequest(httpx.CodeValidationError, "currency mismatch between account and transaction"))
	case errors.Is(err, domain.ErrInvalidCurrency), errors.Is(err, domain.ErrUnsupportedCurrency):
		httpx.WriteAPIError(w, r, httpx.BadRequest(httpx.CodeValidationError, "invalid or unsupported ISO 4217 currency code", httpx.FieldError{Name: "currency", Reason: "must be a supported 3-letter ISO 4217 code"}))
	default:
		httpx.WriteAPIError(w, r, httpx.InternalError())
	}
}
