package transfermatch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/khaliullov/family-finance/internal/database"
)

// Service orchestrates conservative internal transfer detection, confirmation,
// non-destructive accounting linkage, and atomic 5-step symmetric rejection under PostgreSQL 16 RLS.
type Service struct {
	pool *pgxpool.Pool
	cfg  Config
}

// NewService constructs a conservative transfer matching Service using dependency injection.
func NewService(pool *pgxpool.Pool, cfg Config) *Service {
	return &Service{
		pool: pool,
		cfg:  cfg.normalized(),
	}
}

// MatchFamilyTransfers scans unmatched posted bank transactions for a family, evaluates conservative
// transfer rules deterministically, persists Tier 1 (auto_confirmed) and Tier 2 (suggested) matches,
// and non-destructively links accounting_entries.transfer_match_id for Tier 1 auto-confirmed matches.
//
// Concurrency & Deadlock Safety:
//   - Acquires canonical account-first locks (ORDER BY accounts.id ASC FOR UPDATE) BEFORE inserting
//     transfer_matches or updating accounting_entries, matching the global lock hierarchy across
//     statement.Service, transaction.IngestBatch, transaction.SyncConnection, and categorizer.Service.
//   - Safe to execute concurrently under both family_app and family_worker connection pools.
//   - Idempotent across repeated executions and duplicate imports.
func (s *Service) MatchFamilyTransfers(ctx context.Context, familyID uuid.UUID) (*MatchRunStats, error) {
	if s.pool == nil {
		return nil, errors.New("transfermatch service pool is nil")
	}

	var stats *MatchRunStats
	err := database.WithFamilyTx(ctx, s.pool, familyID, func(tx pgx.Tx) error {
		var err error
		stats, err = s.matchFamilyTx(ctx, tx, familyID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return stats, nil
}

// MatchFamilyTx runs transfer matching within an existing tenant-scoped transaction.
func (s *Service) MatchFamilyTx(ctx context.Context, tx pgx.Tx, familyID uuid.UUID) (*MatchRunStats, error) {
	return s.matchFamilyTx(ctx, tx, familyID)
}

func (s *Service) matchFamilyTx(ctx context.Context, tx pgx.Tx, familyID uuid.UUID) (*MatchRunStats, error) {
	// 1. Acquire canonical account-first locks (ORDER BY id ASC FOR UPDATE)
	if err := lockFamilyAccounts(ctx, tx, familyID, nil); err != nil {
		return nil, err
	}

	// 2. Load symmetric transfer rejections for this family
	rejectedPairs, err := loadRejectedPairs(ctx, tx, familyID)
	if err != nil {
		return nil, err
	}

	// 3. Load all posted bank transactions that do NOT participate in any active transfer_matches row
	candidates, err := loadUnmatchedPostedTransactions(ctx, tx, familyID)
	if err != nil {
		return nil, err
	}

	stats := &MatchRunStats{}
	for _, c := range candidates {
		if c.AccountAmountMinor < 0 {
			stats.EvaluatedSources++
		} else if c.AccountAmountMinor > 0 {
			stats.EvaluatedDestinations++
		}
	}

	// 4. Deterministic conservative evaluation
	proposed, downgraded := EvaluateCandidates(candidates, rejectedPairs, s.cfg)
	stats.DowngradedAmbiguous = downgraded

	// 5. Persist matches and non-destructively link accounting_entries for Tier 1 auto_confirmed
	for _, cm := range proposed {
		matchID := uuid.New()
		confStr := FormatConfidenceBps(cm.ConfidenceBps)
		explBytes, err := json.Marshal(cm.Explanation)
		if err != nil {
			return nil, fmt.Errorf("marshal match explanation: %w", err)
		}

		// Use savepoint so any concurrent unique violation (23505) on uq_transfer_source_active /
		// uq_transfer_dest_active or trigger exclusivity is handled idempotently without aborting tx.
		sp, err := tx.Begin(ctx)
		if err != nil {
			return nil, fmt.Errorf("begin savepoint: %w", err)
		}

		var persisted TransferMatch
		var matchTypeStr, statusStr string
		var storedExpl []byte
		err = sp.QueryRow(ctx, `
			INSERT INTO public.transfer_matches (
				id, family_id, source_bank_transaction_id, destination_bank_transaction_id,
				match_type, confidence_score, status, fee_minor, is_credit_card_repayment,
				match_explanation
			) VALUES (
				$1, $2, $3, $4,
				$5, $6::numeric(5,2), $7, $8, $9,
				$10::jsonb
			)
			RETURNING id, family_id, source_bank_transaction_id, destination_bank_transaction_id,
			          match_type, confidence_score::text, status, fee_minor, is_credit_card_repayment,
			          matched_by_user_id, matched_at, match_explanation, created_at, updated_at
		`,
			matchID, familyID, cm.SourceTxID, cm.DestTxID,
			string(cm.MatchType), confStr, string(cm.Status), cm.FeeMinor, cm.IsCreditCardRepayment,
			explBytes,
		).Scan(
			&persisted.ID, &persisted.FamilyID, &persisted.SourceTxID, &persisted.DestTxID,
			&matchTypeStr, &persisted.ConfidenceScore, &statusStr, &persisted.FeeMinor, &persisted.IsCreditCardRepayment,
			&persisted.MatchedByUserID, &persisted.MatchedAt, &storedExpl, &persisted.CreatedAt, &persisted.UpdatedAt,
		)
		if err != nil {
			_ = sp.Rollback(ctx)
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.Code == "23505" {
				stats.SkippedAlreadyMatchedConcr++
				continue
			}
			return nil, fmt.Errorf("insert transfer match: %w", err)
		}

		persisted.MatchType = MatchType(matchTypeStr)
		persisted.Status = MatchStatus(statusStr)
		_ = json.Unmarshal(storedExpl, &persisted.Explanation)

		// Non-destructive accounting_entries linkage ONLY for auto_confirmed matches.
		// Original category_id, user_comment, and classification are 100% preserved!
		if persisted.Status == MatchStatusAutoConfirmed {
			if err := linkAccountingEntriesNonDestructively(ctx, sp, familyID, persisted.ID, persisted.SourceTxID, persisted.DestTxID); err != nil {
				_ = sp.Rollback(ctx)
				return nil, err
			}
			auditPayload, _ := json.Marshal(map[string]any{
				"source_bank_transaction_id":      persisted.SourceTxID.String(),
				"destination_bank_transaction_id": persisted.DestTxID.String(),
				"match_type":                      string(persisted.MatchType),
				"status":                          string(persisted.Status),
				"is_credit_card_repayment":        persisted.IsCreditCardRepayment,
				"explanation":                     persisted.Explanation,
			})
			if _, err := sp.Exec(ctx, `
				INSERT INTO public.audit_logs (family_id, user_id, entity_type, entity_id, action, new_values)
				VALUES ($1, NULL, 'transfer_matches', $2, 'auto_confirm_transfer', $3)
			`, familyID, persisted.ID, auditPayload); err != nil {
				_ = sp.Rollback(ctx)
				return nil, fmt.Errorf("insert auto_confirm_transfer audit log: %w", err)
			}
			stats.AutoConfirmed++
		} else {
			stats.Suggested++
		}

		if err := sp.Commit(ctx); err != nil {
			return nil, fmt.Errorf("commit match savepoint: %w", err)
		}
		stats.Matches = append(stats.Matches, persisted)
	}

	return stats, nil
}

// ConfirmMatch confirms a suggested transfer match on behalf of an authenticated family user
// and links both sides' accounting_entries non-destructively (preserving original categories & comments).
// Idempotent when called on an already-confirmed match.
func (s *Service) ConfirmMatch(
	ctx context.Context,
	familyID, userID, matchID uuid.UUID,
) (*TransferMatch, error) {
	if s.pool == nil {
		return nil, errors.New("transfermatch service pool is nil")
	}

	var result *TransferMatch
	err := database.WithFamilyUserTx(ctx, s.pool, familyID, userID, func(tx pgx.Tx) error {
		var err error
		result, err = s.ConfirmMatchTx(ctx, tx, familyID, userID, matchID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// ConfirmMatchTx confirms a transfer match inside a caller-owned tenant transaction.
// It never begins, commits, or rolls back tx, preserving canonical account-first lock ordering.
func (s *Service) ConfirmMatchTx(
	ctx context.Context,
	tx pgx.Tx,
	familyID, userID, matchID uuid.UUID,
) (*TransferMatch, error) {
	if tx == nil {
		return nil, errors.New("transfermatch transaction is nil")
	}

	var result TransferMatch
	// Look up involved accounts first so we acquire canonical account-first locks
	var srcAccID, dstAccID uuid.UUID
	err := tx.QueryRow(ctx, `
		SELECT s.account_id, d.account_id
		FROM public.transfer_matches tm
		JOIN public.bank_transactions s ON s.id = tm.source_bank_transaction_id AND s.family_id = tm.family_id
		JOIN public.bank_transactions d ON d.id = tm.destination_bank_transaction_id AND d.family_id = tm.family_id
		WHERE tm.family_id = $1 AND tm.id = $2
	`, familyID, matchID).Scan(&srcAccID, &dstAccID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrMatchNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("lookup match accounts: %w", err)
	}

	if err := lockFamilyAccounts(ctx, tx, familyID, []uuid.UUID{srcAccID, dstAccID}); err != nil {
		return nil, err
	}

	var matchTypeStr, statusStr string
	var explBytes []byte
	err = tx.QueryRow(ctx, `
		SELECT id, family_id, source_bank_transaction_id, destination_bank_transaction_id,
		       match_type, confidence_score::text, status, fee_minor, is_credit_card_repayment,
		       matched_by_user_id, matched_at, match_explanation, created_at, updated_at
		FROM public.transfer_matches
		WHERE family_id = $1 AND id = $2
		FOR UPDATE
	`, familyID, matchID).Scan(
		&result.ID, &result.FamilyID, &result.SourceTxID, &result.DestTxID,
		&matchTypeStr, &result.ConfidenceScore, &statusStr, &result.FeeMinor, &result.IsCreditCardRepayment,
		&result.MatchedByUserID, &result.MatchedAt, &explBytes, &result.CreatedAt, &result.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrMatchNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("lock transfer match: %w", err)
	}

	result.MatchType = MatchType(matchTypeStr)
	result.Status = MatchStatus(statusStr)
	_ = json.Unmarshal(explBytes, &result.Explanation)

	if result.Status == MatchStatusRejected {
		return nil, fmt.Errorf("%w: cannot confirm rejected match %s", ErrInvalidMatchTransition, matchID)
	}
	if result.Status == MatchStatusConfirmed {
		// Idempotent confirmation: ensure entries are linked and return
		if err := linkAccountingEntriesNonDestructively(ctx, tx, familyID, result.ID, result.SourceTxID, result.DestTxID); err != nil {
			return nil, err
		}
		return &result, nil
	}

	oldStatus := result.Status
	err = tx.QueryRow(ctx, `
		UPDATE public.transfer_matches
		SET status = 'confirmed',
		    matched_by_user_id = $3,
		    updated_at = NOW()
		WHERE family_id = $1 AND id = $2
		RETURNING status, matched_by_user_id, updated_at
	`, familyID, matchID, userID).Scan(&statusStr, &result.MatchedByUserID, &result.UpdatedAt)
	if err != nil {
		return nil, fmt.Errorf("confirm transfer match: %w", err)
	}
	result.Status = MatchStatus(statusStr)

	// Non-destructive accounting_entries linkage
	if err := linkAccountingEntriesNonDestructively(ctx, tx, familyID, result.ID, result.SourceTxID, result.DestTxID); err != nil {
		return nil, err
	}

	oldJSON, _ := json.Marshal(map[string]any{"status": string(oldStatus)})
	newJSON, _ := json.Marshal(map[string]any{
		"status":             string(MatchStatusConfirmed),
		"matched_by_user_id": userID.String(),
	})
	if _, err := tx.Exec(ctx, `
		INSERT INTO public.audit_logs (family_id, user_id, entity_type, entity_id, action, old_values, new_values)
		VALUES ($1, $2, 'transfer_matches', $3, 'confirm_transfer', $4, $5)
	`, familyID, userID, matchID, oldJSON, newJSON); err != nil {
		return nil, fmt.Errorf("insert confirm_transfer audit log: %w", err)
	}

	return &result, nil
}

// RejectMatch executes the atomic 5-step non-destructive rejection transaction specified in
// docs/transfer_matcher.md Section 5.4:
//  1. Lock accounts (canonical order) and transfer_matches row FOR UPDATE.
//  2. Persist symmetric rejection into transfer_rejections (ON CONFLICT DO NOTHING).
//  3. Unlink accounting_entries.transfer_match_id = NULL (100% preserving categories, notes, splits).
//  4. Update transfer_matches.status = 'rejected'.
//  5. Record append-only audit log entry ('reject_transfer').
func (s *Service) RejectMatch(
	ctx context.Context,
	familyID, userID, matchID uuid.UUID,
	reason string,
) (*TransferMatch, error) {
	if s.pool == nil {
		return nil, errors.New("transfermatch service pool is nil")
	}
	if len([]rune(strings.TrimSpace(reason))) > 500 {
		return nil, ErrInvalidRejectionReason
	}

	var result *TransferMatch
	err := database.WithFamilyUserTx(ctx, s.pool, familyID, userID, func(tx pgx.Tx) error {
		var err error
		result, err = s.RejectMatchTx(ctx, tx, familyID, userID, matchID, reason)
		return err
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// RejectMatchTx executes atomic 5-step non-destructive rejection inside a caller-owned transaction.
func (s *Service) RejectMatchTx(
	ctx context.Context,
	tx pgx.Tx,
	familyID, userID, matchID uuid.UUID,
	reason string,
) (*TransferMatch, error) {
	if tx == nil {
		return nil, errors.New("transfermatch transaction is nil")
	}
	trimmedReason := strings.TrimSpace(reason)
	if len([]rune(trimmedReason)) > 500 {
		return nil, ErrInvalidRejectionReason
	}

	var result TransferMatch
	// Look up involved accounts for canonical lock ordering
	var srcAccID, dstAccID uuid.UUID
	err := tx.QueryRow(ctx, `
		SELECT s.account_id, d.account_id
		FROM public.transfer_matches tm
		JOIN public.bank_transactions s ON s.id = tm.source_bank_transaction_id AND s.family_id = tm.family_id
		JOIN public.bank_transactions d ON d.id = tm.destination_bank_transaction_id AND d.family_id = tm.family_id
		WHERE tm.family_id = $1 AND tm.id = $2
	`, familyID, matchID).Scan(&srcAccID, &dstAccID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrMatchNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("lookup match accounts: %w", err)
	}

	if err := lockFamilyAccounts(ctx, tx, familyID, []uuid.UUID{srcAccID, dstAccID}); err != nil {
		return nil, err
	}

	// Step 1: Lock match FOR UPDATE
	var matchTypeStr, statusStr string
	var explBytes []byte
	err = tx.QueryRow(ctx, `
		SELECT id, family_id, source_bank_transaction_id, destination_bank_transaction_id,
		       match_type, confidence_score::text, status, fee_minor, is_credit_card_repayment,
		       matched_by_user_id, matched_at, match_explanation, created_at, updated_at
		FROM public.transfer_matches
		WHERE family_id = $1 AND id = $2
		FOR UPDATE
	`, familyID, matchID).Scan(
		&result.ID, &result.FamilyID, &result.SourceTxID, &result.DestTxID,
		&matchTypeStr, &result.ConfidenceScore, &statusStr, &result.FeeMinor, &result.IsCreditCardRepayment,
		&result.MatchedByUserID, &result.MatchedAt, &explBytes, &result.CreatedAt, &result.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrMatchNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("lock transfer match: %w", err)
	}

	result.MatchType = MatchType(matchTypeStr)
	result.Status = MatchStatus(statusStr)
	_ = json.Unmarshal(explBytes, &result.Explanation)

	var reasonPtr *string
	if trimmedReason != "" {
		reasonPtr = &trimmedReason
	}

	// Step 2: Persist symmetric rejection memory (blocks A->B and B->A forever)
	if _, err := tx.Exec(ctx, `
		INSERT INTO public.transfer_rejections (
			family_id, source_bank_transaction_id, destination_bank_transaction_id,
			rejected_by_user_id, reason
		) VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (
			family_id,
			LEAST(source_bank_transaction_id, destination_bank_transaction_id),
			GREATEST(source_bank_transaction_id, destination_bank_transaction_id)
		) DO NOTHING
	`, familyID, result.SourceTxID, result.DestTxID, userID, reasonPtr); err != nil {
		return nil, fmt.Errorf("persist symmetric transfer rejection: %w", err)
	}

	// Step 3: Unlink accounting_entries non-destructively (categories, comments, splits preserved)
	if _, err := tx.Exec(ctx, `
		UPDATE public.accounting_entries
		SET transfer_match_id = NULL,
		    updated_at = NOW()
		WHERE family_id = $1 AND transfer_match_id = $2
	`, familyID, matchID); err != nil {
		return nil, fmt.Errorf("unlink accounting entries from rejected match: %w", err)
	}

	// Step 4: Mark match status as 'rejected'
	err = tx.QueryRow(ctx, `
		UPDATE public.transfer_matches
		SET status = 'rejected',
		    updated_at = NOW()
		WHERE family_id = $1 AND id = $2
		RETURNING status, updated_at
	`, familyID, matchID).Scan(&statusStr, &result.UpdatedAt)
	if err != nil {
		return nil, fmt.Errorf("update transfer match status to rejected: %w", err)
	}
	result.Status = MatchStatus(statusStr)

	// Step 5: Record append-only audit log
	auditJSON, _ := json.Marshal(map[string]any{
		"source_bank_transaction_id":      result.SourceTxID.String(),
		"destination_bank_transaction_id": result.DestTxID.String(),
		"reason":                          trimmedReason,
	})
	if _, err := tx.Exec(ctx, `
		INSERT INTO public.audit_logs (family_id, user_id, entity_type, entity_id, action, new_values)
		VALUES ($1, $2, 'transfer_matches', $3, 'reject_transfer', $4)
	`, familyID, userID, matchID, auditJSON); err != nil {
		return nil, fmt.Errorf("insert reject_transfer audit log: %w", err)
	}

	return &result, nil
}

// ManualLink creates a Tier 3 manually confirmed transfer match between two bank transactions
// belonging to distinct accounts within the same family. Supports cross-currency transfers
// where the user explicitly confirms the pairing.
func (s *Service) ManualLink(
	ctx context.Context,
	familyID, userID uuid.UUID,
	req ManualLinkRequest,
) (*TransferMatch, error) {
	if s.pool == nil {
		return nil, errors.New("transfermatch service pool is nil")
	}
	if err := validateManualLinkRequest(req); err != nil {
		return nil, err
	}

	var result *TransferMatch
	err := database.WithFamilyUserTx(ctx, s.pool, familyID, userID, func(tx pgx.Tx) error {
		var err error
		result, err = s.ManualLinkTx(ctx, tx, familyID, userID, req)
		return err
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func validateManualLinkRequest(req ManualLinkRequest) error {
	if req.SourceBankTransactionID == uuid.Nil || req.DestinationBankTransactionID == uuid.Nil {
		return fmt.Errorf("%w: both source and destination transaction IDs are required", ErrInvalidTransferPair)
	}
	if req.SourceBankTransactionID == req.DestinationBankTransactionID {
		return fmt.Errorf("%w: cannot link a transaction to itself", ErrInvalidTransferPair)
	}
	if req.FeeMinor < 0 {
		return ErrNegativeFee
	}
	return nil
}

// ManualLinkTx creates a Tier 3 manually confirmed transfer match inside a caller-owned transaction.
func (s *Service) ManualLinkTx(
	ctx context.Context,
	tx pgx.Tx,
	familyID, userID uuid.UUID,
	req ManualLinkRequest,
) (*TransferMatch, error) {
	if tx == nil {
		return nil, errors.New("transfermatch transaction is nil")
	}
	if err := validateManualLinkRequest(req); err != nil {
		return nil, err
	}

	src, err := loadSingleCandidateTx(ctx, tx, familyID, req.SourceBankTransactionID)
	if err != nil {
		return nil, err
	}
	dst, err := loadSingleCandidateTx(ctx, tx, familyID, req.DestinationBankTransactionID)
	if err != nil {
		return nil, err
	}

	if src.AccountID == dst.AccountID {
		return nil, fmt.Errorf("%w: source and destination must belong to distinct accounts", ErrInvalidTransferPair)
	}
	if !(src.AccountAmountMinor < 0 && dst.AccountAmountMinor > 0) {
		return nil, fmt.Errorf("%w: source must be outflow (< 0) and destination must be inflow (> 0)", ErrInvalidTransferPair)
	}
	if !strings.EqualFold(src.BookingStatus, "posted") || !strings.EqualFold(dst.BookingStatus, "posted") {
		return nil, fmt.Errorf("%w: only posted bank transactions can be linked as transfers", ErrInvalidTransferPair)
	}
	if strings.EqualFold(src.OperationType, "refund") || strings.EqualFold(dst.OperationType, "refund") ||
		strings.EqualFold(src.OperationType, "card_check") || strings.EqualFold(dst.OperationType, "card_check") ||
		strings.EqualFold(src.OperationType, "fee") || strings.EqualFold(dst.OperationType, "fee") ||
		strings.EqualFold(src.OperationType, "atm_cash") || strings.EqualFold(dst.OperationType, "atm_cash") ||
		IsCreditCardFeeOrInterest(src) || IsCreditCardFeeOrInterest(dst) {
		return nil, fmt.Errorf("%w: refunds, fees, ATM cash, and card checks cannot be linked as transfers", ErrInvalidTransferPair)
	}

	// Canonical account-first lock ordering
	if err := lockFamilyAccounts(ctx, tx, familyID, []uuid.UUID{src.AccountID, dst.AccountID}); err != nil {
		return nil, err
	}

	// Check if this pair was previously rejected so manual override is transparently audited (FINDING-3.1-012)
	var priorRejected bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM public.transfer_rejections
			WHERE family_id = $1
			  AND LEAST(source_bank_transaction_id, destination_bank_transaction_id) = LEAST($2::uuid, $3::uuid)
			  AND GREATEST(source_bank_transaction_id, destination_bank_transaction_id) = GREATEST($2::uuid, $3::uuid)
		)
	`, familyID, src.ID, dst.ID).Scan(&priorRejected); err != nil {
		return nil, fmt.Errorf("check prior transfer rejections: %w", err)
	}

	// Ensure neither transaction is already in an active match (either endpoint role)
	var existingActive bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM public.transfer_matches
			WHERE family_id = $1
			  AND status IN ('auto_confirmed', 'confirmed', 'suggested')
			  AND (
			      source_bank_transaction_id IN ($2, $3)
			      OR destination_bank_transaction_id IN ($2, $3)
			  )
		)
	`, familyID, src.ID, dst.ID).Scan(&existingActive); err != nil {
		return nil, fmt.Errorf("check active transfer matches: %w", err)
	}
	if existingActive {
		return nil, ErrTransactionAlreadyLinked
	}

	isCCRepay, _, ccEvidence := ClassifyCreditCardRepayment(src, dst)
	crossCurrency := !strings.EqualFold(src.AccountCurrency, dst.AccountCurrency)

	// For same-currency manual transfers, fee_minor cannot exceed the outflow magnitude (FINDING-3.2-002).
	if !crossCurrency && uint64(req.FeeMinor) > absMinorUint64(src.AccountAmountMinor) {
		return nil, fmt.Errorf("%w: same-currency fee_minor (%d) exceeds source outflow magnitude", ErrInvalidTransferPair, req.FeeMinor)
	}

	var amountDeltaMinor int64
	if !crossCurrency {
		srcAbs := absMinorUint64(src.AccountAmountMinor)
		dstAbs := uint64(dst.AccountAmountMinor)
		if srcAbs >= dstAbs && (srcAbs-dstAbs) <= uint64(mathMaxInt64) {
			amountDeltaMinor = int64(srcAbs - dstAbs)
		}
	}

	evidence := []string{"manual_user_link"}
	if crossCurrency {
		evidence = append(evidence, "cross_currency_user_confirmed")
	} else {
		evidence = append(evidence, "same_currency")
	}
	if isCCRepay {
		evidence = append(evidence, ccEvidence...)
	}
	if priorRejected {
		evidence = append(evidence, "overrides_prior_rejection")
	}

	txDelta := absDuration(src.TransactionTime, dst.TransactionTime)
	var postedDeltaSec *int64
	if src.PostedTime != nil && dst.PostedTime != nil {
		sec := int64(absDuration(*src.PostedTime, *dst.PostedTime).Seconds())
		postedDeltaSec = &sec
	}

	expl := MatchExplanation{
		RuleVersion:             matcherRuleVersion,
		Tier:                    3,
		Scenario:                "tier3_manual_link",
		EvidenceCodes:           evidence,
		Summary:                 fmt.Sprintf("Tier 3 manual transfer link confirmed by user (cross_currency=%v)", crossCurrency),
		TimeDeltaSeconds:        int64(txDelta.Seconds()),
		PostedDeltaSeconds:      postedDeltaSec,
		AmountDeltaMinor:        amountDeltaMinor,
		FeeMinor:                req.FeeMinor,
		SourceCurrency:          src.AccountCurrency,
		DestinationCurrency:     dst.AccountCurrency,
		CrossCurrency:           crossCurrency,
		IsCreditCardRepayment:   isCCRepay,
		OverridesPriorRejection: priorRejected,
		ManualReason:            strings.TrimSpace(req.Reason),
	}
	explBytes, err := json.Marshal(expl)
	if err != nil {
		return nil, fmt.Errorf("marshal manual link explanation: %w", err)
	}

	var result TransferMatch
	matchID := uuid.New()
	var matchTypeStr, statusStr string
	var storedExpl []byte
	err = tx.QueryRow(ctx, `
		INSERT INTO public.transfer_matches (
			id, family_id, source_bank_transaction_id, destination_bank_transaction_id,
			match_type, confidence_score, status, fee_minor, is_credit_card_repayment,
			matched_by_user_id, match_explanation
		) VALUES (
			$1, $2, $3, $4,
			'manual', 100.00, 'confirmed', $5, $6,
			$7, $8::jsonb
		)
		RETURNING id, family_id, source_bank_transaction_id, destination_bank_transaction_id,
		          match_type, confidence_score::text, status, fee_minor, is_credit_card_repayment,
		          matched_by_user_id, matched_at, match_explanation, created_at, updated_at
	`,
		matchID, familyID, src.ID, dst.ID,
		req.FeeMinor, isCCRepay, userID, explBytes,
	).Scan(
		&result.ID, &result.FamilyID, &result.SourceTxID, &result.DestTxID,
		&matchTypeStr, &result.ConfidenceScore, &statusStr, &result.FeeMinor, &result.IsCreditCardRepayment,
		&result.MatchedByUserID, &result.MatchedAt, &storedExpl, &result.CreatedAt, &result.UpdatedAt,
	)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return nil, ErrTransactionAlreadyLinked
		}
		return nil, fmt.Errorf("insert manual transfer match: %w", err)
	}
	result.MatchType = MatchType(matchTypeStr)
	result.Status = MatchStatus(statusStr)
	_ = json.Unmarshal(storedExpl, &result.Explanation)

	// Non-destructive accounting_entries linkage
	if err := linkAccountingEntriesNonDestructively(ctx, tx, familyID, result.ID, result.SourceTxID, result.DestTxID); err != nil {
		return nil, err
	}

	auditJSON, _ := json.Marshal(map[string]any{
		"source_bank_transaction_id":      result.SourceTxID.String(),
		"destination_bank_transaction_id": result.DestTxID.String(),
		"fee_minor":                       result.FeeMinor,
		"is_credit_card_repayment":        result.IsCreditCardRepayment,
		"cross_currency":                  crossCurrency,
		"overrides_prior_rejection":       priorRejected,
		"reason":                          strings.TrimSpace(req.Reason),
	})
	if _, err := tx.Exec(ctx, `
		INSERT INTO public.audit_logs (family_id, user_id, entity_type, entity_id, action, new_values)
		VALUES ($1, $2, 'transfer_matches', $3, 'manual_link_transfer', $4)
	`, familyID, userID, result.ID, auditJSON); err != nil {
		return nil, fmt.Errorf("insert manual_link_transfer audit log: %w", err)
	}

	return &result, nil
}

// ListSuggestedMatches returns all pending suggested transfer matches for a family
// ordered deterministically by confidence_score DESC, created_at ASC, id ASC.
func (s *Service) ListSuggestedMatches(ctx context.Context, familyID uuid.UUID) ([]TransferMatch, error) {
	if s.pool == nil {
		return nil, errors.New("transfermatch service pool is nil")
	}

	var matches []TransferMatch
	err := database.WithFamilyTx(ctx, s.pool, familyID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id, family_id, source_bank_transaction_id, destination_bank_transaction_id,
			       match_type, confidence_score::text, status, fee_minor, is_credit_card_repayment,
			       matched_by_user_id, matched_at, match_explanation, created_at, updated_at
			FROM public.transfer_matches
			WHERE family_id = $1 AND status = 'suggested'
			ORDER BY confidence_score DESC, created_at ASC, id ASC
		`, familyID)
		if err != nil {
			return fmt.Errorf("list suggested transfer matches: %w", err)
		}
		defer rows.Close()

		for rows.Next() {
			var tm TransferMatch
			var mtStr, stStr string
			var explBytes []byte
			if err := rows.Scan(
				&tm.ID, &tm.FamilyID, &tm.SourceTxID, &tm.DestTxID,
				&mtStr, &tm.ConfidenceScore, &stStr, &tm.FeeMinor, &tm.IsCreditCardRepayment,
				&tm.MatchedByUserID, &tm.MatchedAt, &explBytes, &tm.CreatedAt, &tm.UpdatedAt,
			); err != nil {
				return fmt.Errorf("scan suggested transfer match: %w", err)
			}
			tm.MatchType = MatchType(mtStr)
			tm.Status = MatchStatus(stStr)
			_ = json.Unmarshal(explBytes, &tm.Explanation)
			matches = append(matches, tm)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return matches, nil
}

func lockFamilyAccounts(ctx context.Context, tx pgx.Tx, familyID uuid.UUID, scopedIDs []uuid.UUID) error {
	if len(scopedIDs) > 0 {
		seen := make(map[uuid.UUID]struct{}, len(scopedIDs))
		unique := make([]uuid.UUID, 0, len(scopedIDs))
		for _, id := range scopedIDs {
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

func loadRejectedPairs(ctx context.Context, tx pgx.Tx, familyID uuid.UUID) (map[PairKey]struct{}, error) {
	rows, err := tx.Query(ctx, `
		SELECT source_bank_transaction_id, destination_bank_transaction_id
		FROM public.transfer_rejections
		WHERE family_id = $1
	`, familyID)
	if err != nil {
		return nil, fmt.Errorf("load transfer rejections: %w", err)
	}
	defer rows.Close()

	out := make(map[PairKey]struct{})
	for rows.Next() {
		var sID, dID uuid.UUID
		if err := rows.Scan(&sID, &dID); err != nil {
			return nil, fmt.Errorf("scan transfer rejection: %w", err)
		}
		out[MakePairKey(sID, dID)] = struct{}{}
	}
	return out, rows.Err()
}

func loadUnmatchedPostedTransactions(ctx context.Context, tx pgx.Tx, familyID uuid.UUID) ([]CandidateTx, error) {
	rows, err := tx.Query(ctx, `
		SELECT bt.id, bt.family_id, bt.account_id, a.type, a.bank_connection_id,
		       bt.account_amount_minor, bt.account_currency,
		       bt.operation_type, bt.booking_status,
		       bt.transaction_time, bt.posted_time,
		       COALESCE(bt.merchant_name, ''), bt.raw_description,
		       bt.mcc, COALESCE(bt.bank_category, ''),
		       bt.related_bank_transaction_id
		FROM public.bank_transactions bt
		JOIN public.accounts a ON a.id = bt.account_id AND a.family_id = bt.family_id
		WHERE bt.family_id = $1
		  AND bt.booking_status = 'posted'
		  AND NOT EXISTS (
		      SELECT 1 FROM public.transfer_matches tm
		      WHERE tm.family_id = bt.family_id
		        AND tm.status IN ('auto_confirmed', 'confirmed', 'suggested')
		        AND (tm.source_bank_transaction_id = bt.id OR tm.destination_bank_transaction_id = bt.id)
		  )
		ORDER BY bt.transaction_time ASC, bt.id ASC
	`, familyID)
	if err != nil {
		return nil, fmt.Errorf("load unmatched posted transactions: %w", err)
	}
	defer rows.Close()

	var out []CandidateTx
	for rows.Next() {
		var c CandidateTx
		if err := rows.Scan(
			&c.ID, &c.FamilyID, &c.AccountID, &c.AccountType, &c.BankConnectionID,
			&c.AccountAmountMinor, &c.AccountCurrency,
			&c.OperationType, &c.BookingStatus,
			&c.TransactionTime, &c.PostedTime,
			&c.MerchantName, &c.RawDescription,
			&c.MCC, &c.BankCategory,
			&c.RelatedBankTransactionID,
		); err != nil {
			return nil, fmt.Errorf("scan candidate transaction: %w", err)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func loadSingleCandidateTx(ctx context.Context, tx pgx.Tx, familyID, txID uuid.UUID) (CandidateTx, error) {
	var c CandidateTx
	err := tx.QueryRow(ctx, `
		SELECT bt.id, bt.family_id, bt.account_id, a.type, a.bank_connection_id,
		       bt.account_amount_minor, bt.account_currency,
		       bt.operation_type, bt.booking_status,
		       bt.transaction_time, bt.posted_time,
		       COALESCE(bt.merchant_name, ''), bt.raw_description,
		       bt.mcc, COALESCE(bt.bank_category, ''),
		       bt.related_bank_transaction_id
		FROM public.bank_transactions bt
		JOIN public.accounts a ON a.id = bt.account_id AND a.family_id = bt.family_id
		WHERE bt.family_id = $1 AND bt.id = $2
	`, familyID, txID).Scan(
		&c.ID, &c.FamilyID, &c.AccountID, &c.AccountType, &c.BankConnectionID,
		&c.AccountAmountMinor, &c.AccountCurrency,
		&c.OperationType, &c.BookingStatus,
		&c.TransactionTime, &c.PostedTime,
		&c.MerchantName, &c.RawDescription,
		&c.MCC, &c.BankCategory,
		&c.RelatedBankTransactionID,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return CandidateTx{}, fmt.Errorf("%w: %s", ErrTransactionNotFound, txID)
	}
	if err != nil {
		return CandidateTx{}, fmt.Errorf("load candidate transaction %s: %w", txID, err)
	}
	return c, nil
}

// linkAccountingEntriesNonDestructively sets transfer_match_id on all accounting_entries
// belonging to sourceTxID or destTxID without touching category_id, user_comment, or classification.
func linkAccountingEntriesNonDestructively(
	ctx context.Context,
	tx pgx.Tx,
	familyID, matchID, sourceTxID, destTxID uuid.UUID,
) error {
	// Lock entries in ascending id order before updating to guarantee deadlock freedom.
	_, err := tx.Exec(ctx, `
		UPDATE public.accounting_entries
		SET transfer_match_id = $2,
		    updated_at = NOW()
		WHERE id IN (
			SELECT id FROM public.accounting_entries
			WHERE family_id = $1
			  AND bank_transaction_id IN ($3, $4)
			ORDER BY id ASC
			FOR UPDATE
		)
	`, familyID, matchID, sourceTxID, destTxID)
	if err != nil {
		return fmt.Errorf("non-destructively link accounting entries to transfer match %s: %w", matchID, err)
	}
	return nil
}
