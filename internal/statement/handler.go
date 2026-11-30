package statement

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/khaliullov/family-finance/internal/api/httpx"
	"github.com/khaliullov/family-finance/internal/auth"
	"github.com/khaliullov/family-finance/internal/domain"
)

// Handler exposes HTTP REST endpoints for the statement ingestion workflow.
type Handler struct {
	service *Service
}

func NewHandler(service *Service) *Handler {
	return &Handler{service: service}
}

// RegisterRoutes registers all statement import routes on the provided ServeMux.
// Read endpoints allow owner, partner, and viewer; write endpoints strictly require owner or partner.
func (h *Handler) RegisterRoutes(mux *http.ServeMux, authMw func(http.Handler) http.Handler) {
	readGuard := func(fn http.HandlerFunc) http.Handler {
		return authMw(auth.RequireReadRole(fn))
	}
	writeGuard := func(fn http.HandlerFunc) http.Handler {
		return authMw(auth.RequireWriteRole(fn))
	}

	register := func(prefix string) {
		mux.Handle("POST "+prefix+"/imports", writeGuard(h.HandleUploadStatement))
		mux.Handle("POST "+prefix+"/imports/upload", writeGuard(h.HandleUploadStatement))
		mux.Handle("GET "+prefix+"/imports", readGuard(h.HandleListImports))
		mux.Handle("GET "+prefix+"/imports/{id}", readGuard(h.HandleGetImport))
		mux.Handle("GET "+prefix+"/imports/{id}/preview", readGuard(h.HandleGetPreview))
		mux.Handle("PATCH "+prefix+"/imports/{id}/rows/{row_id}", writeGuard(h.HandleUpdateRow))
		mux.Handle("POST "+prefix+"/imports/{id}/approve", writeGuard(h.HandleApproveBatch))
		mux.Handle("POST "+prefix+"/imports/{id}/promote", writeGuard(h.HandlePromoteBatch))
		mux.Handle("POST "+prefix+"/imports/{id}/confirm", writeGuard(h.HandlePromoteBatch))
		mux.Handle("POST "+prefix+"/imports/{id}/cancel", writeGuard(h.HandleCancelBatch))
		mux.Handle("POST "+prefix+"/imports/{id}/override", writeGuard(h.HandleReconciliationOverride))
	}

	register("/api/v1")
	register("")
}

func requireReadContext(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	familyID, ok := auth.FamilyIDFromContext(r.Context())
	if !ok || familyID == uuid.Nil {
		httpx.WriteAPIError(w, r, httpx.Unauthorized("missing active family context"))
		return uuid.Nil, false
	}
	role, hasRole := auth.RoleFromContext(r.Context())
	if !hasRole || !auth.HasAllowedRole(role, auth.RoleOwner, auth.RolePartner, auth.RoleViewer) {
		httpx.WriteAPIError(w, r, httpx.Forbidden("insufficient family role permissions for this operation"))
		return uuid.Nil, false
	}
	return familyID, true
}

func requireWriteContext(w http.ResponseWriter, r *http.Request) (uuid.UUID, uuid.UUID, bool) {
	familyID, okFam := auth.FamilyIDFromContext(r.Context())
	userID, okUser := auth.UserIDFromContext(r.Context())
	if !okFam || !okUser || familyID == uuid.Nil || userID == uuid.Nil {
		httpx.WriteAPIError(w, r, httpx.Unauthorized("missing authenticated user or family context"))
		return uuid.Nil, uuid.Nil, false
	}
	role, hasRole := auth.RoleFromContext(r.Context())
	if !hasRole || !auth.HasAllowedRole(role, auth.RoleOwner, auth.RolePartner) {
		httpx.WriteAPIError(w, r, httpx.Forbidden("insufficient family role permissions for this operation"))
		return uuid.Nil, uuid.Nil, false
	}
	return familyID, userID, true
}

// writeStatementError maps known statement domain errors to safe static RFC 7807 Problems.
// Unknown or unexpected internal/database errors ALWAYS return a generic 500 without leaking SQL details.
func writeStatementError(w http.ResponseWriter, r *http.Request, err error) {
	var apiErr *httpx.APIError
	if errors.As(err, &apiErr) {
		httpx.WriteAPIError(w, r, apiErr)
		return
	}

	switch {
	case errors.Is(err, ErrBatchNotFound):
		httpx.WriteAPIError(w, r, httpx.NotFound("statement import batch not found"))
	case errors.Is(err, ErrDocumentNotFound):
		httpx.WriteAPIError(w, r, httpx.NotFound("statement document not found"))
	case errors.Is(err, ErrStagedTransactionNotFound):
		httpx.WriteAPIError(w, r, httpx.NotFound("staged bank transaction not found"))
	case errors.Is(err, pgx.ErrNoRows):
		httpx.WriteAPIError(w, r, httpx.BadRequest(httpx.CodeValidationError, "referenced account or resource was not found in the active family"))
	case errors.Is(err, ErrTenantContextMismatch):
		httpx.WriteAPIError(w, r, httpx.Forbidden("tenant context violation"))
	case errors.Is(err, ErrFileTooLarge):
		httpx.WriteAPIError(w, r, httpx.PayloadTooLarge("uploaded file exceeds maximum size limit of 10 MB"))
	case errors.Is(err, ErrTooManyConcurrentImports):
		httpx.WriteAPIError(w, r, httpx.TooManyRequests("maximum concurrent statement imports reached for family"))
	case errors.Is(err, ErrBatchAlreadyCommitted):
		httpx.WriteAPIError(w, r, httpx.Conflict("statement import batch has already been committed"))
	case errors.Is(err, ErrRevisionMismatch):
		httpx.WriteAPIError(w, r, httpx.Conflict("statement import batch revision mismatch; review is out of date"))
	case errors.Is(err, ErrOverrideRequired):
		httpx.WriteAPIError(w, r, httpx.UnprocessableEntity("reconciliation discrepancy must be explicitly overridden before promotion"))
	case errors.Is(err, ErrUnresolvedStagedRows):
		httpx.WriteAPIError(w, r, httpx.UnprocessableEntity("one or more staged transactions require explicit user resolution"))
	case errors.Is(err, ErrReconciliationDiscrepancy):
		httpx.WriteAPIError(w, r, httpx.UnprocessableEntity("statement balance reconciliation failed: closing balance discrepancy detected"))
	case errors.Is(err, ErrParserNotFound):
		httpx.WriteAPIError(w, r, httpx.BadRequest(httpx.CodeValidationError, "no compatible parser found for statement format"))
	case errors.Is(err, ErrAccountArchived):
		httpx.WriteAPIError(w, r, httpx.BadRequest(httpx.CodeValidationError, "target account is archived and cannot receive statement imports"))
	case errors.Is(err, ErrBatchNotApproved):
		httpx.WriteAPIError(w, r, httpx.BadRequest(httpx.CodeValidationError, "statement import batch must be approved prior to promotion"))
	case errors.Is(err, ErrInvalidBatchState):
		httpx.WriteAPIError(w, r, httpx.BadRequest(httpx.CodeValidationError, "invalid statement import batch state for requested operation"))
	case errors.Is(err, ErrCannotCommitCancelled):
		httpx.WriteAPIError(w, r, httpx.BadRequest(httpx.CodeValidationError, "cancelled bank operations cannot be promoted to the financial ledger"))
	case errors.Is(err, ErrDuplicateSettlementTarget):
		httpx.WriteAPIError(w, r, httpx.BadRequest(httpx.CodeValidationError, "multiple staged rows cannot target the same pending transaction"))
	case errors.Is(err, ErrCurrencyMismatch):
		httpx.WriteAPIError(w, r, httpx.BadRequest(httpx.CodeValidationError, "target account currency does not match statement currency"))
	case errors.Is(err, ErrLineTooLong):
		httpx.WriteAPIError(w, r, httpx.BadRequest(httpx.CodeValidationError, "statement line length exceeds maximum permitted buffer size"))
	case errors.Is(err, ErrTooManyRows):
		httpx.WriteAPIError(w, r, httpx.BadRequest(httpx.CodeValidationError, "statement total rows exceed maximum permitted count"))
	case errors.Is(err, ErrRecordTooLarge):
		httpx.WriteAPIError(w, r, httpx.BadRequest(httpx.CodeValidationError, "statement record size exceeds maximum permitted limit"))
	case errors.Is(err, ErrMissingRequiredColumn):
		httpx.WriteAPIError(w, r, httpx.BadRequest(httpx.CodeValidationError, "statement is missing a required column"))
	case errors.Is(err, ErrAmbiguousAccountSelection), errors.Is(err, ErrMultiAccountAmbiguity):
		httpx.WriteAPIError(w, r, httpx.BadRequest(httpx.CodeValidationError, "statement contains ambiguous account selection"))
	case errors.Is(err, ErrAccountNotFoundInStatement):
		httpx.WriteAPIError(w, r, httpx.BadRequest(httpx.CodeValidationError, "target account not found in statement"))
	case errors.Is(err, ErrUnsupportedEncoding):
		httpx.WriteAPIError(w, r, httpx.BadRequest(httpx.CodeValidationError, "unsupported statement file encoding"))
	case errors.Is(err, ErrInvalidBookingStatus):
		httpx.WriteAPIError(w, r, httpx.BadRequest(httpx.CodeValidationError, "unknown or invalid booking status in statement"))
	case errors.Is(err, ErrMalformedDate):
		httpx.WriteAPIError(w, r, httpx.BadRequest(httpx.CodeValidationError, "malformed or unparseable transaction timestamp in statement"))
	case errors.Is(err, ErrMalformedCSVQuoting):
		httpx.WriteAPIError(w, r, httpx.BadRequest(httpx.CodeValidationError, "malformed CSV quotes or field boundaries"))
	default:
		httpx.WriteAPIError(w, r, httpx.InternalError())
	}
}

func isValidBatchStatusFilter(s string) bool {
	switch s {
	case BatchStatusUploaded, BatchStatusParsing, BatchStatusStaged, BatchStatusApproved,
		BatchStatusPromoting, BatchStatusCommitted, BatchStatusRejected, BatchStatusCancelled, BatchStatusFailed:
		return true
	default:
		return false
	}
}

// HandleUploadStatement processes multipart statement file uploads.
func (h *Handler) HandleUploadStatement(w http.ResponseWriter, r *http.Request) {
	familyID, userID, ok := requireWriteContext(w, r)
	if !ok {
		return
	}

	// Max 10 MiB upload limit enforced uniformly across HTTP transport, parser, service, and DB
	const maxUploadSize = int64(domain.MaxStatementUploadBytes)
	r.Body = http.MaxBytesReader(w, r.Body, maxUploadSize+64*1024)

	if err := r.ParseMultipartForm(maxUploadSize); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) || strings.Contains(err.Error(), "http: request body too large") {
			httpx.WriteAPIError(w, r, httpx.PayloadTooLarge("uploaded file exceeds maximum limit of 10 MB"))
			return
		}
		httpx.WriteAPIError(w, r, httpx.BadRequest(httpx.CodeBadRequest, "malformed multipart form data"))
		return
	}

	accountIDStr := strings.TrimSpace(r.FormValue("account_id"))
	if accountIDStr == "" {
		httpx.WriteAPIError(w, r, httpx.BadRequest(httpx.CodeValidationError, "missing required form field: account_id", httpx.FieldError{
			Name:   "account_id",
			Reason: "is required",
		}))
		return
	}
	accountID, err := uuid.Parse(accountIDStr)
	if err != nil || accountID == uuid.Nil {
		httpx.WriteAPIError(w, r, httpx.BadRequest(httpx.CodeInvalidUUID, "invalid account_id UUID format", httpx.FieldError{
			Name:   "account_id",
			Reason: "must be a valid non-nil UUID",
		}))
		return
	}

	file, fileHeader, err := r.FormFile("file")
	if err != nil {
		httpx.WriteAPIError(w, r, httpx.BadRequest(httpx.CodeValidationError, "missing or invalid file field in multipart form", httpx.FieldError{
			Name:   "file",
			Reason: "multipart file upload is required",
		}))
		return
	}
	defer file.Close()

	if fileHeader.Size == 0 {
		httpx.WriteAPIError(w, r, httpx.BadRequest(httpx.CodeValidationError, "uploaded statement file is empty", httpx.FieldError{
			Name:   "file",
			Reason: "file must not be empty",
		}))
		return
	}
	if fileHeader.Size > maxUploadSize {
		httpx.WriteAPIError(w, r, httpx.PayloadTooLarge("file exceeds 10 MB limit"))
		return
	}

	// Optional format parameter
	formatHint := strings.TrimSpace(r.FormValue("bank_format"))
	if formatHint == "" {
		formatHint = strings.TrimSpace(r.FormValue("format"))
	}
	var parser StatementParser
	if formatHint != "" {
		if p, ok := h.service.parsers.Get(formatHint); ok {
			parser = p
		} else {
			httpx.WriteAPIError(w, r, httpx.BadRequest(httpx.CodeInvalidFilter, "unsupported statement format", httpx.FieldError{
				Name:   "bank_format",
				Reason: "unsupported statement format identifier",
			}))
			return
		}
	}

	batch, err := h.service.UploadAndStage(
		r.Context(),
		familyID, userID, accountID,
		fileHeader.Filename,
		file,
		fileHeader.Size,
		parser,
	)
	if err != nil {
		writeStatementError(w, r, err)
		return
	}

	summary, err := h.service.GetImportSummary(r.Context(), familyID, batch.ID)
	if err != nil {
		httpx.WriteJSON(w, http.StatusCreated, batch)
		return
	}

	httpx.WriteJSON(w, http.StatusCreated, summary)
}

// HandleListImports returns a paginated list of statement batches for the authenticated family.
func (h *Handler) HandleListImports(w http.ResponseWriter, r *http.Request) {
	familyID, ok := requireReadContext(w, r)
	if !ok {
		return
	}

	page := 1
	limit := 20
	if pStr := strings.TrimSpace(r.URL.Query().Get("page")); pStr != "" {
		p, err := strconv.Atoi(pStr)
		if err != nil || p < 1 {
			httpx.WriteAPIError(w, r, httpx.BadRequest(httpx.CodeInvalidPagination, "invalid page query parameter", httpx.FieldError{
				Name:   "page",
				Reason: "must be a positive integer",
			}))
			return
		}
		page = p
	}
	if lStr := strings.TrimSpace(r.URL.Query().Get("limit")); lStr != "" {
		l, err := strconv.Atoi(lStr)
		if err != nil || l < 1 || l > 100 {
			httpx.WriteAPIError(w, r, httpx.BadRequest(httpx.CodeInvalidPagination, "invalid pagination limit", httpx.FieldError{
				Name:   "limit",
				Reason: "must be an integer between 1 and 100",
			}))
			return
		}
		limit = l
	}

	accountID, err := httpx.ParseOptionalQueryUUID(r, "account_id")
	if err != nil {
		writeStatementError(w, r, err)
		return
	}

	var status *string
	if st := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("status"))); st != "" {
		if !isValidBatchStatusFilter(st) {
			httpx.WriteAPIError(w, r, httpx.BadRequest(httpx.CodeInvalidFilter, "invalid status query filter", httpx.FieldError{
				Name:   "status",
				Reason: "must be a valid statement batch status",
			}))
			return
		}
		status = &st
	}

	history, err := h.service.ListImportHistory(r.Context(), familyID, accountID, status, page, limit)
	if err != nil {
		writeStatementError(w, r, err)
		return
	}

	httpx.WriteJSON(w, http.StatusOK, history)
}

// HandleGetImport returns the summary metadata of a single import batch.
func (h *Handler) HandleGetImport(w http.ResponseWriter, r *http.Request) {
	familyID, ok := requireReadContext(w, r)
	if !ok {
		return
	}

	batchID, err := httpx.ParsePathUUID(r, "id")
	if err != nil {
		writeStatementError(w, r, err)
		return
	}

	summary, err := h.service.GetImportSummary(r.Context(), familyID, batchID)
	if err != nil {
		writeStatementError(w, r, err)
		return
	}

	httpx.WriteJSON(w, http.StatusOK, summary)
}

// HandleGetPreview returns the complete preview with summary and staged rows.
func (h *Handler) HandleGetPreview(w http.ResponseWriter, r *http.Request) {
	familyID, ok := requireReadContext(w, r)
	if !ok {
		return
	}

	batchID, err := httpx.ParsePathUUID(r, "id")
	if err != nil {
		writeStatementError(w, r, err)
		return
	}

	preview, err := h.service.GetImportPreview(r.Context(), familyID, batchID)
	if err != nil {
		writeStatementError(w, r, err)
		return
	}

	httpx.WriteJSON(w, http.StatusOK, preview)
}

// HandleUpdateRow allows user modification of a staged row (category, classification, resolution).
func (h *Handler) HandleUpdateRow(w http.ResponseWriter, r *http.Request) {
	familyID, userID, ok := requireWriteContext(w, r)
	if !ok {
		return
	}

	batchID, err := httpx.ParsePathUUID(r, "id")
	if err != nil {
		writeStatementError(w, r, err)
		return
	}

	rowID, err := httpx.ParsePathUUID(r, "row_id")
	if err != nil {
		writeStatementError(w, r, err)
		return
	}

	var req UpdateStagedRowRequest
	if err := httpx.DecodeOptionalStrictJSON(w, r, httpx.DefaultMaxJSONBodyBytes, &req); err != nil {
		writeStatementError(w, r, err)
		return
	}

	// Validate resolution action if provided
	if req.ResolutionAction != nil {
		switch *req.ResolutionAction {
		case ResolutionActionPending, ResolutionActionCommit, ResolutionActionSkipDuplicate, ResolutionActionSkipCancelled, ResolutionActionApplySettlement, ResolutionActionReleasePending:
		default:
			httpx.WriteAPIError(w, r, httpx.BadRequest(httpx.CodeValidationError, "invalid resolution_action value", httpx.FieldError{
				Name:   "resolution_action",
				Reason: "unsupported resolution action",
			}))
			return
		}
	}

	summary, err := h.service.UpdateStagedRow(r.Context(), familyID, userID, batchID, rowID, req)
	if err != nil {
		writeStatementError(w, r, err)
		return
	}

	httpx.WriteJSON(w, http.StatusOK, summary)
}

// HandleApproveBatch records explicit user approval for the reviewed batch.
func (h *Handler) HandleApproveBatch(w http.ResponseWriter, r *http.Request) {
	familyID, userID, ok := requireWriteContext(w, r)
	if !ok {
		return
	}

	batchID, err := httpx.ParsePathUUID(r, "id")
	if err != nil {
		writeStatementError(w, r, err)
		return
	}

	var req ApproveBatchRequest
	if err := httpx.DecodeOptionalStrictJSON(w, r, httpx.DefaultMaxJSONBodyBytes, &req); err != nil {
		writeStatementError(w, r, err)
		return
	}

	summary, err := h.service.ApproveBatch(r.Context(), familyID, userID, batchID, req)
	if err != nil {
		writeStatementError(w, r, err)
		return
	}

	httpx.WriteJSON(w, http.StatusOK, summary)
}

// HandlePromoteBatch atomically commits approved staged transactions into the ledger.
func (h *Handler) HandlePromoteBatch(w http.ResponseWriter, r *http.Request) {
	familyID, userID, ok := requireWriteContext(w, r)
	if !ok {
		return
	}

	batchID, err := httpx.ParsePathUUID(r, "id")
	if err != nil {
		// Also check import_id for backwards compatibility
		if idStr := strings.TrimSpace(r.PathValue("import_id")); idStr != "" {
			if parsed, pErr := uuid.Parse(idStr); pErr == nil && parsed != uuid.Nil {
				batchID = parsed
				err = nil
			}
		}
	}
	if err != nil {
		writeStatementError(w, r, err)
		return
	}

	result, err := h.service.PromoteBatch(r.Context(), familyID, userID, batchID)
	if err != nil {
		writeStatementError(w, r, err)
		return
	}

	httpx.WriteJSON(w, http.StatusOK, result)
}

// HandleCancelBatch cancels a staged or approved import batch.
func (h *Handler) HandleCancelBatch(w http.ResponseWriter, r *http.Request) {
	familyID, userID, ok := requireWriteContext(w, r)
	if !ok {
		return
	}

	batchID, err := httpx.ParsePathUUID(r, "id")
	if err != nil {
		writeStatementError(w, r, err)
		return
	}

	summary, err := h.service.CancelBatch(r.Context(), familyID, userID, batchID)
	if err != nil {
		writeStatementError(w, r, err)
		return
	}

	httpx.WriteJSON(w, http.StatusOK, summary)
}

// HandleReconciliationOverride records an attributable user override for a closing balance discrepancy.
func (h *Handler) HandleReconciliationOverride(w http.ResponseWriter, r *http.Request) {
	familyID, userID, ok := requireWriteContext(w, r)
	if !ok {
		return
	}

	batchID, err := httpx.ParsePathUUID(r, "id")
	if err != nil {
		writeStatementError(w, r, err)
		return
	}

	var req ReconciliationOverrideRequest
	if err := httpx.DecodeStrictJSON(w, r, httpx.DefaultMaxJSONBodyBytes, &req); err != nil {
		writeStatementError(w, r, err)
		return
	}
	if strings.TrimSpace(req.Reason) == "" {
		httpx.WriteAPIError(w, r, httpx.BadRequest(httpx.CodeValidationError, "reconciliation override reason cannot be empty", httpx.FieldError{
			Name:   "reason",
			Reason: "must not be empty",
		}))
		return
	}

	err = h.service.CreateReconciliationOverride(r.Context(), familyID, userID, batchID, req.Reason)
	if err != nil {
		writeStatementError(w, r, err)
		return
	}

	summary, err := h.service.GetImportSummary(r.Context(), familyID, batchID)
	if err != nil {
		writeStatementError(w, r, err)
		return
	}

	httpx.WriteJSON(w, http.StatusOK, summary)
}
