package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/khaliullov/family-finance/internal/analytics"
	"github.com/khaliullov/family-finance/internal/categorizer"
	"github.com/khaliullov/family-finance/internal/database"
	"github.com/khaliullov/family-finance/internal/domain"
	"github.com/khaliullov/family-finance/internal/transfermatch"
)

const (
	// MaxCategoryHierarchyDepth caps custom category trees (root=1, child=2, grandchild=3).
	MaxCategoryHierarchyDepth = 3
	// MaxCategoryTraversalHops defensively bounds parent walks against corrupt data.
	MaxCategoryTraversalHops = 16
	// MaxSplitsPerTransaction prevents unbounded split replacement payloads.
	MaxSplitsPerTransaction = 50
	// MaxCommentRunes caps user_comment length on accounting entries.
	MaxCommentRunes = 1000
	// MaxReasonRunes caps audit/override reason strings.
	MaxReasonRunes = 500
)

var hexColorPattern = regexp.MustCompile(`^#[0-9A-Fa-f]{6}$`)

// MutationService orchestrates Stage 4.3 financial mutations, category hierarchy & archival,
// manual transactions, atomic splits, and transactional delegation to Stage 3 services.
type MutationService struct {
	pool        *pgxpool.Pool
	categorizer *categorizer.Service
	transfers   *transfermatch.Service
}

// NewMutationService constructs a MutationService with explicit dependencies.
func NewMutationService(
	pool *pgxpool.Pool,
	catSvc *categorizer.Service,
	tmSvc *transfermatch.Service,
) *MutationService {
	return &MutationService{
		pool:        pool,
		categorizer: catSvc,
		transfers:   tmSvc,
	}
}

// EntryMutationDTO is the explicit response wire DTO for accounting entry mutations
// (manual category overrides, manual transactions, and split lines).
type EntryMutationDTO struct {
	ID                   uuid.UUID  `json:"id"`
	BankTransactionID    *uuid.UUID `json:"bank_transaction_id,omitempty"`
	AccountID            uuid.UUID  `json:"account_id"`
	CategoryID           *uuid.UUID `json:"category_id,omitempty"`
	CategorySource       string     `json:"category_source"`
	CategorizedByRuleID  *uuid.UUID `json:"categorized_by_rule_id,omitempty"`
	CategorizationReason *string    `json:"categorization_reason,omitempty"`
	CategorizedAt        *time.Time `json:"categorized_at,omitempty"`
	TransferMatchID      *uuid.UUID `json:"transfer_match_id,omitempty"`
	AmountMinor          int64      `json:"amount_minor"`
	Currency             string     `json:"currency"`
	Classification       string     `json:"classification"`
	PayerUserID          *uuid.UUID `json:"payer_user_id,omitempty"`
	BeneficiaryType      string     `json:"beneficiary_type"`
	EntryTime            time.Time  `json:"entry_time"`
	UserComment          *string    `json:"user_comment,omitempty"`
	IsSplit              bool       `json:"is_split"`
	IsManual             bool       `json:"is_manual"`
	CreatedAt            time.Time  `json:"created_at"`
	UpdatedAt            time.Time  `json:"updated_at"`
}

// TransactionSplitsDTO is the explicit response DTO for split replacement and removal.
type TransactionSplitsDTO struct {
	BankTransactionID uuid.UUID          `json:"bank_transaction_id"`
	AccountID         uuid.UUID          `json:"account_id"`
	TotalAmountMinor  int64              `json:"total_amount_minor"`
	Currency          string             `json:"currency"`
	IsSplit           bool               `json:"is_split"`
	Entries           []EntryMutationDTO `json:"entries"`
}

// SplitItemInput represents a single validated split line in PUT /api/v1/transactions/{id}/splits.
type SplitItemInput struct {
	AmountMinor     int64      `json:"amount_minor"`
	CategoryID      *uuid.UUID `json:"category_id,omitempty"`
	Classification  string     `json:"classification,omitempty"`
	PayerUserID     *uuid.UUID `json:"payer_user_id,omitempty"`
	BeneficiaryType string     `json:"beneficiary_type,omitempty"`
	UserComment     *string    `json:"user_comment,omitempty"`
}

// CreateManualTransactionInput is the strict write DTO for POST /api/v1/transactions/manual.
type CreateManualTransactionInput struct {
	AccountID       uuid.UUID  `json:"account_id"`
	AmountMinor     int64      `json:"amount_minor"`
	Currency        string     `json:"currency"`
	Classification  string     `json:"classification"`
	CategoryID      *uuid.UUID `json:"category_id,omitempty"`
	PayerUserID     *uuid.UUID `json:"payer_user_id,omitempty"`
	BeneficiaryType string     `json:"beneficiary_type,omitempty"`
	EntryTime       time.Time  `json:"entry_time"`
	UserComment     *string    `json:"user_comment,omitempty"`
}

// UpdateManualTransactionInput is the strict write DTO for PATCH /api/v1/transactions/manual/{id}.
type UpdateManualTransactionInput struct {
	AmountMinor      *int64     `json:"amount_minor,omitempty"`
	Classification   *string    `json:"classification,omitempty"`
	CategoryID       *uuid.UUID `json:"category_id,omitempty"`
	ClearCategory    bool       `json:"clear_category,omitempty"`
	PayerUserID      *uuid.UUID `json:"payer_user_id,omitempty"`
	ClearPayerUserID bool       `json:"-"`
	BeneficiaryType  *string    `json:"beneficiary_type,omitempty"`
	EntryTime        *time.Time `json:"entry_time,omitempty"`
	UserComment      *string    `json:"user_comment,omitempty"`
	ClearUserComment bool       `json:"-"`
}

// CreateCategoryInput is the strict write DTO for POST /api/v1/categories.
type CreateCategoryInput struct {
	ParentID *uuid.UUID `json:"parent_id,omitempty"`
	Name     string     `json:"name"`
	Type     string     `json:"type"`
	Icon     *string    `json:"icon,omitempty"`
	Color    *string    `json:"color,omitempty"`
}

// UpdateCategoryInput is the strict write DTO for PATCH /api/v1/categories/{id}.
type UpdateCategoryInput struct {
	ParentID    *uuid.UUID `json:"parent_id,omitempty"`
	ClearParent bool       `json:"clear_parent,omitempty"`
	Name        *string    `json:"name,omitempty"`
	Type        *string    `json:"type,omitempty"`
	Icon        *string    `json:"icon,omitempty"`
	ClearIcon   bool       `json:"-"`
	Color       *string    `json:"color,omitempty"`
	ClearColor  bool       `json:"-"`
}

// --- Shared Validation & Lock Helpers ---

func lockAccountsCanonical(ctx context.Context, tx pgx.Tx, familyID uuid.UUID, accountIDs []uuid.UUID) error {
	if len(accountIDs) == 0 {
		rows, err := tx.Query(ctx, `
			SELECT id FROM public.accounts
			WHERE family_id = $1
			ORDER BY id ASC
			FOR UPDATE
		`, familyID)
		if err != nil {
			return fmt.Errorf("lock family accounts: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var id uuid.UUID
			if err := rows.Scan(&id); err != nil {
				return err
			}
		}
		return rows.Err()
	}

	seen := make(map[uuid.UUID]struct{}, len(accountIDs))
	unique := make([]uuid.UUID, 0, len(accountIDs))
	for _, id := range accountIDs {
		if id == uuid.Nil {
			continue
		}
		if _, ok := seen[id]; !ok {
			seen[id] = struct{}{}
			unique = append(unique, id)
		}
	}
	sort.Slice(unique, func(i, j int) bool {
		return bytes.Compare(unique[i][:], unique[j][:]) < 0
	})
	idStrs := make([]string, len(unique))
	for i, id := range unique {
		idStrs[i] = id.String()
	}
	rows, err := tx.Query(ctx, `
		SELECT id FROM public.accounts
		WHERE family_id = $1 AND id = ANY($2::uuid[])
		ORDER BY id ASC
		FOR UPDATE
	`, familyID, idStrs)
	if err != nil {
		return fmt.Errorf("lock scoped accounts: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return err
		}
	}
	return rows.Err()
}

func verifyActiveCategoryTx(ctx context.Context, tx pgx.Tx, familyID, categoryID uuid.UUID) error {
	var isArchived bool
	err := tx.QueryRow(ctx, `
		SELECT is_archived
		FROM public.categories
		WHERE family_id = $1 AND id = $2
		FOR SHARE
	`, familyID, categoryID).Scan(&isArchived)
	if errors.Is(err, pgx.ErrNoRows) {
		return NotFound("category was not found")
	}
	if err != nil {
		return fmt.Errorf("verify active category: %w", err)
	}
	if isArchived {
		return ConflictWithCode(CodeCategoryArchived, "archived category cannot be assigned to new mutations")
	}
	return nil
}

func verifyActiveCategoriesSortedTx(ctx context.Context, tx pgx.Tx, familyID uuid.UUID, categoryIDs []uuid.UUID) error {
	if len(categoryIDs) == 0 {
		return nil
	}
	seen := make(map[uuid.UUID]struct{}, len(categoryIDs))
	unique := make([]uuid.UUID, 0, len(categoryIDs))
	for _, id := range categoryIDs {
		if id == uuid.Nil {
			continue
		}
		if _, ok := seen[id]; !ok {
			seen[id] = struct{}{}
			unique = append(unique, id)
		}
	}
	sort.Slice(unique, func(i, j int) bool {
		return bytes.Compare(unique[i][:], unique[j][:]) < 0
	})
	idStrs := make([]string, len(unique))
	for i, id := range unique {
		idStrs[i] = id.String()
	}

	rows, err := tx.Query(ctx, `
		SELECT id, is_archived
		FROM public.categories
		WHERE family_id = $1 AND id = ANY($2::uuid[])
		ORDER BY id ASC
		FOR SHARE
	`, familyID, idStrs)
	if err != nil {
		return fmt.Errorf("verify categories: %w", err)
	}
	defer rows.Close()

	found := make(map[uuid.UUID]bool, len(unique))
	for rows.Next() {
		var id uuid.UUID
		var archived bool
		if err := rows.Scan(&id, &archived); err != nil {
			return err
		}
		found[id] = archived
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range unique {
		archived, ok := found[id]
		if !ok {
			return NotFound("category was not found")
		}
		if archived {
			return ConflictWithCode(CodeCategoryArchived, "archived category cannot be assigned to new mutations")
		}
	}
	return nil
}

func verifyFamilyMemberTx(ctx context.Context, tx pgx.Tx, familyID, userID uuid.UUID) error {
	var exists bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS(SELECT 1 FROM public.family_members WHERE family_id = $1 AND user_id = $2)
	`, familyID, userID).Scan(&exists); err != nil {
		return fmt.Errorf("verify family member: %w", err)
	}
	if !exists {
		return UnprocessableEntity("payer_user_id must be a member of the active family", FieldError{
			Name:   "payer_user_id",
			Reason: "user is not a member of the active family",
		})
	}
	return nil
}

// resolveLivePrincipalTx re-queries public.family_members inside the active transaction so stale
// roles or revoked memberships are never trusted during mutation or idempotency replay.
func resolveLivePrincipalTx(ctx context.Context, tx pgx.Tx, p Principal) (Principal, error) {
	if p.UserID == uuid.Nil || p.FamilyID == uuid.Nil {
		return Principal{}, Unauthorized("authentication and verified family membership required")
	}
	var dbRole string
	err := tx.QueryRow(ctx, `
		SELECT role
		FROM public.family_members
		WHERE family_id = $1 AND user_id = $2
	`, p.FamilyID, p.UserID).Scan(&dbRole)
	if errors.Is(err, pgx.ErrNoRows) {
		return Principal{}, Forbidden("family membership is required")
	}
	if err != nil {
		return Principal{}, fmt.Errorf("resolve live family membership: %w", err)
	}
	p.Role = strings.ToLower(strings.TrimSpace(dbRole))
	return p, nil
}

func checkAccountOwnerTx(ctx context.Context, tx pgx.Tx, p Principal, accountID uuid.UUID, notFoundErr error, denyMsg string) error {
	var accOwnerID uuid.UUID
	err := tx.QueryRow(ctx, `
		SELECT owner_user_id
		FROM public.accounts
		WHERE family_id = $1 AND id = $2
	`, p.FamilyID, accountID).Scan(&accOwnerID)
	if errors.Is(err, pgx.ErrNoRows) {
		return notFoundErr
	}
	if err != nil {
		return fmt.Errorf("lookup account owner: %w", err)
	}
	if !CanMutatePersonalResource(p, accOwnerID) {
		return Forbidden(denyMsg)
	}
	return nil
}

// AuthorizeCreateRuleReplayTx verifies live membership, write permissions, and account ownership
// (for both the incoming request and any rule/account referenced in a cached replay response).
func (s *MutationService) AuthorizeCreateRuleReplayTx(
	ctx context.Context,
	tx pgx.Tx,
	p Principal,
	reqAccountID *uuid.UUID,
	cachedBody json.RawMessage,
) error {
	liveP, err := resolveLivePrincipalTx(ctx, tx, p)
	if err != nil {
		return err
	}
	if err := RequireWriteAccess(liveP); err != nil {
		return err
	}
	if reqAccountID != nil && *reqAccountID != uuid.Nil {
		if err := checkAccountOwnerTx(ctx, tx, liveP, *reqAccountID, categorizer.ErrAccountNotFound, "partners cannot attach rules to another family member's account"); err != nil {
			return err
		}
	}
	if len(cachedBody) > 0 {
		var dto CategorizationRuleDTO
		if err := json.Unmarshal(cachedBody, &dto); err == nil {
			if dto.AccountID != nil && *dto.AccountID != uuid.Nil {
				if err := checkAccountOwnerTx(ctx, tx, liveP, *dto.AccountID, Forbidden("account associated with cached rule is no longer accessible"), "partners cannot attach rules to another family member's account"); err != nil {
					return err
				}
			}
			if dto.ID != uuid.Nil {
				var liveRuleAccID *uuid.UUID
				var liveOwnerID *uuid.UUID
				err := tx.QueryRow(ctx, `
					SELECT r.account_id, a.owner_user_id
					FROM public.categorization_rules r
					LEFT JOIN public.accounts a ON a.family_id = r.family_id AND a.id = r.account_id
					WHERE r.family_id = $1 AND r.id = $2
				`, liveP.FamilyID, dto.ID).Scan(&liveRuleAccID, &liveOwnerID)
				if err != nil && !errors.Is(err, pgx.ErrNoRows) {
					return fmt.Errorf("verify cached rule authorization: %w", err)
				}
				if err == nil && liveRuleAccID != nil {
					if liveOwnerID == nil || !CanMutatePersonalResource(liveP, *liveOwnerID) {
						return Forbidden("partners cannot access rules attached to another family member's account")
					}
				}
			}
		}
	}
	return nil
}

// AuthorizeCreateManualTransactionReplayTx verifies live membership, write role, account ownership,
// and payer attribution constraints before creating or replaying a manual transaction.
func (s *MutationService) AuthorizeCreateManualTransactionReplayTx(
	ctx context.Context,
	tx pgx.Tx,
	p Principal,
	in CreateManualTransactionInput,
	cachedBody json.RawMessage,
) error {
	liveP, err := resolveLivePrincipalTx(ctx, tx, p)
	if err != nil {
		return err
	}
	if err := RequireWriteAccess(liveP); err != nil {
		return err
	}
	if in.PayerUserID != nil && *in.PayerUserID != liveP.UserID && liveP.Role != RoleOwner {
		return Forbidden("partners cannot attribute manual transactions to another family member")
	}
	if in.AccountID != uuid.Nil {
		if err := checkAccountOwnerTx(ctx, tx, liveP, in.AccountID, NotFound("account was not found"), "partners cannot create manual transactions on another family member's account"); err != nil {
			return err
		}
	}
	if len(cachedBody) > 0 {
		var dto EntryMutationDTO
		if err := json.Unmarshal(cachedBody, &dto); err == nil {
			if dto.PayerUserID != nil && *dto.PayerUserID != liveP.UserID && liveP.Role != RoleOwner {
				return Forbidden("partners cannot attribute manual transactions to another family member")
			}
			if dto.AccountID != uuid.Nil {
				if err := checkAccountOwnerTx(ctx, tx, liveP, dto.AccountID, Forbidden("account associated with cached entry is no longer accessible"), "partners cannot access manual transactions on another family member's account"); err != nil {
					return err
				}
			}
			if dto.ID != uuid.Nil {
				var liveOwnerID uuid.UUID
				var livePayerID *uuid.UUID
				err := tx.QueryRow(ctx, `
					SELECT a.owner_user_id, ae.payer_user_id
					FROM public.accounting_entries ae
					JOIN public.accounts a ON a.family_id = ae.family_id AND a.id = ae.account_id
					WHERE ae.family_id = $1 AND ae.id = $2
				`, liveP.FamilyID, dto.ID).Scan(&liveOwnerID, &livePayerID)
				if err != nil && !errors.Is(err, pgx.ErrNoRows) {
					return fmt.Errorf("verify cached manual entry authorization: %w", err)
				}
				if err == nil {
					if !CanMutatePersonalResource(liveP, liveOwnerID) {
						return Forbidden("partners cannot access manual transactions on another family member's account")
					}
					if livePayerID != nil && *livePayerID != liveP.UserID && liveP.Role != RoleOwner {
						return Forbidden("partners cannot access manual transactions attributed to another family member")
					}
				}
			}
		}
	}
	return nil
}

// AuthorizeBankTxSplitsReplayTx verifies live membership, write permissions, target bank transaction
// account ownership, and split payer attribution constraints before replay or split mutation.
func (s *MutationService) AuthorizeBankTxSplitsReplayTx(
	ctx context.Context,
	tx pgx.Tx,
	p Principal,
	bankTxID uuid.UUID,
	splits []SplitItemInput,
	cachedBody json.RawMessage,
) error {
	liveP, err := resolveLivePrincipalTx(ctx, tx, p)
	if err != nil {
		return err
	}
	if err := RequireWriteAccess(liveP); err != nil {
		return err
	}
	if bankTxID != uuid.Nil {
		var accountOwnerID uuid.UUID
		err := tx.QueryRow(ctx, `
			SELECT a.owner_user_id
			FROM public.bank_transactions bt
			JOIN public.accounts a ON a.family_id = bt.family_id AND a.id = bt.account_id
			WHERE bt.family_id = $1 AND bt.id = $2
		`, liveP.FamilyID, bankTxID).Scan(&accountOwnerID)
		if errors.Is(err, pgx.ErrNoRows) {
			return NotFound("bank transaction was not found")
		}
		if err != nil {
			return fmt.Errorf("verify split bank transaction owner: %w", err)
		}
		if !CanMutatePersonalResource(liveP, accountOwnerID) {
			return Forbidden("partners cannot modify splits on another family member's account")
		}
	}
	for _, sp := range splits {
		if sp.PayerUserID != nil && *sp.PayerUserID != liveP.UserID && liveP.Role != RoleOwner {
			return Forbidden("partners cannot attribute split entries to another family member")
		}
	}
	if len(cachedBody) > 0 {
		var dto TransactionSplitsDTO
		if err := json.Unmarshal(cachedBody, &dto); err == nil {
			if dto.AccountID != uuid.Nil {
				if err := checkAccountOwnerTx(ctx, tx, liveP, dto.AccountID, NotFound("bank transaction account was not found"), "partners cannot modify splits on another family member's account"); err != nil {
					return err
				}
			}
			for _, e := range dto.Entries {
				if e.PayerUserID != nil && *e.PayerUserID != liveP.UserID && liveP.Role != RoleOwner {
					return Forbidden("partners cannot attribute split entries to another family member")
				}
			}
		}
	}
	return nil
}

// AuthorizeTransferMatchReplayTx verifies live membership, write permissions, and ownership of both
// source and destination accounts involved in matchID before transfer confirmation/rejection replay.
func (s *MutationService) AuthorizeTransferMatchReplayTx(
	ctx context.Context,
	tx pgx.Tx,
	p Principal,
	matchID uuid.UUID,
) error {
	liveP, err := resolveLivePrincipalTx(ctx, tx, p)
	if err != nil {
		return err
	}
	if err := RequireWriteAccess(liveP); err != nil {
		return err
	}
	if matchID != uuid.Nil {
		if err := verifyMatchAccountsAuthTx(ctx, tx, liveP, matchID); err != nil {
			return err
		}
	}
	return nil
}

// AuthorizeManualLinkTransferReplayTx verifies live membership, write permissions, and ownership of both
// source and destination transactions/accounts before manual-link transfer execution or replay.
func (s *MutationService) AuthorizeManualLinkTransferReplayTx(
	ctx context.Context,
	tx pgx.Tx,
	p Principal,
	srcTxID, dstTxID uuid.UUID,
	cachedBody json.RawMessage,
) error {
	liveP, err := resolveLivePrincipalTx(ctx, tx, p)
	if err != nil {
		return err
	}
	if err := RequireWriteAccess(liveP); err != nil {
		return err
	}
	for _, txID := range []uuid.UUID{srcTxID, dstTxID} {
		if txID == uuid.Nil {
			continue
		}
		var ownerID uuid.UUID
		err := tx.QueryRow(ctx, `
			SELECT a.owner_user_id
			FROM public.bank_transactions bt
			JOIN public.accounts a ON a.family_id = bt.family_id AND a.id = bt.account_id
			WHERE bt.family_id = $1 AND bt.id = $2
		`, liveP.FamilyID, txID).Scan(&ownerID)
		if errors.Is(err, pgx.ErrNoRows) {
			return transfermatch.ErrTransactionNotFound
		}
		if err != nil {
			return fmt.Errorf("verify manual link tx owner: %w", err)
		}
		if !CanMutatePersonalResource(liveP, ownerID) {
			return Forbidden("partners cannot manually link transactions on another family member's account")
		}
	}
	if len(cachedBody) > 0 {
		var dto TransferMatchDTO
		if err := json.Unmarshal(cachedBody, &dto); err == nil && dto.ID != uuid.Nil {
			if err := verifyMatchAccountsAuthTx(ctx, tx, liveP, dto.ID); err != nil && !errors.Is(err, transfermatch.ErrMatchNotFound) {
				return err
			}
		}
	}
	return nil
}

// AuthorizeCreateCategoryReplayTx verifies live membership and write permissions on category creation replay.
func (s *MutationService) AuthorizeCreateCategoryReplayTx(
	ctx context.Context,
	tx pgx.Tx,
	p Principal,
) error {
	liveP, err := resolveLivePrincipalTx(ctx, tx, p)
	if err != nil {
		return err
	}
	return RequireWriteAccess(liveP)
}

func validateBeneficiaryType(raw string) (string, error) {
	v := strings.ToLower(strings.TrimSpace(raw))
	if v == "" {
		return "household", nil
	}
	switch v {
	case "household", "partner_a", "partner_b", "child", "other":
		return v, nil
	default:
		return "", UnprocessableEntity("invalid beneficiary_type", FieldError{
			Name:   "beneficiary_type",
			Reason: "must be one of: household, partner_a, partner_b, child, other",
		})
	}
}

func validateManualClassification(raw string, amountMinor int64) (string, error) {
	v := strings.ToLower(strings.TrimSpace(raw))
	switch v {
	case "expense":
		if amountMinor >= 0 {
			return "", UnprocessableEntity("expense amount_minor must be negative", FieldError{
				Name:   "amount_minor",
				Reason: "must be < 0 for expense classification",
			})
		}
		return v, nil
	case "income":
		if amountMinor <= 0 {
			return "", UnprocessableEntity("income amount_minor must be positive", FieldError{
				Name:   "amount_minor",
				Reason: "must be > 0 for income classification",
			})
		}
		return v, nil
	case "excluded":
		if amountMinor == 0 {
			return "", UnprocessableEntity("amount_minor must be non-zero", FieldError{
				Name:   "amount_minor",
				Reason: "must not be 0",
			})
		}
		return v, nil
	default:
		return "", UnprocessableEntity("invalid classification for manual transaction", FieldError{
			Name:   "classification",
			Reason: "must be one of: expense, income, excluded",
		})
	}
}

func validateEntryTime(t time.Time) error {
	if t.IsZero() {
		return UnprocessableEntity("entry_time is required", FieldError{
			Name:   "entry_time",
			Reason: "must be a valid RFC3339 timestamp",
		})
	}
	minTime := time.Date(1970, 1, 1, 0, 0, 0, 0, time.UTC)
	maxTime := time.Now().UTC().Add(24 * time.Hour)
	if t.Before(minTime) || t.After(maxTime) {
		return UnprocessableEntity("entry_time is out of valid range", FieldError{
			Name:   "entry_time",
			Reason: "must be between 1970-01-01T00:00:00Z and 24 hours from now",
		})
	}
	return nil
}

func normalizeOptionalComment(raw *string) (*string, error) {
	if raw == nil {
		return nil, nil
	}
	trimmed := strings.TrimSpace(*raw)
	if len([]rune(trimmed)) > MaxCommentRunes {
		return nil, UnprocessableEntity("user_comment exceeds maximum length", FieldError{
			Name:   "user_comment",
			Reason: "must be at most 1000 characters",
		})
	}
	if trimmed == "" {
		return nil, nil
	}
	return &trimmed, nil
}

func scanEntryMutationDTO(row pgx.Row) (EntryMutationDTO, error) {
	var dto EntryMutationDTO
	err := row.Scan(
		&dto.ID,
		&dto.BankTransactionID,
		&dto.AccountID,
		&dto.CategoryID,
		&dto.CategorySource,
		&dto.CategorizedByRuleID,
		&dto.CategorizationReason,
		&dto.CategorizedAt,
		&dto.TransferMatchID,
		&dto.AmountMinor,
		&dto.Currency,
		&dto.Classification,
		&dto.PayerUserID,
		&dto.BeneficiaryType,
		&dto.EntryTime,
		&dto.UserComment,
		&dto.IsSplit,
		&dto.IsManual,
		&dto.CreatedAt,
		&dto.UpdatedAt,
	)
	if err != nil {
		return EntryMutationDTO{}, err
	}
	dto.EntryTime = dto.EntryTime.UTC()
	dto.CreatedAt = dto.CreatedAt.UTC()
	dto.UpdatedAt = dto.UpdatedAt.UTC()
	if dto.CategorizedAt != nil {
		u := dto.CategorizedAt.UTC()
		dto.CategorizedAt = &u
	}
	return dto, nil
}

func loadEntryMutationDTOTx(ctx context.Context, tx pgx.Tx, familyID, entryID uuid.UUID) (EntryMutationDTO, error) {
	row := tx.QueryRow(ctx, `
		SELECT id, bank_transaction_id, account_id, category_id, category_source,
		       categorized_by_rule_id, categorization_reason, categorized_at,
		       transfer_match_id, amount_minor, currency, classification,
		       payer_user_id, beneficiary_type, entry_time, user_comment,
		       is_split, is_manual, created_at, updated_at
		FROM public.accounting_entries
		WHERE family_id = $1 AND id = $2
	`, familyID, entryID)
	dto, err := scanEntryMutationDTO(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return EntryMutationDTO{}, NotFound("accounting entry was not found")
	}
	return dto, err
}

func ruleToDTO(rule categorizer.Rule) CategorizationRuleDTO {
	return CategorizationRuleDTO{
		ID:              rule.ID,
		CreatedByUserID: rule.CreatedByUserID,
		CategoryID:      rule.CategoryID,
		Priority:        rule.Priority,
		Scope:           string(rule.Scope),
		AccountID:       rule.AccountID,
		Direction:       string(rule.Direction),
		RuleType:        string(rule.RuleType),
		MatchValue:      rule.MatchValue,
		MinAmountMinor:  rule.MinAmountMinor,
		MaxAmountMinor:  rule.MaxAmountMinor,
		Currency:        rule.Currency,
		IsActive:        rule.IsActive,
		CreatedAt:       rule.CreatedAt.UTC(),
		UpdatedAt:       rule.UpdatedAt.UTC(),
	}
}

func transferMatchToDTO(m transfermatch.TransferMatch) TransferMatchDTO {
	codes := m.Explanation.EvidenceCodes
	if codes == nil {
		codes = []string{}
	}
	return TransferMatchDTO{
		ID:                    m.ID,
		SourceTransactionID:   m.SourceTxID,
		DestTransactionID:     m.DestTxID,
		MatchType:             string(m.MatchType),
		ConfidenceScore:       m.ConfidenceScore,
		Status:                string(m.Status),
		FeeMinor:              m.FeeMinor,
		IsCreditCardRepayment: m.IsCreditCardRepayment,
		MatchedByUserID:       m.MatchedByUserID,
		MatchedAt:             m.MatchedAt.UTC(),
		Explanation: TransferMatchExplanationDTO{
			RuleVersion:             m.Explanation.RuleVersion,
			Tier:                    m.Explanation.Tier,
			Scenario:                m.Explanation.Scenario,
			EvidenceCodes:           codes,
			Summary:                 m.Explanation.Summary,
			TimeDeltaSeconds:        m.Explanation.TimeDeltaSeconds,
			PostedDeltaSeconds:      m.Explanation.PostedDeltaSeconds,
			AmountDeltaMinor:        m.Explanation.AmountDeltaMinor,
			FeeMinor:                m.Explanation.FeeMinor,
			SourceCurrency:          m.Explanation.SourceCurrency,
			DestinationCurrency:     m.Explanation.DestinationCurrency,
			CrossCurrency:           m.Explanation.CrossCurrency,
			IsCreditCardRepayment:   m.Explanation.IsCreditCardRepayment,
			AmbiguousCandidateCount: m.Explanation.AmbiguousCandidateCount,
			OverridesPriorRejection: m.Explanation.OverridesPriorRejection,
		},
		CreatedAt: m.CreatedAt.UTC(),
		UpdatedAt: m.UpdatedAt.UTC(),
	}
}

// --- 1. Manual Category Override (Set & Clear) ---

// SetEntryCategory explicitly sets or clears an accounting entry's manual category override.
// Enforces account-first lock ordering, cross-account authorization, archived-category rejection,
// and delegates manual assignment to categorizer.Service.SetManualCategoryTx.
func (s *MutationService) SetEntryCategory(
	ctx context.Context,
	p Principal,
	entryID uuid.UUID,
	categoryID *uuid.UUID,
	reason string,
) (*EntryMutationDTO, error) {
	if s.pool == nil || s.categorizer == nil {
		return nil, ServiceUnavailable("mutation service is unavailable")
	}
	if err := RequireWriteAccess(p); err != nil {
		return nil, err
	}
	if entryID == uuid.Nil {
		return nil, BadRequest(CodeInvalidUUID, "invalid entry UUID")
	}
	if categoryID != nil && *categoryID == uuid.Nil {
		return nil, BadRequest(CodeInvalidUUID, "invalid category_id UUID", FieldError{
			Name:   "category_id",
			Reason: "must be a valid non-nil UUID or null",
		})
	}
	if len([]rune(strings.TrimSpace(reason))) > MaxReasonRunes {
		return nil, UnprocessableEntity("reason exceeds maximum length", FieldError{
			Name:   "reason",
			Reason: "must be at most 500 characters",
		})
	}

	var out EntryMutationDTO
	err := database.WithFamilyUserTx(ctx, s.pool, p.FamilyID, p.UserID, func(tx pgx.Tx) error {
		var accountID, accountOwnerID uuid.UUID
		err := tx.QueryRow(ctx, `
			SELECT e.account_id, a.owner_user_id
			FROM public.accounting_entries e
			JOIN public.accounts a ON a.family_id = e.family_id AND a.id = e.account_id
			WHERE e.family_id = $1 AND e.id = $2
		`, p.FamilyID, entryID).Scan(&accountID, &accountOwnerID)
		if errors.Is(err, pgx.ErrNoRows) {
			return NotFound("accounting entry was not found")
		}
		if err != nil {
			return fmt.Errorf("lookup entry account: %w", err)
		}
		if !CanMutatePersonalResource(p, accountOwnerID) {
			return Forbidden("partners cannot mutate entries on another family member's account")
		}

		// Level 1: canonical account lock
		if err := lockAccountsCanonical(ctx, tx, p.FamilyID, []uuid.UUID{accountID}); err != nil {
			return err
		}

		if categoryID != nil {
			// Level 2: lock target category FOR SHARE and reject archived categories
			if err := verifyActiveCategoryTx(ctx, tx, p.FamilyID, *categoryID); err != nil {
				return err
			}
			if err := s.categorizer.SetManualCategoryTx(ctx, tx, p.FamilyID, p.UserID, entryID, *categoryID, reason); err != nil {
				return err
			}
		} else {
			// Clear manual category override -> uncategorized ('none')
			var oldCategoryID *uuid.UUID
			var oldSource string
			err := tx.QueryRow(ctx, `
				SELECT category_id, category_source
				FROM public.accounting_entries
				WHERE family_id = $1 AND id = $2
				FOR UPDATE
			`, p.FamilyID, entryID).Scan(&oldCategoryID, &oldSource)
			if errors.Is(err, pgx.ErrNoRows) {
				return NotFound("accounting entry was not found")
			}
			if err != nil {
				return fmt.Errorf("lock entry for category clear: %w", err)
			}

			if _, err := tx.Exec(ctx, `
				UPDATE public.accounting_entries
				SET category_id = NULL,
				    category_source = 'none',
				    categorized_by_rule_id = NULL,
				    categorization_reason = NULL,
				    categorized_at = NULL,
				    updated_at = NOW()
				WHERE family_id = $1 AND id = $2
			`, p.FamilyID, entryID); err != nil {
				return fmt.Errorf("clear entry category: %w", err)
			}

			oldMap := map[string]any{"category_source": oldSource}
			if oldCategoryID != nil {
				oldMap["category_id"] = oldCategoryID.String()
			}
			oldJSON, _ := json.Marshal(oldMap)
			newJSON, _ := json.Marshal(map[string]any{
				"category_id":     nil,
				"category_source": "none",
				"reason":          strings.TrimSpace(reason),
			})
			if _, err := tx.Exec(ctx, `
				INSERT INTO public.audit_logs (family_id, user_id, entity_type, entity_id, action, old_values, new_values)
				VALUES ($1, $2, 'accounting_entries', $3, 'clear_manual_category', $4, $5)
			`, p.FamilyID, p.UserID, entryID, oldJSON, newJSON); err != nil {
				return fmt.Errorf("audit clear_manual_category: %w", err)
			}
		}

		dto, err := loadEntryMutationDTOTx(ctx, tx, p.FamilyID, entryID)
		if err != nil {
			return err
		}
		out = dto
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// --- 2. Categorization Rules CRUD ---

// GetRule retrieves a single categorization rule for the authenticated family.
func (s *MutationService) GetRule(ctx context.Context, p Principal, ruleID uuid.UUID) (*CategorizationRuleDTO, error) {
	if s.pool == nil {
		return nil, ServiceUnavailable("mutation service is unavailable")
	}
	if err := RequireRoles(p, RoleOwner, RolePartner, RoleViewer); err != nil {
		return nil, err
	}
	if ruleID == uuid.Nil {
		return nil, BadRequest(CodeInvalidUUID, "invalid rule UUID")
	}

	var dto CategorizationRuleDTO
	err := database.WithFamilyTx(ctx, s.pool, p.FamilyID, func(tx pgx.Tx) error {
		var r categorizer.Rule
		var scopeStr, dirStr, typeStr string
		err := tx.QueryRow(ctx, `
			SELECT id, family_id, created_by_user_id, category_id,
			       priority, scope, account_id, direction,
			       rule_type, match_value, min_amount_minor, max_amount_minor, currency,
			       is_active, created_at, updated_at
			FROM public.categorization_rules
			WHERE family_id = $1 AND id = $2
		`, p.FamilyID, ruleID).Scan(
			&r.ID, &r.FamilyID, &r.CreatedByUserID, &r.CategoryID,
			&r.Priority, &scopeStr, &r.AccountID, &dirStr,
			&typeStr, &r.MatchValue, &r.MinAmountMinor, &r.MaxAmountMinor, &r.Currency,
			&r.IsActive, &r.CreatedAt, &r.UpdatedAt,
		)
		if errors.Is(err, pgx.ErrNoRows) {
			return categorizer.ErrRuleNotFound
		}
		if err != nil {
			return fmt.Errorf("get categorization rule: %w", err)
		}
		r.Scope = categorizer.RuleScope(scopeStr)
		r.Direction = categorizer.RuleDirection(dirStr)
		r.RuleType = categorizer.RuleType(typeStr)
		dto = ruleToDTO(r)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &dto, nil
}

// CreateRuleTx validates cross-account and active-category invariants and delegates rule creation
// to categorizer.Service.CreateRuleTx inside a caller-owned idempotent transaction.
func (s *MutationService) CreateRuleTx(
	ctx context.Context,
	tx pgx.Tx,
	p Principal,
	req categorizer.CreateRuleRequest,
) (*CategorizationRuleDTO, error) {
	if s.categorizer == nil {
		return nil, ServiceUnavailable("categorizer service is unavailable")
	}
	if err := RequireWriteAccess(p); err != nil {
		return nil, err
	}
	// Never retroactively recategorize unless explicitly requested (caller controls ApplyRetroactively)
	// Level 1: canonical family account lock (matches categorizer.CreateRuleTx lock order)
	if err := lockAccountsCanonical(ctx, tx, p.FamilyID, nil); err != nil {
		return nil, err
	}
	if req.AccountID != nil {
		var accOwnerID uuid.UUID
		err := tx.QueryRow(ctx, `
			SELECT owner_user_id FROM public.accounts WHERE family_id = $1 AND id = $2
		`, p.FamilyID, *req.AccountID).Scan(&accOwnerID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, categorizer.ErrAccountNotFound
		}
		if err != nil {
			return nil, fmt.Errorf("verify rule account ownership: %w", err)
		}
		if !CanMutatePersonalResource(p, accOwnerID) {
			return nil, Forbidden("partners cannot attach rules to another family member's account")
		}
	}
	// Level 2: lock target category FOR SHARE and reject archived categories
	if err := verifyActiveCategoryTx(ctx, tx, p.FamilyID, req.CategoryID); err != nil {
		return nil, err
	}

	rule, _, err := s.categorizer.CreateRuleTx(ctx, tx, p.FamilyID, p.UserID, req)
	if err != nil {
		return nil, err
	}
	dto := ruleToDTO(*rule)
	return &dto, nil
}

// UpdateRule updates an existing categorization rule (supports partial/toggle fields by reading
// the locked existing row first) and delegates to categorizer.Service.UpdateRuleTx.
func (s *MutationService) UpdateRule(
	ctx context.Context,
	p Principal,
	ruleID uuid.UUID,
	patch RulePatchInput,
) (*CategorizationRuleDTO, error) {
	if s.pool == nil || s.categorizer == nil {
		return nil, ServiceUnavailable("categorizer service is unavailable")
	}
	if err := RequireWriteAccess(p); err != nil {
		return nil, err
	}
	if ruleID == uuid.Nil {
		return nil, BadRequest(CodeInvalidUUID, "invalid rule UUID")
	}

	var dto CategorizationRuleDTO
	err := database.WithFamilyUserTx(ctx, s.pool, p.FamilyID, p.UserID, func(tx pgx.Tx) error {
		// Level 1: canonical account lock
		if err := lockAccountsCanonical(ctx, tx, p.FamilyID, nil); err != nil {
			return err
		}

		// Load current rule under FOR UPDATE to merge partial patch safely
		var existing categorizer.Rule
		var scopeStr, dirStr, typeStr string
		err := tx.QueryRow(ctx, `
			SELECT id, family_id, created_by_user_id, category_id,
			       priority, scope, account_id, direction,
			       rule_type, match_value, min_amount_minor, max_amount_minor, currency,
			       is_active, created_at, updated_at
			FROM public.categorization_rules
			WHERE family_id = $1 AND id = $2
			FOR UPDATE
		`, p.FamilyID, ruleID).Scan(
			&existing.ID, &existing.FamilyID, &existing.CreatedByUserID, &existing.CategoryID,
			&existing.Priority, &scopeStr, &existing.AccountID, &dirStr,
			&typeStr, &existing.MatchValue, &existing.MinAmountMinor, &existing.MaxAmountMinor, &existing.Currency,
			&existing.IsActive, &existing.CreatedAt, &existing.UpdatedAt,
		)
		if errors.Is(err, pgx.ErrNoRows) {
			return categorizer.ErrRuleNotFound
		}
		if err != nil {
			return fmt.Errorf("lock rule for patch: %w", err)
		}
		existing.Scope = categorizer.RuleScope(scopeStr)
		existing.Direction = categorizer.RuleDirection(dirStr)
		existing.RuleType = categorizer.RuleType(typeStr)

		// Enforce existing account ownership BEFORE applying patch so a partner cannot
		// hijack or strip account_id from a rule scoped to another member's personal account (FINDING-4.3-001).
		if existing.AccountID != nil {
			var existingAccOwner uuid.UUID
			err := tx.QueryRow(ctx, `
				SELECT owner_user_id FROM public.accounts WHERE family_id = $1 AND id = $2
			`, p.FamilyID, *existing.AccountID).Scan(&existingAccOwner)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("verify existing rule account ownership: %w", err)
			}
			if err == nil && !CanMutatePersonalResource(p, existingAccOwner) {
				return Forbidden("partners cannot modify rules scoped to another family member's account")
			}
		}

		req := categorizer.UpdateRuleRequest{
			CategoryID:     existing.CategoryID,
			Priority:       existing.Priority,
			Scope:          existing.Scope,
			AccountID:      existing.AccountID,
			Direction:      existing.Direction,
			RuleType:       existing.RuleType,
			MatchValue:     existing.MatchValue,
			MinAmountMinor: existing.MinAmountMinor,
			MaxAmountMinor: existing.MaxAmountMinor,
			Currency:       existing.Currency,
			IsActive:       existing.IsActive,
		}
		if patch.CategoryID != nil {
			req.CategoryID = *patch.CategoryID
		}
		if patch.Priority != nil {
			if *patch.Priority < categorizer.MinRulePriority || *patch.Priority > categorizer.MaxRulePriority {
				return UnprocessableEntity("invalid rule priority", FieldError{
					Name:   "priority",
					Reason: fmt.Sprintf("must be between %d and %d", categorizer.MinRulePriority, categorizer.MaxRulePriority),
				})
			}
			req.Priority = *patch.Priority
		}
		if patch.Scope != nil {
			req.Scope = categorizer.RuleScope(strings.ToLower(strings.TrimSpace(*patch.Scope)))
		}
		if patch.ClearAccountID {
			req.AccountID = nil
		} else if patch.AccountID != nil {
			req.AccountID = patch.AccountID
		}
		if patch.Direction != nil {
			req.Direction = categorizer.RuleDirection(strings.ToLower(strings.TrimSpace(*patch.Direction)))
		}
		if patch.RuleType != nil {
			req.RuleType = categorizer.RuleType(strings.ToLower(strings.TrimSpace(*patch.RuleType)))
		}
		if patch.MatchValue != nil {
			trimmedMatch := strings.TrimSpace(*patch.MatchValue)
			if trimmedMatch == "" || len([]rune(trimmedMatch)) > categorizer.MaxRuleMatchValueRunes {
				return UnprocessableEntity("invalid rule match value", FieldError{
					Name:   "match_value",
					Reason: fmt.Sprintf("must be between 1 and %d characters", categorizer.MaxRuleMatchValueRunes),
				})
			}
			req.MatchValue = *patch.MatchValue
		}
		if patch.ClearMinAmount {
			req.MinAmountMinor = nil
		} else if patch.MinAmountMinor != nil {
			req.MinAmountMinor = patch.MinAmountMinor
		}
		if patch.ClearMaxAmount {
			req.MaxAmountMinor = nil
		} else if patch.MaxAmountMinor != nil {
			req.MaxAmountMinor = patch.MaxAmountMinor
		}
		if patch.ClearCurrency {
			req.Currency = nil
		} else if patch.Currency != nil {
			req.Currency = patch.Currency
		}
		if patch.IsActive != nil {
			req.IsActive = *patch.IsActive
		}
		req.ApplyRetroactively = patch.ApplyRetroactively

		if req.AccountID != nil {
			var accOwnerID uuid.UUID
			err := tx.QueryRow(ctx, `
				SELECT owner_user_id FROM public.accounts WHERE family_id = $1 AND id = $2
			`, p.FamilyID, *req.AccountID).Scan(&accOwnerID)
			if errors.Is(err, pgx.ErrNoRows) {
				return categorizer.ErrAccountNotFound
			}
			if err != nil {
				return fmt.Errorf("verify rule account ownership: %w", err)
			}
			if !CanMutatePersonalResource(p, accOwnerID) {
				return Forbidden("partners cannot attach rules to another family member's account")
			}
		}

		// Reject assigning or keeping an archived target category on active rule updates,
		// while still permitting users to disable (is_active = false) a legacy rule.
		if patch.CategoryID != nil || req.IsActive {
			if err := verifyActiveCategoryTx(ctx, tx, p.FamilyID, req.CategoryID); err != nil {
				return err
			}
		}

		updated, _, err := s.categorizer.UpdateRuleTx(ctx, tx, p.FamilyID, p.UserID, ruleID, req)
		if err != nil {
			return err
		}
		dto = ruleToDTO(*updated)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &dto, nil
}

// RulePatchInput is the strict write DTO for PATCH /api/v1/rules/{id}.
type RulePatchInput struct {
	CategoryID         *uuid.UUID `json:"category_id,omitempty"`
	Priority           *int       `json:"priority,omitempty"`
	Scope              *string    `json:"scope,omitempty"`
	AccountID          *uuid.UUID `json:"account_id,omitempty"`
	ClearAccountID     bool       `json:"clear_account_id,omitempty"`
	Direction          *string    `json:"direction,omitempty"`
	RuleType           *string    `json:"rule_type,omitempty"`
	MatchValue         *string    `json:"match_value,omitempty"`
	MinAmountMinor     *int64     `json:"min_amount_minor,omitempty"`
	ClearMinAmount     bool       `json:"clear_min_amount,omitempty"`
	MaxAmountMinor     *int64     `json:"max_amount_minor,omitempty"`
	ClearMaxAmount     bool       `json:"clear_max_amount,omitempty"`
	Currency           *string    `json:"currency,omitempty"`
	ClearCurrency      bool       `json:"clear_currency,omitempty"`
	IsActive           *bool      `json:"is_active,omitempty"`
	ApplyRetroactively bool       `json:"apply_retroactively,omitempty"`
}

// DeleteRule checks cross-account ownership and delegates deletion of a categorization rule
// to categorizer.Service.DeleteRuleTx inside a single tenant transaction.
func (s *MutationService) DeleteRule(ctx context.Context, p Principal, ruleID uuid.UUID) error {
	if s.pool == nil || s.categorizer == nil {
		return ServiceUnavailable("categorizer service is unavailable")
	}
	if err := RequireWriteAccess(p); err != nil {
		return err
	}
	if ruleID == uuid.Nil {
		return BadRequest(CodeInvalidUUID, "invalid rule UUID")
	}
	return database.WithFamilyUserTx(ctx, s.pool, p.FamilyID, p.UserID, func(tx pgx.Tx) error {
		// Canonical Level 1 lock order before checking existing rule account ownership (FINDING-4.3-001)
		if err := lockAccountsCanonical(ctx, tx, p.FamilyID, nil); err != nil {
			return err
		}
		var existingAccID *uuid.UUID
		err := tx.QueryRow(ctx, `
			SELECT account_id
			FROM public.categorization_rules
			WHERE family_id = $1 AND id = $2
			FOR UPDATE
		`, p.FamilyID, ruleID).Scan(&existingAccID)
		if errors.Is(err, pgx.ErrNoRows) {
			return categorizer.ErrRuleNotFound
		}
		if err != nil {
			return fmt.Errorf("lookup rule account for delete: %w", err)
		}
		if existingAccID != nil {
			var accOwnerID uuid.UUID
			err := tx.QueryRow(ctx, `
				SELECT owner_user_id FROM public.accounts WHERE family_id = $1 AND id = $2
			`, p.FamilyID, *existingAccID).Scan(&accOwnerID)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("verify rule account ownership for delete: %w", err)
			}
			if err == nil && !CanMutatePersonalResource(p, accOwnerID) {
				return Forbidden("partners cannot delete rules scoped to another family member's account")
			}
		}
		return s.categorizer.DeleteRuleTx(ctx, tx, p.FamilyID, p.UserID, ruleID)
	})
}

// --- 3. Manual Transactions (Create, Update, Delete) ---

// CreateManualTransactionTx creates a manual accounting_entries row (bank_transaction_id IS NULL, is_manual = TRUE)
// inside a caller-owned idempotent transaction.
func (s *MutationService) CreateManualTransactionTx(
	ctx context.Context,
	tx pgx.Tx,
	p Principal,
	in CreateManualTransactionInput,
) (*EntryMutationDTO, error) {
	if err := RequireWriteAccess(p); err != nil {
		return nil, err
	}
	if in.AccountID == uuid.Nil {
		return nil, BadRequest(CodeInvalidUUID, "invalid account_id", FieldError{
			Name:   "account_id",
			Reason: "must be a valid non-nil UUID",
		})
	}
	if in.CategoryID != nil && *in.CategoryID == uuid.Nil {
		return nil, BadRequest(CodeInvalidUUID, "invalid category_id", FieldError{
			Name:   "category_id",
			Reason: "must be a valid non-nil UUID",
		})
	}
	if in.PayerUserID != nil && *in.PayerUserID == uuid.Nil {
		return nil, BadRequest(CodeInvalidUUID, "invalid payer_user_id", FieldError{
			Name:   "payer_user_id",
			Reason: "must be a valid non-nil UUID",
		})
	}

	curr := strings.ToUpper(strings.TrimSpace(in.Currency))
	if err := domain.ValidateCurrency(curr); err != nil {
		return nil, err
	}
	classification, err := validateManualClassification(in.Classification, in.AmountMinor)
	if err != nil {
		return nil, err
	}
	beneficiary, err := validateBeneficiaryType(in.BeneficiaryType)
	if err != nil {
		return nil, err
	}
	if err := validateEntryTime(in.EntryTime); err != nil {
		return nil, err
	}
	comment, err := normalizeOptionalComment(in.UserComment)
	if err != nil {
		return nil, err
	}

	payerID := p.UserID
	if in.PayerUserID != nil {
		if *in.PayerUserID != p.UserID && p.Role != RoleOwner {
			return nil, Forbidden("partners cannot attribute manual transactions to another family member")
		}
		payerID = *in.PayerUserID
	}

	// Level 1: lock account FOR UPDATE
	if err := lockAccountsCanonical(ctx, tx, p.FamilyID, []uuid.UUID{in.AccountID}); err != nil {
		return nil, err
	}

	var accOwnerID uuid.UUID
	var accCurrency string
	var accArchived bool
	err = tx.QueryRow(ctx, `
		SELECT owner_user_id, currency, is_archived
		FROM public.accounts
		WHERE family_id = $1 AND id = $2
	`, p.FamilyID, in.AccountID).Scan(&accOwnerID, &accCurrency, &accArchived)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, NotFound("account was not found")
	}
	if err != nil {
		return nil, fmt.Errorf("load account for manual transaction: %w", err)
	}
	if !CanMutatePersonalResource(p, accOwnerID) {
		return nil, Forbidden("partners cannot create manual transactions on another family member's account")
	}
	if accArchived {
		return nil, Conflict("cannot create manual transactions on an archived account")
	}
	if !strings.EqualFold(accCurrency, curr) {
		return nil, UnprocessableEntity("transaction currency must match account currency", FieldError{
			Name:   "currency",
			Reason: "must match the target account currency",
		})
	}

	if err := verifyFamilyMemberTx(ctx, tx, p.FamilyID, payerID); err != nil {
		return nil, err
	}

	// Level 2: verify active category if supplied
	catSource := "none"
	var catReason *string
	var catAt *time.Time
	if in.CategoryID != nil {
		if err := verifyActiveCategoryTx(ctx, tx, p.FamilyID, *in.CategoryID); err != nil {
			return nil, err
		}
		catSource = "manual"
		r := "manual transaction creation"
		catReason = &r
		now := time.Now().UTC()
		catAt = &now
	}

	entryID := uuid.New()
	row := tx.QueryRow(ctx, `
		INSERT INTO public.accounting_entries (
			id, family_id, bank_transaction_id, account_id, category_id,
			transfer_match_id, amount_minor, currency, classification,
			payer_user_id, beneficiary_type, entry_time, user_comment,
			is_split, is_manual, category_source, categorized_by_rule_id,
			categorization_reason, categorized_at
		) VALUES (
			$1, $2, NULL, $3, $4,
			NULL, $5, $6, $7,
			$8, $9, $10, $11,
			FALSE, TRUE, $12, NULL,
			$13, $14
		)
		RETURNING id, bank_transaction_id, account_id, category_id, category_source,
		          categorized_by_rule_id, categorization_reason, categorized_at,
		          transfer_match_id, amount_minor, currency, classification,
		          payer_user_id, beneficiary_type, entry_time, user_comment,
		          is_split, is_manual, created_at, updated_at
	`,
		entryID, p.FamilyID, in.AccountID, in.CategoryID,
		in.AmountMinor, curr, classification,
		payerID, beneficiary, in.EntryTime.UTC(), comment,
		catSource, catReason, catAt,
	)
	dto, err := scanEntryMutationDTO(row)
	if err != nil {
		return nil, fmt.Errorf("insert manual transaction: %w", err)
	}

	auditJSON, _ := json.Marshal(map[string]any{
		"account_id":       dto.AccountID.String(),
		"amount_minor":     dto.AmountMinor,
		"currency":         dto.Currency,
		"classification":   dto.Classification,
		"category_id":      dto.CategoryID,
		"payer_user_id":    dto.PayerUserID,
		"beneficiary_type": dto.BeneficiaryType,
		"entry_time":       dto.EntryTime.Format(time.RFC3339Nano),
	})
	if _, err := tx.Exec(ctx, `
		INSERT INTO public.audit_logs (family_id, user_id, entity_type, entity_id, action, new_values)
		VALUES ($1, $2, 'accounting_entries', $3, 'create_manual_transaction', $4)
	`, p.FamilyID, p.UserID, dto.ID, auditJSON); err != nil {
		return nil, fmt.Errorf("audit create_manual_transaction: %w", err)
	}

	return &dto, nil
}

// UpdateManualTransaction updates editable fields on a manual accounting_entries row.
// Strictly blocks mutating bank-backed entries (409 BANK_TRANSACTION_IMMUTABLE).
func (s *MutationService) UpdateManualTransaction(
	ctx context.Context,
	p Principal,
	entryID uuid.UUID,
	in UpdateManualTransactionInput,
) (*EntryMutationDTO, error) {
	if s.pool == nil {
		return nil, ServiceUnavailable("mutation service is unavailable")
	}
	if err := RequireWriteAccess(p); err != nil {
		return nil, err
	}
	if entryID == uuid.Nil {
		return nil, BadRequest(CodeInvalidUUID, "invalid transaction UUID")
	}
	if in.CategoryID != nil && *in.CategoryID == uuid.Nil {
		return nil, BadRequest(CodeInvalidUUID, "invalid category_id")
	}
	if in.CategoryID != nil && in.ClearCategory {
		return nil, BadRequest(CodeValidationError, "cannot specify both category_id and clear_category")
	}
	if in.PayerUserID != nil && *in.PayerUserID == uuid.Nil {
		return nil, BadRequest(CodeInvalidUUID, "invalid payer_user_id")
	}

	var out EntryMutationDTO
	err := database.WithFamilyUserTx(ctx, s.pool, p.FamilyID, p.UserID, func(tx pgx.Tx) error {
		var accountID, accountOwnerID uuid.UUID
		err := tx.QueryRow(ctx, `
			SELECT e.account_id, a.owner_user_id
			FROM public.accounting_entries e
			JOIN public.accounts a ON a.family_id = e.family_id AND a.id = e.account_id
			WHERE e.family_id = $1 AND e.id = $2
		`, p.FamilyID, entryID).Scan(&accountID, &accountOwnerID)
		if errors.Is(err, pgx.ErrNoRows) {
			return NotFound("manual transaction was not found")
		}
		if err != nil {
			return fmt.Errorf("lookup manual transaction account: %w", err)
		}

		// Level 1: lock account FOR UPDATE
		if err := lockAccountsCanonical(ctx, tx, p.FamilyID, []uuid.UUID{accountID}); err != nil {
			return err
		}

		// Level 2: verify active category if changing
		if in.CategoryID != nil {
			if err := verifyActiveCategoryTx(ctx, tx, p.FamilyID, *in.CategoryID); err != nil {
				return err
			}
		}

		// Level 4: lock accounting entry FOR UPDATE
		row := tx.QueryRow(ctx, `
			SELECT id, bank_transaction_id, account_id, category_id, category_source,
			       categorized_by_rule_id, categorization_reason, categorized_at,
			       transfer_match_id, amount_minor, currency, classification,
			       payer_user_id, beneficiary_type, entry_time, user_comment,
			       is_split, is_manual, created_at, updated_at
			FROM public.accounting_entries
			WHERE family_id = $1 AND id = $2
			FOR UPDATE
		`, p.FamilyID, entryID)
		existing, err := scanEntryMutationDTO(row)
		if errors.Is(err, pgx.ErrNoRows) {
			return NotFound("manual transaction was not found")
		}
		if err != nil {
			return fmt.Errorf("lock manual transaction: %w", err)
		}

		// Ownership authorization MUST precede bank-immutability error disclosure (ADV-007):
		// an unauthorized partner must never learn whether an inaccessible entry is bank-backed (409) or manual.
		isOwn := CanMutatePersonalResource(p, accountOwnerID) || (existing.PayerUserID != nil && *existing.PayerUserID == p.UserID)
		if !isOwn {
			return Forbidden("partners cannot edit another family member's manual transaction")
		}

		// Immutable bank-backed evidence guard
		if existing.BankTransactionID != nil || !existing.IsManual {
			return ConflictWithCode(CodeBankTxImmutable, "bank-backed transactions cannot be edited via manual transaction endpoints")
		}

		newAmount := existing.AmountMinor
		if in.AmountMinor != nil {
			newAmount = *in.AmountMinor
		}
		newClass := existing.Classification
		if in.Classification != nil {
			newClass = *in.Classification
		}
		newClass, err = validateManualClassification(newClass, newAmount)
		if err != nil {
			return err
		}

		newBenef := existing.BeneficiaryType
		if in.BeneficiaryType != nil {
			newBenef, err = validateBeneficiaryType(*in.BeneficiaryType)
			if err != nil {
				return err
			}
		}

		newTime := existing.EntryTime
		if in.EntryTime != nil {
			if err := validateEntryTime(*in.EntryTime); err != nil {
				return err
			}
			newTime = in.EntryTime.UTC()
		}

		newComment := existing.UserComment
		if in.ClearUserComment {
			newComment = nil
		} else if in.UserComment != nil {
			newComment, err = normalizeOptionalComment(in.UserComment)
			if err != nil {
				return err
			}
		}

		newPayer := existing.PayerUserID
		if in.ClearPayerUserID {
			newPayer = nil
		} else if in.PayerUserID != nil {
			if *in.PayerUserID != p.UserID && p.Role != RoleOwner {
				return Forbidden("partners cannot reassign payer_user_id to another family member")
			}
			if err := verifyFamilyMemberTx(ctx, tx, p.FamilyID, *in.PayerUserID); err != nil {
				return err
			}
			newPayer = in.PayerUserID
		}

		newCatID := existing.CategoryID
		newCatSrc := existing.CategorySource
		newCatRuleID := existing.CategorizedByRuleID
		newCatReason := existing.CategorizationReason
		newCatAt := existing.CategorizedAt
		if in.ClearCategory {
			newCatID = nil
			newCatSrc = "none"
			newCatRuleID = nil
			newCatReason = nil
			newCatAt = nil
		} else if in.CategoryID != nil {
			newCatID = in.CategoryID
			newCatSrc = "manual"
			newCatRuleID = nil
			r := "manual transaction update"
			newCatReason = &r
			now := time.Now().UTC()
			newCatAt = &now
		}

		updatedRow := tx.QueryRow(ctx, `
			UPDATE public.accounting_entries
			SET amount_minor = $3,
			    classification = $4,
			    category_id = $5,
			    category_source = $6,
			    categorized_by_rule_id = $7,
			    categorization_reason = $8,
			    categorized_at = $9,
			    payer_user_id = $10,
			    beneficiary_type = $11,
			    entry_time = $12,
			    user_comment = $13,
			    updated_at = NOW()
			WHERE family_id = $1 AND id = $2
			RETURNING id, bank_transaction_id, account_id, category_id, category_source,
			          categorized_by_rule_id, categorization_reason, categorized_at,
			          transfer_match_id, amount_minor, currency, classification,
			          payer_user_id, beneficiary_type, entry_time, user_comment,
			          is_split, is_manual, created_at, updated_at
		`,
			p.FamilyID, entryID, newAmount, newClass, newCatID, newCatSrc,
			newCatRuleID, newCatReason, newCatAt, newPayer, newBenef, newTime, newComment,
		)
		updated, err := scanEntryMutationDTO(updatedRow)
		if err != nil {
			return fmt.Errorf("update manual transaction: %w", err)
		}

		oldJSON, _ := json.Marshal(map[string]any{
			"amount_minor":     existing.AmountMinor,
			"classification":   existing.Classification,
			"category_id":      existing.CategoryID,
			"beneficiary_type": existing.BeneficiaryType,
			"entry_time":       existing.EntryTime.Format(time.RFC3339Nano),
		})
		newJSON, _ := json.Marshal(map[string]any{
			"amount_minor":     updated.AmountMinor,
			"classification":   updated.Classification,
			"category_id":      updated.CategoryID,
			"beneficiary_type": updated.BeneficiaryType,
			"entry_time":       updated.EntryTime.Format(time.RFC3339Nano),
		})
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.audit_logs (family_id, user_id, entity_type, entity_id, action, old_values, new_values)
			VALUES ($1, $2, 'accounting_entries', $3, 'update_manual_transaction', $4, $5)
		`, p.FamilyID, p.UserID, entryID, oldJSON, newJSON); err != nil {
			return fmt.Errorf("audit update_manual_transaction: %w", err)
		}

		out = updated
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// DeleteManualTransaction physically deletes a manual accounting_entries row after recording an
// append-only audit snapshot. Bank-backed transactions are strictly rejected with 409.
func (s *MutationService) DeleteManualTransaction(
	ctx context.Context,
	p Principal,
	entryID uuid.UUID,
) error {
	if s.pool == nil {
		return ServiceUnavailable("mutation service is unavailable")
	}
	if err := RequireWriteAccess(p); err != nil {
		return err
	}
	if entryID == uuid.Nil {
		return BadRequest(CodeInvalidUUID, "invalid transaction UUID")
	}

	return database.WithFamilyUserTx(ctx, s.pool, p.FamilyID, p.UserID, func(tx pgx.Tx) error {
		var accountID, accountOwnerID uuid.UUID
		err := tx.QueryRow(ctx, `
			SELECT e.account_id, a.owner_user_id
			FROM public.accounting_entries e
			JOIN public.accounts a ON a.family_id = e.family_id AND a.id = e.account_id
			WHERE e.family_id = $1 AND e.id = $2
		`, p.FamilyID, entryID).Scan(&accountID, &accountOwnerID)
		if errors.Is(err, pgx.ErrNoRows) {
			return NotFound("manual transaction was not found")
		}
		if err != nil {
			return fmt.Errorf("lookup manual transaction account: %w", err)
		}

		if err := lockAccountsCanonical(ctx, tx, p.FamilyID, []uuid.UUID{accountID}); err != nil {
			return err
		}

		row := tx.QueryRow(ctx, `
			SELECT id, bank_transaction_id, account_id, category_id, category_source,
			       categorized_by_rule_id, categorization_reason, categorized_at,
			       transfer_match_id, amount_minor, currency, classification,
			       payer_user_id, beneficiary_type, entry_time, user_comment,
			       is_split, is_manual, created_at, updated_at
			FROM public.accounting_entries
			WHERE family_id = $1 AND id = $2
			FOR UPDATE
		`, p.FamilyID, entryID)
		existing, err := scanEntryMutationDTO(row)
		if errors.Is(err, pgx.ErrNoRows) {
			return NotFound("manual transaction was not found")
		}
		if err != nil {
			return fmt.Errorf("lock manual transaction for delete: %w", err)
		}

		// Ownership authorization MUST precede bank-immutability error disclosure (ADV-007).
		isOwn := CanMutatePersonalResource(p, accountOwnerID) || (existing.PayerUserID != nil && *existing.PayerUserID == p.UserID)
		if !isOwn {
			return Forbidden("partners cannot delete another family member's manual transaction")
		}

		if existing.BankTransactionID != nil || !existing.IsManual {
			return ConflictWithCode(CodeBankTxImmutable, "bank-backed transactions cannot be deleted")
		}

		tag, err := tx.Exec(ctx, `
			DELETE FROM public.accounting_entries
			WHERE family_id = $1 AND id = $2 AND bank_transaction_id IS NULL AND is_manual = TRUE
		`, p.FamilyID, entryID)
		if err != nil {
			return fmt.Errorf("delete manual transaction: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return NotFound("manual transaction was not found")
		}

		oldJSON, _ := json.Marshal(map[string]any{
			"account_id":     existing.AccountID.String(),
			"amount_minor":   existing.AmountMinor,
			"currency":       existing.Currency,
			"classification": existing.Classification,
			"category_id":    existing.CategoryID,
			"entry_time":     existing.EntryTime.Format(time.RFC3339Nano),
		})
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.audit_logs (family_id, user_id, entity_type, entity_id, action, old_values)
			VALUES ($1, $2, 'accounting_entries', $3, 'delete_manual_transaction', $4)
		`, p.FamilyID, p.UserID, entryID, oldJSON); err != nil {
			return fmt.Errorf("audit delete_manual_transaction: %w", err)
		}
		return nil
	})
}

// --- 4. Atomic Split Management (Create/Replace & Remove) ---

// ValidateSplitInputs performs pure pre-DB validation on split lines (zero floats, overflow-safe).
func ValidateSplitInputs(splits []SplitItemInput, parentAmountMinor int64) error {
	if len(splits) < 2 {
		return UnprocessableEntity("splits must contain at least 2 items", FieldError{
			Name:   "splits",
			Reason: "must contain between 2 and 50 items",
		})
	}
	if len(splits) > MaxSplitsPerTransaction {
		return UnprocessableEntity("splits exceeds maximum allowed items", FieldError{
			Name:   "splits",
			Reason: "must contain at most 50 items",
		})
	}
	if parentAmountMinor == 0 {
		return Conflict("zero-amount transactions cannot be split")
	}

	var sum int64
	for i, sp := range splits {
		if sp.AmountMinor == 0 {
			return UnprocessableEntity("split amount_minor must be non-zero", FieldError{
				Name:   fmt.Sprintf("splits[%d].amount_minor", i),
				Reason: "must not be 0",
			})
		}
		if (parentAmountMinor < 0 && sp.AmountMinor > 0) || (parentAmountMinor > 0 && sp.AmountMinor < 0) {
			return UnprocessableEntity("split amount_minor sign must match parent transaction amount", FieldError{
				Name:   fmt.Sprintf("splits[%d].amount_minor", i),
				Reason: "must have the same sign as the parent transaction amount_minor",
			})
		}
		var err error
		sum, err = analytics.SafeAddInt64(sum, sp.AmountMinor)
		if err != nil {
			return UnprocessableEntity("split total causes integer overflow", FieldError{
				Name:   "splits",
				Reason: "sum of amount_minor overflows 64-bit integer",
			})
		}
		if sp.CategoryID != nil && *sp.CategoryID == uuid.Nil {
			return BadRequest(CodeInvalidUUID, "invalid split category_id", FieldError{
				Name:   fmt.Sprintf("splits[%d].category_id", i),
				Reason: "must be a valid non-nil UUID",
			})
		}
		if sp.PayerUserID != nil && *sp.PayerUserID == uuid.Nil {
			return BadRequest(CodeInvalidUUID, "invalid split payer_user_id", FieldError{
				Name:   fmt.Sprintf("splits[%d].payer_user_id", i),
				Reason: "must be a valid non-nil UUID",
			})
		}
		if _, err := validateBeneficiaryType(sp.BeneficiaryType); err != nil {
			return err
		}
		if _, err := normalizeOptionalComment(sp.UserComment); err != nil {
			return err
		}
		if cls := strings.ToLower(strings.TrimSpace(sp.Classification)); cls != "" {
			if cls != "expense" && cls != "income" && cls != "excluded" {
				return UnprocessableEntity("invalid split classification", FieldError{
					Name:   fmt.Sprintf("splits[%d].classification", i),
					Reason: "must be one of: expense, income, excluded",
				})
			}
			if cls == "expense" && sp.AmountMinor >= 0 {
				return UnprocessableEntity("expense split must be negative", FieldError{
					Name:   fmt.Sprintf("splits[%d].amount_minor", i),
					Reason: "must be < 0 for expense classification",
				})
			}
			if cls == "income" && sp.AmountMinor <= 0 {
				return UnprocessableEntity("income split must be positive", FieldError{
					Name:   fmt.Sprintf("splits[%d].amount_minor", i),
					Reason: "must be > 0 for income classification",
				})
			}
		}
	}

	if sum != parentAmountMinor {
		return UnprocessableWithCode(
			CodeSplitSumMismatch,
			"sum of split amounts must equal the parent bank transaction account_amount_minor",
			FieldError{
				Name:   "splits",
				Reason: "sum of amount_minor does not reconcile with parent transaction",
			},
		)
	}
	return nil
}

// ReplaceTransactionSplitsTx atomically replaces accounting entries on a posted bank transaction
// with 2..50 reconciled split lines inside a caller-owned idempotent transaction.
// PostgreSQL deferred trigger trg_split_sum_entries_deferred enforces exact reconciliation on COMMIT.
func (s *MutationService) ReplaceTransactionSplitsTx(
	ctx context.Context,
	tx pgx.Tx,
	p Principal,
	bankTxID uuid.UUID,
	splits []SplitItemInput,
) (*TransactionSplitsDTO, error) {
	if err := RequireWriteAccess(p); err != nil {
		return nil, err
	}
	if bankTxID == uuid.Nil {
		return nil, BadRequest(CodeInvalidUUID, "invalid transaction UUID")
	}
	if len(splits) < 2 || len(splits) > MaxSplitsPerTransaction {
		return nil, UnprocessableEntity("splits must contain between 2 and 50 items", FieldError{
			Name:   "splits",
			Reason: "must contain between 2 and 50 items",
		})
	}

	// Look up bank transaction & account owner first (non-leaking 404 on foreign ID)
	var (
		accountID          uuid.UUID
		accountOwnerID     uuid.UUID
		accountAmountMinor int64
		accountCurrency    string
		bookingStatus      string
		operationType      string
		txTime             time.Time
	)
	err := tx.QueryRow(ctx, `
		SELECT bt.account_id, a.owner_user_id, bt.account_amount_minor, bt.account_currency,
		       bt.booking_status, bt.operation_type, bt.transaction_time
		FROM public.bank_transactions bt
		JOIN public.accounts a ON a.family_id = bt.family_id AND a.id = bt.account_id
		WHERE bt.family_id = $1 AND bt.id = $2
	`, p.FamilyID, bankTxID).Scan(
		&accountID, &accountOwnerID, &accountAmountMinor, &accountCurrency,
		&bookingStatus, &operationType, &txTime,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, NotFound("bank transaction was not found")
	}
	if err != nil {
		return nil, fmt.Errorf("lookup bank transaction for split: %w", err)
	}
	if !CanMutatePersonalResource(p, accountOwnerID) {
		return nil, Forbidden("partners cannot split transactions on another family member's account")
	}
	if !strings.EqualFold(bookingStatus, "posted") {
		return nil, Conflict("only posted bank transactions can be split")
	}
	if strings.EqualFold(operationType, "card_check") || accountAmountMinor == 0 {
		return nil, Conflict("card checks and zero-amount transactions cannot be split")
	}

	if err := ValidateSplitInputs(splits, accountAmountMinor); err != nil {
		return nil, err
	}

	// Validate payer permissions before locks
	for _, sp := range splits {
		if sp.PayerUserID != nil && *sp.PayerUserID != p.UserID && p.Role != RoleOwner {
			return nil, Forbidden("partners cannot attribute split entries to another family member")
		}
	}

	// Level 1: lock account FOR UPDATE
	if err := lockAccountsCanonical(ctx, tx, p.FamilyID, []uuid.UUID{accountID}); err != nil {
		return nil, err
	}

	// Level 2: lock referenced categories in ascending UUID order and reject archived categories
	catIDs := make([]uuid.UUID, 0, len(splits))
	for _, sp := range splits {
		if sp.CategoryID != nil {
			catIDs = append(catIDs, *sp.CategoryID)
		}
	}
	if err := verifyActiveCategoriesSortedTx(ctx, tx, p.FamilyID, catIDs); err != nil {
		return nil, err
	}

	// Verify any explicitly specified payer_user_id is a family member
	checkedPayers := make(map[uuid.UUID]struct{})
	for _, sp := range splits {
		if sp.PayerUserID != nil {
			if _, ok := checkedPayers[*sp.PayerUserID]; !ok {
				if err := verifyFamilyMemberTx(ctx, tx, p.FamilyID, *sp.PayerUserID); err != nil {
					return nil, err
				}
				checkedPayers[*sp.PayerUserID] = struct{}{}
			}
		}
	}

	// Level 3: re-verify bank transaction under the held account FOR UPDATE lock
	// (family_app intentionally lacks UPDATE privilege on immutable public.bank_transactions).
	var lockedAmount int64
	err = tx.QueryRow(ctx, `
		SELECT account_amount_minor
		FROM public.bank_transactions
		WHERE family_id = $1 AND id = $2
	`, p.FamilyID, bankTxID).Scan(&lockedAmount)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, NotFound("bank transaction was not found")
	}
	if err != nil {
		return nil, fmt.Errorf("lock bank transaction: %w", err)
	}
	if lockedAmount != accountAmountMinor {
		return nil, Conflict("bank transaction amount changed concurrently; please retry")
	}

	var hasConfirmedTransfer bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM public.transfer_matches
			WHERE family_id = $1
			  AND status IN ('auto_confirmed', 'confirmed')
			  AND (source_bank_transaction_id = $2 OR destination_bank_transaction_id = $2)
		)
	`, p.FamilyID, bankTxID).Scan(&hasConfirmedTransfer); err != nil {
		return nil, fmt.Errorf("check transfer match for split: %w", err)
	}
	if hasConfirmedTransfer {
		return nil, Conflict("cannot split a bank transaction linked to a confirmed transfer")
	}

	// Level 4: lock existing accounting entries in ascending ID order
	oldRows, err := tx.Query(ctx, `
		SELECT id, amount_minor, category_id, classification, entry_time,
		       payer_user_id, beneficiary_type, category_source,
		       categorized_by_rule_id, categorization_reason, categorized_at,
		       user_comment, is_split
		FROM public.accounting_entries
		WHERE family_id = $1 AND bank_transaction_id = $2
		ORDER BY id ASC
		FOR UPDATE
	`, p.FamilyID, bankTxID)
	if err != nil {
		return nil, fmt.Errorf("lock existing accounting entries: %w", err)
	}
	type oldSnap struct {
		ID             uuid.UUID  `json:"id"`
		AmountMinor    int64      `json:"amount_minor"`
		CategoryID     *uuid.UUID `json:"category_id,omitempty"`
		Classification string     `json:"classification"`
	}
	type splitBaselineInput struct {
		Classification       string
		PayerUserID          *uuid.UUID
		BeneficiaryType      string
		CategoryID           *uuid.UUID
		CategorySource       string
		CategorizedByRuleID  *uuid.UUID
		CategorizationReason *string
		CategorizedAt        *time.Time
		UserComment          *string
		EntryTime            time.Time
		IsSplit              bool
	}
	var oldSnaps []oldSnap
	var firstBaselineCandidate *splitBaselineInput
	entryTime := txTime.UTC()
	for oldRows.Next() {
		var (
			sn   oldSnap
			et   time.Time
			cand splitBaselineInput
		)
		if err := oldRows.Scan(
			&sn.ID, &sn.AmountMinor, &sn.CategoryID, &sn.Classification, &et,
			&cand.PayerUserID, &cand.BeneficiaryType, &cand.CategorySource,
			&cand.CategorizedByRuleID, &cand.CategorizationReason, &cand.CategorizedAt,
			&cand.UserComment, &cand.IsSplit,
		); err != nil {
			oldRows.Close()
			return nil, err
		}
		if len(oldSnaps) == 0 {
			entryTime = et.UTC()
			cand.Classification = sn.Classification
			cand.CategoryID = sn.CategoryID
			cand.EntryTime = et.UTC()
			firstBaselineCandidate = &cand
		}
		oldSnaps = append(oldSnaps, sn)
	}
	oldRows.Close()
	if err := oldRows.Err(); err != nil {
		return nil, err
	}

	// ADV-005: On the first unsplit -> split transition, persist the exact original accounting
	// attributes into public.bank_transaction_split_baselines. ON CONFLICT DO NOTHING ensures the
	// first captured baseline is immutable across repeated split replacements.
	if len(oldSnaps) == 1 && firstBaselineCandidate != nil && !firstBaselineCandidate.IsSplit {
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.bank_transaction_split_baselines (
				bank_transaction_id, family_id, original_classification,
				original_payer_user_id, original_beneficiary_type,
				original_category_id, original_category_source,
				original_categorized_by_rule_id, original_categorization_reason,
				original_categorized_at, original_user_comment, original_entry_time
			) VALUES (
				$1, $2, $3,
				$4, $5,
				$6, $7,
				$8, $9,
				$10, $11, $12
			)
			ON CONFLICT (bank_transaction_id) DO NOTHING
		`,
			bankTxID, p.FamilyID, firstBaselineCandidate.Classification,
			firstBaselineCandidate.PayerUserID, firstBaselineCandidate.BeneficiaryType,
			firstBaselineCandidate.CategoryID, firstBaselineCandidate.CategorySource,
			firstBaselineCandidate.CategorizedByRuleID, firstBaselineCandidate.CategorizationReason,
			firstBaselineCandidate.CategorizedAt, firstBaselineCandidate.UserComment, firstBaselineCandidate.EntryTime,
		); err != nil {
			return nil, fmt.Errorf("persist split baseline: %w", err)
		}
	}

	// Replace atomically: delete old entries and insert new split lines.
	// Deferred constraint trigger trg_split_sum_entries_deferred validates total at COMMIT.
	if _, err := tx.Exec(ctx, `
		DELETE FROM public.accounting_entries
		WHERE family_id = $1 AND bank_transaction_id = $2
	`, p.FamilyID, bankTxID); err != nil {
		return nil, fmt.Errorf("delete old split entries: %w", err)
	}

	defaultClass := "expense"
	if accountAmountMinor > 0 {
		defaultClass = "income"
	}

	entries := make([]EntryMutationDTO, 0, len(splits))
	now := time.Now().UTC()
	for _, sp := range splits {
		cls := strings.ToLower(strings.TrimSpace(sp.Classification))
		if cls == "" {
			cls = defaultClass
		}
		benef, _ := validateBeneficiaryType(sp.BeneficiaryType)
		comment, _ := normalizeOptionalComment(sp.UserComment)

		payer := sp.PayerUserID
		if payer == nil {
			uid := p.UserID
			payer = &uid
		}

		catSrc := "none"
		var catReason *string
		var catAt *time.Time
		if sp.CategoryID != nil {
			catSrc = "manual"
			r := "manual split assignment"
			catReason = &r
			catAt = &now
		}

		newID := uuid.New()
		row := tx.QueryRow(ctx, `
			INSERT INTO public.accounting_entries (
				id, family_id, bank_transaction_id, account_id, category_id,
				transfer_match_id, amount_minor, currency, classification,
				payer_user_id, beneficiary_type, entry_time, user_comment,
				is_split, is_manual, category_source, categorized_by_rule_id,
				categorization_reason, categorized_at
			) VALUES (
				$1, $2, $3, $4, $5,
				NULL, $6, $7, $8,
				$9, $10, $11, $12,
				TRUE, FALSE, $13, NULL,
				$14, $15
			)
			RETURNING id, bank_transaction_id, account_id, category_id, category_source,
			          categorized_by_rule_id, categorization_reason, categorized_at,
			          transfer_match_id, amount_minor, currency, classification,
			          payer_user_id, beneficiary_type, entry_time, user_comment,
			          is_split, is_manual, created_at, updated_at
		`,
			newID, p.FamilyID, bankTxID, accountID, sp.CategoryID,
			sp.AmountMinor, accountCurrency, cls,
			payer, benef, entryTime, comment,
			catSrc, catReason, catAt,
		)
		dto, err := scanEntryMutationDTO(row)
		if err != nil {
			return nil, fmt.Errorf("insert split entry: %w", err)
		}
		entries = append(entries, dto)
	}

	oldJSON, _ := json.Marshal(oldSnaps)
	newSnaps := make([]oldSnap, 0, len(entries))
	for _, e := range entries {
		newSnaps = append(newSnaps, oldSnap{
			ID:             e.ID,
			AmountMinor:    e.AmountMinor,
			CategoryID:     e.CategoryID,
			Classification: e.Classification,
		})
	}
	newJSON, _ := json.Marshal(newSnaps)
	if _, err := tx.Exec(ctx, `
		INSERT INTO public.audit_logs (family_id, user_id, entity_type, entity_id, action, old_values, new_values)
		VALUES ($1, $2, 'bank_transactions', $3, 'replace_transaction_splits', $4, $5)
	`, p.FamilyID, p.UserID, bankTxID, oldJSON, newJSON); err != nil {
		return nil, fmt.Errorf("audit replace_transaction_splits: %w", err)
	}

	return &TransactionSplitsDTO{
		BankTransactionID: bankTxID,
		AccountID:         accountID,
		TotalAmountMinor:  accountAmountMinor,
		Currency:          accountCurrency,
		IsSplit:           true,
		Entries:           entries,
	}, nil
}

// RemoveTransactionSplitsTx atomically collapses split entries on a bank transaction back into
// a single unsplit accounting entry reconciling exactly with bank_transactions.account_amount_minor.
func (s *MutationService) RemoveTransactionSplitsTx(
	ctx context.Context,
	tx pgx.Tx,
	p Principal,
	bankTxID uuid.UUID,
) (*TransactionSplitsDTO, error) {
	if err := RequireWriteAccess(p); err != nil {
		return nil, err
	}
	if bankTxID == uuid.Nil {
		return nil, BadRequest(CodeInvalidUUID, "invalid transaction UUID")
	}

	var (
		accountID          uuid.UUID
		accountOwnerID     uuid.UUID
		accountAmountMinor int64
		accountCurrency    string
		txTime             time.Time
	)
	err := tx.QueryRow(ctx, `
		SELECT bt.account_id, a.owner_user_id, bt.account_amount_minor, bt.account_currency, bt.transaction_time
		FROM public.bank_transactions bt
		JOIN public.accounts a ON a.family_id = bt.family_id AND a.id = bt.account_id
		WHERE bt.family_id = $1 AND bt.id = $2
	`, p.FamilyID, bankTxID).Scan(&accountID, &accountOwnerID, &accountAmountMinor, &accountCurrency, &txTime)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, NotFound("bank transaction was not found")
	}
	if err != nil {
		return nil, fmt.Errorf("lookup bank transaction for split removal: %w", err)
	}
	if !CanMutatePersonalResource(p, accountOwnerID) {
		return nil, Forbidden("partners cannot modify splits on another family member's account")
	}

	// Level 1 -> Level 2 -> Level 4 (account FOR UPDATE serializes all mutations on this bank transaction)
	if err := lockAccountsCanonical(ctx, tx, p.FamilyID, []uuid.UUID{accountID}); err != nil {
		return nil, err
	}

	type splitBaseline struct {
		Classification       string
		PayerUserID          *uuid.UUID
		BeneficiaryType      string
		CategoryID           *uuid.UUID
		CategorySource       string
		CategorizedByRuleID  *uuid.UUID
		CategorizationReason *string
		CategorizedAt        *time.Time
		UserComment          *string
		EntryTime            time.Time
	}
	var (
		base        splitBaseline
		hasBaseline bool
	)
	err = tx.QueryRow(ctx, `
		SELECT original_classification,
		       original_payer_user_id,
		       original_beneficiary_type,
		       original_category_id,
		       original_category_source,
		       original_categorized_by_rule_id,
		       original_categorization_reason,
		       original_categorized_at,
		       original_user_comment,
		       original_entry_time
		FROM public.bank_transaction_split_baselines
		WHERE family_id = $1 AND bank_transaction_id = $2
	`, p.FamilyID, bankTxID).Scan(
		&base.Classification,
		&base.PayerUserID,
		&base.BeneficiaryType,
		&base.CategoryID,
		&base.CategorySource,
		&base.CategorizedByRuleID,
		&base.CategorizationReason,
		&base.CategorizedAt,
		&base.UserComment,
		&base.EntryTime,
	)
	if err == nil {
		hasBaseline = true
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("load split baseline: %w", err)
	}

	// Resolve category preservation / conservative fallback BEFORE Level 4 lock (obeys Level 2 -> Level 4).
	restoredCatID := base.CategoryID
	restoredCatSrc := base.CategorySource
	restoredRuleID := base.CategorizedByRuleID
	restoredCatReason := base.CategorizationReason
	restoredCatAt := base.CategorizedAt
	if hasBaseline {
		if base.CategoryID != nil {
			var catArchived bool
			catErr := tx.QueryRow(ctx, `
				SELECT is_archived
				FROM public.categories
				WHERE family_id = $1 AND id = $2
				FOR SHARE
			`, p.FamilyID, *base.CategoryID).Scan(&catArchived)
			if errors.Is(catErr, pgx.ErrNoRows) || (catErr == nil && catArchived) {
				// Documented Stage 4.3 rule: archived/deleted categories cannot be re-assigned to new entries;
				// apply Tier 5 conservative fallback (Uncategorized).
				restoredCatID = nil
				restoredCatSrc = "fallback"
				restoredRuleID = nil
				reason := "conservative fallback: original category archived or deleted prior to split removal"
				restoredCatReason = &reason
				now := time.Now().UTC()
				restoredCatAt = &now
			} else if catErr != nil {
				return nil, fmt.Errorf("verify original baseline category: %w", catErr)
			} else if base.CategorizedByRuleID != nil {
				var ruleExists bool
				if rErr := tx.QueryRow(ctx, `
					SELECT EXISTS (
						SELECT 1 FROM public.categorization_rules
						WHERE family_id = $1 AND id = $2
					)
				`, p.FamilyID, *base.CategorizedByRuleID).Scan(&ruleExists); rErr != nil {
					return nil, fmt.Errorf("verify original baseline rule: %w", rErr)
				}
				if !ruleExists {
					restoredRuleID = nil
				}
			}
		} else if base.CategorySource != "none" && base.CategorySource != "fallback" {
			// Original category existed at split time and was deleted (ON DELETE SET NULL on baseline).
			restoredCatID = nil
			restoredCatSrc = "fallback"
			restoredRuleID = nil
			reason := "conservative fallback: original category deleted prior to split removal"
			restoredCatReason = &reason
			now := time.Now().UTC()
			restoredCatAt = &now
		}
	}

	// Level 4: lock existing accounting entries in ascending ID order
	rows, err := tx.Query(ctx, `
		SELECT id, bank_transaction_id, account_id, category_id, category_source,
		       categorized_by_rule_id, categorization_reason, categorized_at,
		       transfer_match_id, amount_minor, currency, classification,
		       payer_user_id, beneficiary_type, entry_time, user_comment,
		       is_split, is_manual, created_at, updated_at
		FROM public.accounting_entries
		WHERE family_id = $1 AND bank_transaction_id = $2
		ORDER BY id ASC
		FOR UPDATE
	`, p.FamilyID, bankTxID)
	if err != nil {
		return nil, fmt.Errorf("lock entries for split removal: %w", err)
	}
	var existing []EntryMutationDTO
	for rows.Next() {
		dto, err := scanEntryMutationDTO(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		existing = append(existing, dto)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Already unsplit -> idempotent no-op
	if len(existing) == 1 && !existing[0].IsSplit {
		return &TransactionSplitsDTO{
			BankTransactionID: bankTxID,
			AccountID:         accountID,
			TotalAmountMinor:  accountAmountMinor,
			Currency:          accountCurrency,
			IsSplit:           false,
			Entries:           existing,
		}, nil
	}

	// ADV-005: Legacy splits created before migration 000029 have no recorded baseline;
	// fail explicitly with 409 SPLIT_BASELINE_MISSING instead of guessing from split rows.
	if !hasBaseline {
		return nil, ConflictWithCode(
			CodeSplitBaselineMissing,
			"cannot remove splits deterministically because pre-split baseline attributes are missing",
		)
	}

	if _, err := tx.Exec(ctx, `
		DELETE FROM public.accounting_entries
		WHERE family_id = $1 AND bank_transaction_id = $2
	`, p.FamilyID, bankTxID); err != nil {
		return nil, fmt.Errorf("delete split entries: %w", err)
	}

	newID := uuid.New()
	row := tx.QueryRow(ctx, `
		INSERT INTO public.accounting_entries (
			id, family_id, bank_transaction_id, account_id, category_id,
			transfer_match_id, amount_minor, currency, classification,
			payer_user_id, beneficiary_type, entry_time, user_comment,
			is_split, is_manual, category_source, categorized_by_rule_id,
			categorization_reason, categorized_at
		) VALUES (
			$1, $2, $3, $4, $5,
			NULL, $6, $7, $8,
			$9, $10, $11, $12,
			FALSE, FALSE, $13, $14,
			$15, $16
		)
		RETURNING id, bank_transaction_id, account_id, category_id, category_source,
		          categorized_by_rule_id, categorization_reason, categorized_at,
		          transfer_match_id, amount_minor, currency, classification,
		          payer_user_id, beneficiary_type, entry_time, user_comment,
		          is_split, is_manual, created_at, updated_at
	`,
		newID, p.FamilyID, bankTxID, accountID, restoredCatID,
		accountAmountMinor, accountCurrency, base.Classification,
		base.PayerUserID, base.BeneficiaryType, base.EntryTime.UTC(), base.UserComment,
		restoredCatSrc, restoredRuleID,
		restoredCatReason, restoredCatAt,
	)
	collapsed, err := scanEntryMutationDTO(row)
	if err != nil {
		return nil, fmt.Errorf("insert collapsed accounting entry: %w", err)
	}

	if _, err := tx.Exec(ctx, `
		DELETE FROM public.bank_transaction_split_baselines
		WHERE family_id = $1 AND bank_transaction_id = $2
	`, p.FamilyID, bankTxID); err != nil {
		return nil, fmt.Errorf("delete consumed split baseline: %w", err)
	}

	oldJSON, _ := json.Marshal(map[string]any{"removed_split_count": len(existing)})
	newJSON, _ := json.Marshal(map[string]any{
		"collapsed_entry_id": collapsed.ID.String(),
		"amount_minor":       collapsed.AmountMinor,
		"classification":     collapsed.Classification,
		"beneficiary_type":   collapsed.BeneficiaryType,
		"category_source":    collapsed.CategorySource,
	})
	if _, err := tx.Exec(ctx, `
		INSERT INTO public.audit_logs (family_id, user_id, entity_type, entity_id, action, old_values, new_values)
		VALUES ($1, $2, 'bank_transactions', $3, 'remove_transaction_splits', $4, $5)
	`, p.FamilyID, p.UserID, bankTxID, oldJSON, newJSON); err != nil {
		return nil, fmt.Errorf("audit remove_transaction_splits: %w", err)
	}

	return &TransactionSplitsDTO{
		BankTransactionID: bankTxID,
		AccountID:         accountID,
		TotalAmountMinor:  accountAmountMinor,
		Currency:          accountCurrency,
		IsSplit:           false,
		Entries:           []EntryMutationDTO{collapsed},
	}, nil
}

// --- 5. Transfer State Transitions (Confirm, Reject, Manual Link) ---

func verifyMatchAccountsAuthTx(ctx context.Context, tx pgx.Tx, p Principal, matchID uuid.UUID) error {
	var srcOwnerID, dstOwnerID uuid.UUID
	err := tx.QueryRow(ctx, `
		SELECT sa.owner_user_id, da.owner_user_id
		FROM public.transfer_matches tm
		JOIN public.bank_transactions s ON s.id = tm.source_bank_transaction_id AND s.family_id = tm.family_id
		JOIN public.bank_transactions d ON d.id = tm.destination_bank_transaction_id AND d.family_id = tm.family_id
		JOIN public.accounts sa ON sa.id = s.account_id AND sa.family_id = s.family_id
		JOIN public.accounts da ON da.id = d.account_id AND da.family_id = d.family_id
		WHERE tm.family_id = $1 AND tm.id = $2
	`, p.FamilyID, matchID).Scan(&srcOwnerID, &dstOwnerID)
	if errors.Is(err, pgx.ErrNoRows) {
		return transfermatch.ErrMatchNotFound
	}
	if err != nil {
		return fmt.Errorf("lookup transfer match account owners: %w", err)
	}
	if !CanMutatePersonalResource(p, srcOwnerID) || !CanMutatePersonalResource(p, dstOwnerID) {
		return Forbidden("partners cannot confirm or reject transfers involving another family member's account")
	}
	return nil
}

// ConfirmTransferTx confirms a transfer match inside a caller-owned idempotent transaction,
// strictly delegating state transition and locking to transfermatch.Service.ConfirmMatchTx.
func (s *MutationService) ConfirmTransferTx(
	ctx context.Context,
	tx pgx.Tx,
	p Principal,
	matchID uuid.UUID,
) (*TransferMatchDTO, error) {
	if s.transfers == nil {
		return nil, ServiceUnavailable("transfer match service is unavailable")
	}
	if err := RequireWriteAccess(p); err != nil {
		return nil, err
	}
	if matchID == uuid.Nil {
		return nil, BadRequest(CodeInvalidUUID, "invalid transfer match UUID")
	}
	if err := verifyMatchAccountsAuthTx(ctx, tx, p, matchID); err != nil {
		return nil, err
	}
	m, err := s.transfers.ConfirmMatchTx(ctx, tx, p.FamilyID, p.UserID, matchID)
	if err != nil {
		return nil, err
	}
	dto := transferMatchToDTO(*m)
	return &dto, nil
}

// RejectTransferTx rejects and unlinks a transfer match inside a caller-owned idempotent transaction,
// strictly delegating to transfermatch.Service.RejectMatchTx.
func (s *MutationService) RejectTransferTx(
	ctx context.Context,
	tx pgx.Tx,
	p Principal,
	matchID uuid.UUID,
	reason string,
) (*TransferMatchDTO, error) {
	if s.transfers == nil {
		return nil, ServiceUnavailable("transfer match service is unavailable")
	}
	if err := RequireWriteAccess(p); err != nil {
		return nil, err
	}
	if matchID == uuid.Nil {
		return nil, BadRequest(CodeInvalidUUID, "invalid transfer match UUID")
	}
	if err := verifyMatchAccountsAuthTx(ctx, tx, p, matchID); err != nil {
		return nil, err
	}
	m, err := s.transfers.RejectMatchTx(ctx, tx, p.FamilyID, p.UserID, matchID, reason)
	if err != nil {
		return nil, err
	}
	dto := transferMatchToDTO(*m)
	return &dto, nil
}

// ManualLinkTransferTx manually links two bank transactions inside a caller-owned idempotent transaction,
// verifying family & account ownership without leaking foreign transaction existence, and delegating
// to transfermatch.Service.ManualLinkTx.
func (s *MutationService) ManualLinkTransferTx(
	ctx context.Context,
	tx pgx.Tx,
	p Principal,
	req transfermatch.ManualLinkRequest,
) (*TransferMatchDTO, error) {
	if s.transfers == nil {
		return nil, ServiceUnavailable("transfer match service is unavailable")
	}
	if err := RequireWriteAccess(p); err != nil {
		return nil, err
	}
	if req.SourceBankTransactionID == uuid.Nil || req.DestinationBankTransactionID == uuid.Nil {
		return nil, BadRequest(CodeInvalidUUID, "source and destination transaction IDs must be valid non-nil UUIDs")
	}
	if len([]rune(strings.TrimSpace(req.Reason))) > MaxReasonRunes {
		return nil, UnprocessableEntity("reason exceeds maximum length", FieldError{
			Name:   "reason",
			Reason: "must be at most 500 characters",
		})
	}

	// Verify both transactions belong to the family (non-leaking 404) and enforce cross-account authz
	var srcOwnerID, dstOwnerID uuid.UUID
	err := tx.QueryRow(ctx, `
		SELECT a.owner_user_id
		FROM public.bank_transactions bt
		JOIN public.accounts a ON a.family_id = bt.family_id AND a.id = bt.account_id
		WHERE bt.family_id = $1 AND bt.id = $2
	`, p.FamilyID, req.SourceBankTransactionID).Scan(&srcOwnerID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, transfermatch.ErrTransactionNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("lookup source tx owner: %w", err)
	}

	err = tx.QueryRow(ctx, `
		SELECT a.owner_user_id
		FROM public.bank_transactions bt
		JOIN public.accounts a ON a.family_id = bt.family_id AND a.id = bt.account_id
		WHERE bt.family_id = $1 AND bt.id = $2
	`, p.FamilyID, req.DestinationBankTransactionID).Scan(&dstOwnerID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, transfermatch.ErrTransactionNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("lookup destination tx owner: %w", err)
	}

	if !CanMutatePersonalResource(p, srcOwnerID) || !CanMutatePersonalResource(p, dstOwnerID) {
		return nil, Forbidden("partners cannot manually link transactions on another family member's account")
	}

	m, err := s.transfers.ManualLinkTx(ctx, tx, p.FamilyID, p.UserID, req)
	if err != nil {
		return nil, err
	}
	dto := transferMatchToDTO(*m)
	return &dto, nil
}

// --- 6. Custom Categories CRUD & Soft Archival ---

type lockedCategoryNode struct {
	ID         uuid.UUID
	ParentID   *uuid.UUID
	Name       string
	Type       string
	Icon       *string
	Color      *string
	IsSystem   bool
	IsArchived bool
	ArchivedAt *time.Time
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

func (n lockedCategoryNode) toDTO() CategoryDTO {
	var archAt *time.Time
	if n.ArchivedAt != nil {
		u := n.ArchivedAt.UTC()
		archAt = &u
	}
	return CategoryDTO{
		ID:         n.ID,
		ParentID:   n.ParentID,
		Name:       n.Name,
		Type:       n.Type,
		Icon:       n.Icon,
		Color:      n.Color,
		IsSystem:   n.IsSystem,
		IsArchived: n.IsArchived,
		ArchivedAt: archAt,
		CreatedAt:  n.CreatedAt.UTC(),
		UpdatedAt:  n.UpdatedAt.UTC(),
	}
}

func lockAllFamilyCategoriesTx(ctx context.Context, tx pgx.Tx, familyID uuid.UUID) (map[uuid.UUID]lockedCategoryNode, error) {
	rows, err := tx.Query(ctx, `
		SELECT id, parent_id, name, type, icon, color, is_system, is_archived, archived_at, created_at, updated_at
		FROM public.categories
		WHERE family_id = $1
		ORDER BY id ASC
		FOR UPDATE
	`, familyID)
	if err != nil {
		return nil, fmt.Errorf("lock family categories: %w", err)
	}
	defer rows.Close()

	nodes := make(map[uuid.UUID]lockedCategoryNode)
	for rows.Next() {
		var n lockedCategoryNode
		if err := rows.Scan(
			&n.ID, &n.ParentID, &n.Name, &n.Type, &n.Icon, &n.Color,
			&n.IsSystem, &n.IsArchived, &n.ArchivedAt, &n.CreatedAt, &n.UpdatedAt,
		); err != nil {
			return nil, err
		}
		nodes[n.ID] = n
	}
	return nodes, rows.Err()
}

// computeCategoryDepthAndCheckCycle validates that setting targetID's parent to parentID
// produces no cycle and stays within MaxCategoryHierarchyDepth (root=1, max=3).
func computeCategoryDepthAndCheckCycle(nodes map[uuid.UUID]lockedCategoryNode, targetID uuid.UUID, newParentID *uuid.UUID) error {
	if newParentID == nil {
		// Root node: check subtree height alone
		subHeight := computeSubtreeHeight(nodes, targetID, 0)
		if 1+subHeight > MaxCategoryHierarchyDepth {
			return UnprocessableWithCode(CodeCategoryDepthExceeded, "category hierarchy exceeds maximum allowed depth of 3")
		}
		return nil
	}
	if *newParentID == targetID {
		return UnprocessableWithCode(CodeCategoryCycle, "a category cannot be its own parent")
	}

	// Walk ancestors from newParentID upward (bounded by MaxCategoryTraversalHops)
	depth := 1 // depth of newParentID itself will be counted as we walk up
	curr := *newParentID
	visited := map[uuid.UUID]bool{targetID: true}
	for hops := 0; hops < MaxCategoryTraversalHops; hops++ {
		if visited[curr] {
			return UnprocessableWithCode(CodeCategoryCycle, "parent assignment would create a category cycle")
		}
		visited[curr] = true
		parentNode, ok := nodes[curr]
		if !ok {
			return NotFound("parent category was not found")
		}
		if parentNode.ParentID == nil {
			break
		}
		curr = *parentNode.ParentID
		depth++
		if hops == MaxCategoryTraversalHops-1 {
			return UnprocessableWithCode(CodeCategoryCycle, "category hierarchy cycle or depth corruption detected")
		}
	}

	subHeight := computeSubtreeHeight(nodes, targetID, 0)
	// Total depth = ancestor chain depth (including newParent) + 1 (targetID) + deepest descendant below targetID
	if depth+1+subHeight > MaxCategoryHierarchyDepth {
		return UnprocessableWithCode(CodeCategoryDepthExceeded, "category hierarchy exceeds maximum allowed depth of 3")
	}
	return nil
}

func computeSubtreeHeight(nodes map[uuid.UUID]lockedCategoryNode, nodeID uuid.UUID, guard int) int {
	if guard >= MaxCategoryTraversalHops {
		return MaxCategoryHierarchyDepth
	}
	maxChild := 0
	for _, n := range nodes {
		if n.ParentID != nil && *n.ParentID == nodeID {
			h := 1 + computeSubtreeHeight(nodes, n.ID, guard+1)
			if h > maxChild {
				maxChild = h
			}
		}
	}
	return maxChild
}

func validateCategoryFields(name, catType string, icon, color *string) (string, string, *string, *string, error) {
	trimmedName := strings.TrimSpace(name)
	if trimmedName == "" || len([]rune(trimmedName)) > 100 {
		return "", "", nil, nil, UnprocessableEntity("invalid category name", FieldError{
			Name:   "name",
			Reason: "must be between 1 and 100 characters",
		})
	}
	normType := strings.ToLower(strings.TrimSpace(catType))
	if normType != "expense" && normType != "income" && normType != "transfer" {
		return "", "", nil, nil, UnprocessableEntity("invalid category type", FieldError{
			Name:   "type",
			Reason: "must be one of: expense, income, transfer",
		})
	}
	var normIcon *string
	if icon != nil {
		ic := strings.TrimSpace(*icon)
		if len([]rune(ic)) > 50 {
			return "", "", nil, nil, UnprocessableEntity("invalid category icon", FieldError{
				Name:   "icon",
				Reason: "must be at most 50 characters",
			})
		}
		if ic != "" {
			normIcon = &ic
		}
	}
	var normColor *string
	if color != nil {
		cl := strings.TrimSpace(*color)
		if cl != "" {
			if !hexColorPattern.MatchString(cl) {
				return "", "", nil, nil, UnprocessableEntity("invalid category color", FieldError{
					Name:   "color",
					Reason: "must be a 6-digit hex color formatted as #RRGGBB",
				})
			}
			up := strings.ToUpper(cl)
			normColor = &up
		}
	}
	return trimmedName, normType, normIcon, normColor, nil
}

// GetCategory retrieves a single category by ID (including archived categories for historical/detail context).
func (s *MutationService) GetCategory(ctx context.Context, p Principal, categoryID uuid.UUID) (*CategoryDTO, error) {
	if s.pool == nil {
		return nil, ServiceUnavailable("mutation service is unavailable")
	}
	if err := RequireRoles(p, RoleOwner, RolePartner, RoleViewer); err != nil {
		return nil, err
	}
	if categoryID == uuid.Nil {
		return nil, BadRequest(CodeInvalidUUID, "invalid category UUID")
	}

	var dto CategoryDTO
	err := database.WithFamilyTx(ctx, s.pool, p.FamilyID, func(tx pgx.Tx) error {
		var n lockedCategoryNode
		err := tx.QueryRow(ctx, `
			SELECT id, parent_id, name, type, icon, color, is_system, is_archived, archived_at, created_at, updated_at
			FROM public.categories
			WHERE family_id = $1 AND id = $2
		`, p.FamilyID, categoryID).Scan(
			&n.ID, &n.ParentID, &n.Name, &n.Type, &n.Icon, &n.Color,
			&n.IsSystem, &n.IsArchived, &n.ArchivedAt, &n.CreatedAt, &n.UpdatedAt,
		)
		if errors.Is(err, pgx.ErrNoRows) {
			return NotFound("category was not found")
		}
		if err != nil {
			return fmt.Errorf("get category: %w", err)
		}
		dto = n.toDTO()
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &dto, nil
}

// CreateCategoryTx creates a custom category inside a caller-owned idempotent transaction,
// enforcing family ownership, archived-parent rejection, type matching, and bounded hierarchy depth.
func (s *MutationService) CreateCategoryTx(
	ctx context.Context,
	tx pgx.Tx,
	p Principal,
	in CreateCategoryInput,
) (*CategoryDTO, error) {
	if err := RequireWriteAccess(p); err != nil {
		return nil, err
	}
	if in.ParentID != nil && *in.ParentID == uuid.Nil {
		return nil, BadRequest(CodeInvalidUUID, "invalid parent_id", FieldError{
			Name:   "parent_id",
			Reason: "must be a valid non-nil UUID",
		})
	}
	name, catType, icon, color, err := validateCategoryFields(in.Name, in.Type, in.Icon, in.Color)
	if err != nil {
		return nil, err
	}

	// Level 1 -> Level 2 canonical lock order (serializes cleanly with ArchiveCategory & CreateRule)
	if err := lockAccountsCanonical(ctx, tx, p.FamilyID, nil); err != nil {
		return nil, err
	}
	nodes, err := lockAllFamilyCategoriesTx(ctx, tx, p.FamilyID)
	if err != nil {
		return nil, err
	}

	newID := uuid.New()
	if in.ParentID != nil {
		parent, ok := nodes[*in.ParentID]
		if !ok {
			return nil, NotFound("parent category was not found")
		}
		if parent.IsArchived {
			return nil, ConflictWithCode(CodeCategoryArchived, "cannot create a child category under an archived parent")
		}
		if parent.Type != catType {
			return nil, UnprocessableEntity("child category type must match parent category type", FieldError{
				Name:   "type",
				Reason: "must match parent category type",
			})
		}
		if err := computeCategoryDepthAndCheckCycle(nodes, newID, in.ParentID); err != nil {
			return nil, err
		}
	}

	var created lockedCategoryNode
	err = tx.QueryRow(ctx, `
		INSERT INTO public.categories (id, family_id, parent_id, name, type, icon, color, is_system, is_archived, archived_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, FALSE, FALSE, NULL)
		RETURNING id, parent_id, name, type, icon, color, is_system, is_archived, archived_at, created_at, updated_at
	`, newID, p.FamilyID, in.ParentID, name, catType, icon, color).Scan(
		&created.ID, &created.ParentID, &created.Name, &created.Type, &created.Icon, &created.Color,
		&created.IsSystem, &created.IsArchived, &created.ArchivedAt, &created.CreatedAt, &created.UpdatedAt,
	)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return nil, Conflict("a category with this name already exists under the selected parent")
		}
		return nil, fmt.Errorf("insert custom category: %w", err)
	}

	auditJSON, _ := json.Marshal(map[string]any{
		"name":      created.Name,
		"type":      created.Type,
		"parent_id": created.ParentID,
	})
	if _, err := tx.Exec(ctx, `
		INSERT INTO public.audit_logs (family_id, user_id, entity_type, entity_id, action, new_values)
		VALUES ($1, $2, 'categories', $3, 'create_category', $4)
	`, p.FamilyID, p.UserID, created.ID, auditJSON); err != nil {
		return nil, fmt.Errorf("audit create_category: %w", err)
	}

	dto := created.toDTO()
	return &dto, nil
}

// UpdateCategory updates mutable fields on a non-system, non-archived custom category with full
// cycle detection, depth enforcement, and concurrency-safe locking.
func (s *MutationService) UpdateCategory(
	ctx context.Context,
	p Principal,
	categoryID uuid.UUID,
	in UpdateCategoryInput,
) (*CategoryDTO, error) {
	if s.pool == nil {
		return nil, ServiceUnavailable("mutation service is unavailable")
	}
	if err := RequireWriteAccess(p); err != nil {
		return nil, err
	}
	if categoryID == uuid.Nil {
		return nil, BadRequest(CodeInvalidUUID, "invalid category UUID")
	}
	if in.ParentID != nil && *in.ParentID == uuid.Nil {
		return nil, BadRequest(CodeInvalidUUID, "invalid parent_id")
	}
	if in.ParentID != nil && in.ClearParent {
		return nil, BadRequest(CodeValidationError, "cannot specify both parent_id and clear_parent")
	}

	var out CategoryDTO
	err := database.WithFamilyUserTx(ctx, s.pool, p.FamilyID, p.UserID, func(tx pgx.Tx) error {
		if err := lockAccountsCanonical(ctx, tx, p.FamilyID, nil); err != nil {
			return err
		}
		nodes, err := lockAllFamilyCategoriesTx(ctx, tx, p.FamilyID)
		if err != nil {
			return err
		}

		existing, ok := nodes[categoryID]
		if !ok {
			return NotFound("category was not found")
		}
		if existing.IsSystem {
			return ForbiddenWithCode(CodeSystemCategoryImmutable, "system categories cannot be modified")
		}
		if existing.IsArchived {
			return ConflictWithCode(CodeCategoryArchived, "archived categories cannot be modified")
		}

		newName := existing.Name
		if in.Name != nil {
			newName = *in.Name
		}
		newType := existing.Type
		if in.Type != nil {
			newType = *in.Type
		}
		newIcon := existing.Icon
		if in.ClearIcon {
			newIcon = nil
		} else if in.Icon != nil {
			newIcon = in.Icon
		}
		newColor := existing.Color
		if in.ClearColor {
			newColor = nil
		} else if in.Color != nil {
			newColor = in.Color
		}
		newName, newType, newIcon, newColor, err = validateCategoryFields(newName, newType, newIcon, newColor)
		if err != nil {
			return err
		}

		newParentID := existing.ParentID
		if in.ClearParent {
			newParentID = nil
		} else if in.ParentID != nil {
			newParentID = in.ParentID
		}

		if newParentID != nil {
			parent, ok := nodes[*newParentID]
			if !ok {
				return NotFound("parent category was not found")
			}
			// Allow updating an already-parented active child under an archived parent (ADV-006),
			// while continuing to block assigning an archived category as a NEW parent.
			parentChanging := existing.ParentID == nil || *existing.ParentID != *newParentID
			if parentChanging && parent.IsArchived {
				return ConflictWithCode(CodeCategoryArchived, "cannot assign an archived category as parent")
			}
			if parent.Type != newType {
				return UnprocessableEntity("category type must match parent category type", FieldError{
					Name:   "type",
					Reason: "must match parent category type",
				})
			}
		}

		// If changing type, ensure no child categories have a conflicting type
		if newType != existing.Type {
			for _, child := range nodes {
				if child.ParentID != nil && *child.ParentID == categoryID && child.Type != newType {
					return Conflict("cannot change category type while child categories have a different type")
				}
			}
		}

		if err := computeCategoryDepthAndCheckCycle(nodes, categoryID, newParentID); err != nil {
			return err
		}

		var updated lockedCategoryNode
		err = tx.QueryRow(ctx, `
			UPDATE public.categories
			SET parent_id = $3,
			    name = $4,
			    type = $5,
			    icon = $6,
			    color = $7,
			    updated_at = NOW()
			WHERE family_id = $1 AND id = $2
			RETURNING id, parent_id, name, type, icon, color, is_system, is_archived, archived_at, created_at, updated_at
		`, p.FamilyID, categoryID, newParentID, newName, newType, newIcon, newColor).Scan(
			&updated.ID, &updated.ParentID, &updated.Name, &updated.Type, &updated.Icon, &updated.Color,
			&updated.IsSystem, &updated.IsArchived, &updated.ArchivedAt, &updated.CreatedAt, &updated.UpdatedAt,
		)
		if err != nil {
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.Code == "23505" {
				return Conflict("a category with this name already exists under the selected parent")
			}
			return fmt.Errorf("update custom category: %w", err)
		}

		oldJSON, _ := json.Marshal(map[string]any{
			"name":      existing.Name,
			"type":      existing.Type,
			"parent_id": existing.ParentID,
			"icon":      existing.Icon,
			"color":     existing.Color,
		})
		newJSON, _ := json.Marshal(map[string]any{
			"name":      updated.Name,
			"type":      updated.Type,
			"parent_id": updated.ParentID,
			"icon":      updated.Icon,
			"color":     updated.Color,
		})
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.audit_logs (family_id, user_id, entity_type, entity_id, action, old_values, new_values)
			VALUES ($1, $2, 'categories', $3, 'update_category', $4, $5)
		`, p.FamilyID, p.UserID, categoryID, oldJSON, newJSON); err != nil {
			return fmt.Errorf("audit update_category: %w", err)
		}

		out = updated.toDTO()
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// ArchiveCategory performs owner-only soft-archival of a custom category, strictly preserving
// all child categories, categorization rules, and historical accounting entries (never cascades).
func (s *MutationService) ArchiveCategory(
	ctx context.Context,
	p Principal,
	categoryID uuid.UUID,
) (*CategoryDTO, error) {
	if s.pool == nil {
		return nil, ServiceUnavailable("mutation service is unavailable")
	}
	if err := RequireOwner(p); err != nil {
		return nil, err
	}
	if categoryID == uuid.Nil {
		return nil, BadRequest(CodeInvalidUUID, "invalid category UUID")
	}

	var out CategoryDTO
	err := database.WithFamilyUserTx(ctx, s.pool, p.FamilyID, p.UserID, func(tx pgx.Tx) error {
		// Level 1 -> Level 2 canonical lock order: prevents races with concurrent CreateRule / CreateCategory
		if err := lockAccountsCanonical(ctx, tx, p.FamilyID, nil); err != nil {
			return err
		}
		nodes, err := lockAllFamilyCategoriesTx(ctx, tx, p.FamilyID)
		if err != nil {
			return err
		}

		existing, ok := nodes[categoryID]
		if !ok {
			return NotFound("category was not found")
		}
		if existing.IsSystem {
			return ForbiddenWithCode(CodeSystemCategoryImmutable, "system categories cannot be archived")
		}
		if existing.IsArchived {
			out = existing.toDTO()
			return nil
		}

		var archived lockedCategoryNode
		err = tx.QueryRow(ctx, `
			UPDATE public.categories
			SET is_archived = TRUE,
			    archived_at = NOW(),
			    updated_at = NOW()
			WHERE family_id = $1 AND id = $2
			RETURNING id, parent_id, name, type, icon, color, is_system, is_archived, archived_at, created_at, updated_at
		`, p.FamilyID, categoryID).Scan(
			&archived.ID, &archived.ParentID, &archived.Name, &archived.Type, &archived.Icon, &archived.Color,
			&archived.IsSystem, &archived.IsArchived, &archived.ArchivedAt, &archived.CreatedAt, &archived.UpdatedAt,
		)
		if err != nil {
			return fmt.Errorf("archive custom category: %w", err)
		}

		oldJSON, _ := json.Marshal(map[string]any{"is_archived": false})
		newJSON, _ := json.Marshal(map[string]any{
			"is_archived": true,
			"archived_at": archived.ArchivedAt.UTC().Format(time.RFC3339Nano),
		})
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.audit_logs (family_id, user_id, entity_type, entity_id, action, old_values, new_values)
			VALUES ($1, $2, 'categories', $3, 'archive_category', $4, $5)
		`, p.FamilyID, p.UserID, categoryID, oldJSON, newJSON); err != nil {
			return fmt.Errorf("audit archive_category: %w", err)
		}

		out = archived.toDTO()
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}
