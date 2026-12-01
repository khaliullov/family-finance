package statement

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/khaliullov/family-finance/internal/crypto"
	"github.com/khaliullov/family-finance/internal/database"
	"github.com/khaliullov/family-finance/internal/domain"
)

// PromotionResult encapsulates statistics of an atomic batch ledger commit.
type PromotionResult struct {
	BatchID                uuid.UUID  `json:"batch_id"`
	TransactionsCommitted  int        `json:"transactions_committed"`
	TransactionsSettled    int        `json:"transactions_settled"`
	TransactionsCancelled  int        `json:"transactions_cancelled"`
	TransactionsSkipped    int        `json:"transactions_skipped"`
	BalanceSnapshotUpdated bool       `json:"balance_snapshot_updated"`
	NewAccountBalanceMinor *int64     `json:"new_account_balance_minor,omitempty"`
	BalanceUpdatedAt       *time.Time `json:"balance_updated_at,omitempty"`
}

// Service orchestrates generic statement document storage, staging, and atomic ledger promotion.
type Service struct {
	pool      *pgxpool.Pool
	repo      *Repository
	cryptoKey []byte
	parsers   *ParserRegistry
}

func NewService(pool *pgxpool.Pool, cryptoKey []byte, parsers *ParserRegistry) *Service {
	return &Service{
		pool:      pool,
		repo:      NewRepository(),
		cryptoKey: cryptoKey,
		parsers:   parsers,
	}
}

// RecordAuditEvent logs a structured, non-repudiation audit event to public.audit_logs.
func recordAuditEvent(ctx context.Context, tx DBTX, familyID uuid.UUID, userID *uuid.UUID, entityType string, entityID uuid.UUID, action string, oldValues, newValues any) error {
	var oldJSON, newJSON []byte
	if oldValues != nil {
		oldJSON, _ = json.Marshal(oldValues)
	}
	if newValues != nil {
		newJSON, _ = json.Marshal(newValues)
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO public.audit_logs (
			id, family_id, user_id, entity_type, entity_id, action, old_values, new_values, created_at
		) VALUES (
			gen_random_uuid(), $1, $2, $3, $4, $5, $6, $7, NOW()
		)
	`, familyID, userID, entityType, entityID, action, oldJSON, newJSON)
	return err
}

func derefStr(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

const canonicalUTCTimeFormat = "2006-01-02T15:04:05.000000Z"

func formatCanonicalUTCTime(t time.Time) string {
	return t.UTC().Truncate(time.Microsecond).Format(canonicalUTCTimeFormat)
}

func formatCanonicalOptUTCTime(t *time.Time) string {
	if t == nil {
		return ""
	}
	return formatCanonicalUTCTime(*t)
}

// lenPrefixField encodes a string with its UTF-8 byte length ("<bytes>:<val>;"),
// matching PostgreSQL public.len_prefix_field byte-for-byte with zero delimiter ambiguity.
func lenPrefixField(val string) string {
	return strconv.Itoa(len(val)) + ":" + val + ";"
}

// computeStagedRowIdentityDigest computes a collision-free length-prefixed SHA-256 digest over
// all per-row identity-bearing attributes of a staged row (bound to row.RowRevision, independent
// of batch-wide batch_revision so multi-row batches with multiple manual overrides promote cleanly),
// matching PostgreSQL public.compute_staged_row_identity_digest byte-for-byte.
func computeStagedRowIdentityDigest(row *StagedBankTransaction) string {
	var b strings.Builder
	b.WriteString(lenPrefixField(row.FamilyID.String()))
	b.WriteString(lenPrefixField(row.AccountID.String()))
	b.WriteString(lenPrefixField(row.BatchID.String()))
	b.WriteString(lenPrefixField(row.ID.String()))
	b.WriteString(lenPrefixField(strconv.Itoa(row.RowRevision)))
	b.WriteString(lenPrefixField(strings.TrimSpace(row.OperationType)))
	b.WriteString(lenPrefixField(strings.ToLower(strings.TrimSpace(row.BookingStatus))))
	b.WriteString(lenPrefixField(strconv.FormatInt(row.AmountMinor, 10)))
	b.WriteString(lenPrefixField(strings.ToUpper(strings.TrimSpace(row.Currency))))
	b.WriteString(lenPrefixField(strconv.FormatInt(row.AccountAmountMinor, 10)))
	b.WriteString(lenPrefixField(strings.ToUpper(strings.TrimSpace(row.AccountCurrency))))
	b.WriteString(lenPrefixField(strings.TrimSpace(derefStr(row.SourceExternalID))))
	b.WriteString(lenPrefixField(strings.TrimSpace(derefStr(row.CardMask))))
	b.WriteString(lenPrefixField(formatCanonicalUTCTime(row.TransactionTime)))
	b.WriteString(lenPrefixField(formatCanonicalOptUTCTime(row.SettledTime)))
	b.WriteString(lenPrefixField(row.RawDescription))
	b.WriteString(lenPrefixField(derefStr(row.MerchantName)))
	b.WriteString(lenPrefixField(row.ImportFingerprint))
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])
}

// computeStagedIdentityDigest computes a legacy batch-revision-coupled SHA-256 digest matching
// Migration 000024 public.compute_staged_identity_digest.
func computeStagedIdentityDigest(row *StagedBankTransaction, batchRevision int) string {
	var b strings.Builder
	b.WriteString(lenPrefixField(row.FamilyID.String()))
	b.WriteString(lenPrefixField(row.AccountID.String()))
	b.WriteString(lenPrefixField(row.BatchID.String()))
	b.WriteString(lenPrefixField(row.ID.String()))
	b.WriteString(lenPrefixField(strconv.Itoa(batchRevision)))
	b.WriteString(lenPrefixField(strconv.Itoa(row.RowRevision)))
	b.WriteString(lenPrefixField(strings.TrimSpace(row.OperationType)))
	b.WriteString(lenPrefixField(strings.ToLower(strings.TrimSpace(row.BookingStatus))))
	b.WriteString(lenPrefixField(strconv.FormatInt(row.AmountMinor, 10)))
	b.WriteString(lenPrefixField(strings.ToUpper(strings.TrimSpace(row.Currency))))
	b.WriteString(lenPrefixField(strconv.FormatInt(row.AccountAmountMinor, 10)))
	b.WriteString(lenPrefixField(strings.ToUpper(strings.TrimSpace(row.AccountCurrency))))
	b.WriteString(lenPrefixField(strings.TrimSpace(derefStr(row.SourceExternalID))))
	b.WriteString(lenPrefixField(strings.TrimSpace(derefStr(row.CardMask))))
	b.WriteString(lenPrefixField(formatCanonicalUTCTime(row.TransactionTime)))
	b.WriteString(lenPrefixField(formatCanonicalOptUTCTime(row.SettledTime)))
	b.WriteString(lenPrefixField(row.RawDescription))
	b.WriteString(lenPrefixField(derefStr(row.MerchantName)))
	b.WriteString(lenPrefixField(row.ImportFingerprint))
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])
}

// computeExistingTxIdentityDigest computes a collision-free length-prefixed SHA-256 digest over
// all live identity-bearing attributes of a target bank_transaction, matching PostgreSQL
// public.compute_existing_tx_identity_digest byte-for-byte.
func computeExistingTxIdentityDigest(ex *externalIDExistingTx) string {
	var b strings.Builder
	b.WriteString(lenPrefixField(ex.familyID.String()))
	b.WriteString(lenPrefixField(ex.accountID.String()))
	b.WriteString(lenPrefixField(ex.id.String()))
	b.WriteString(lenPrefixField(strings.TrimSpace(ex.operationType)))
	b.WriteString(lenPrefixField(strings.TrimSpace(derefStr(ex.externalID))))
	b.WriteString(lenPrefixField(strings.TrimSpace(derefStr(ex.cardMask))))
	b.WriteString(lenPrefixField(formatCanonicalUTCTime(ex.transactionTime)))
	b.WriteString(lenPrefixField(strconv.FormatInt(ex.amountMinor, 10)))
	b.WriteString(lenPrefixField(strings.ToUpper(strings.TrimSpace(ex.currency))))
	b.WriteString(lenPrefixField(strconv.FormatInt(ex.accountAmountMinor, 10)))
	b.WriteString(lenPrefixField(strings.ToUpper(strings.TrimSpace(ex.accountCurrency))))
	b.WriteString(lenPrefixField(ex.rawDescription))
	b.WriteString(lenPrefixField(derefStr(ex.merchantName)))
	b.WriteString(lenPrefixField(ex.fingerprintHash))
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])
}

// validateHardLifecycleInvariants enforces non-negotiable financial invariants that can NEVER be
// bypassed, even by an explicit DB-verified manual lifecycle override.
func validateHardLifecycleInvariants(
	row *StagedBankTransaction,
	effectiveOpType string,
	ex *externalIDExistingTx,
	action string,
	allowAlreadyCancelled bool,
) error {
	if ex.familyID != row.FamilyID {
		return errors.New("target transaction belongs to different family")
	}
	if ex.accountID != row.AccountID {
		return errors.New("target transaction belongs to different account")
	}
	switch action {
	case ResolutionActionApplySettlement:
		if !strings.EqualFold(strings.TrimSpace(row.BookingStatus), "posted") {
			return fmt.Errorf("cannot apply_settlement from staged row in booking_status %s", row.BookingStatus)
		}
		if ex.bookingStatus != "pending" {
			return fmt.Errorf("target transaction %s is in status %s (expected pending)", ex.id, ex.bookingStatus)
		}
	case ResolutionActionReleasePending:
		if !strings.EqualFold(strings.TrimSpace(row.BookingStatus), "cancelled") {
			return fmt.Errorf("cannot release_pending from staged row in booking_status %s", row.BookingStatus)
		}
		if ex.bookingStatus != "pending" && (!allowAlreadyCancelled || ex.bookingStatus != "cancelled") {
			return fmt.Errorf("target transaction %s is in status %s (expected pending)", ex.id, ex.bookingStatus)
		}
	default:
		return fmt.Errorf("invalid lifecycle action %s", action)
	}
	if !strings.EqualFold(strings.TrimSpace(ex.accountCurrency), strings.TrimSpace(row.AccountCurrency)) {
		return fmt.Errorf("target transaction currency %s does not match row currency %s", ex.accountCurrency, row.AccountCurrency)
	}
	if !strings.EqualFold(strings.TrimSpace(ex.currency), strings.TrimSpace(row.Currency)) {
		return fmt.Errorf("target transaction original currency %s does not match row original currency %s", ex.currency, row.Currency)
	}
	if (ex.accountAmountMinor < 0 && row.AccountAmountMinor > 0) ||
		(ex.accountAmountMinor > 0 && row.AccountAmountMinor < 0) ||
		(ex.amountMinor < 0 && row.AmountMinor > 0) ||
		(ex.amountMinor > 0 && row.AmountMinor < 0) {
		return fmt.Errorf("manual override cannot flip transaction direction/sign (%d/%d vs %d/%d)",
			ex.accountAmountMinor, ex.amountMinor, row.AccountAmountMinor, row.AmountMinor)
	}
	if ((ex.accountAmountMinor == 0) != (row.AccountAmountMinor == 0) ||
		(ex.amountMinor == 0) != (row.AmountMinor == 0)) &&
		!(effectiveOpType == "card_check" && ex.operationType == "card_check") {
		return errors.New("manual override cannot mix zero and non-zero amounts")
	}
	if externalIDsConflict(row.SourceExternalID, ex.externalID) {
		return errors.New("manual override cannot link conflicting non-empty external_ids")
	}
	return nil
}

// consumeDBStagedLifecycleOverride invokes the DB-enforced SECURITY DEFINER routine
// public.consume_staged_lifecycle_override to verify and atomically consume a single-use,
// per-row revision-bound, digest-bound manual override from public.staged_lifecycle_overrides.
func consumeDBStagedLifecycleOverride(
	ctx context.Context,
	tx pgx.Tx,
	familyID, accountID, batchID uuid.UUID,
	row *StagedBankTransaction,
	ex *externalIDExistingTx,
	action string,
) (bool, error) {
	expectedStagedDigest := computeStagedRowIdentityDigest(row)
	expectedTargetDigest := computeExistingTxIdentityDigest(ex)
	var consumed bool
	err := tx.QueryRow(ctx, `
		SELECT public.consume_staged_lifecycle_override($1, $2, $3, $4, $5, $6, $7, $8)
	`,
		familyID, accountID, batchID, row.ID, ex.id, action,
		expectedStagedDigest, expectedTargetDigest,
	).Scan(&consumed)
	if err != nil {
		return false, err
	}
	return consumed, nil
}

// UploadAndStage validates the uploaded document, encrypts and stores it, executes format parsing,
// evaluates balance reconciliation, executes deduplication matching, and stages transactions in the buffer.
func (s *Service) UploadAndStage(
	ctx context.Context,
	familyID, userID, accountID uuid.UUID,
	filename string,
	r io.Reader,
	sizeBytes int64,
	parser StatementParser,
) (*StatementImportBatch, error) {
	if familyID == uuid.Nil || userID == uuid.Nil || accountID == uuid.Nil {
		return nil, ErrTenantContextMismatch
	}
	if sizeBytes <= 0 || sizeBytes > domain.MaxStatementUploadBytes {
		return nil, ErrFileTooLarge
	}

	// Sanitize original filename to prevent path traversal
	cleanFilename := filepath.Base(filepath.Clean(filename))
	if cleanFilename == "." || cleanFilename == "/" || cleanFilename == "" {
		cleanFilename = "statement.csv"
	}

	// Read bounded content (10 MiB limit)
	rawBytes, err := io.ReadAll(io.LimitReader(r, domain.MaxStatementUploadBytes+1))
	if err != nil {
		return nil, fmt.Errorf("failed to read statement content: %w", err)
	}
	if int64(len(rawBytes)) > domain.MaxStatementUploadBytes {
		return nil, ErrFileTooLarge
	}
	if len(rawBytes) == 0 {
		return nil, errors.New("uploaded statement file is empty")
	}

	// Auto-sniff parser if not explicitly provided
	if parser == nil {
		if s.parsers == nil {
			return nil, ErrParserNotFound
		}
		headerLen := 4096
		if len(rawBytes) < headerLen {
			headerLen = len(rawBytes)
		}
		sniffed, ok := s.parsers.Sniff(rawBytes[:headerLen])
		if !ok {
			return nil, ErrParserNotFound
		}
		parser = sniffed
	}

	hashBytes := sha256.Sum256(rawBytes)
	contentHash := hex.EncodeToString(hashBytes[:])

	docID := uuid.New()
	batchID := uuid.New()

	// Encrypt using STMT envelope with AAD tenant binding
	encryptedBytes, err := crypto.EncryptStatementDocument(s.cryptoKey, familyID, docID, rawBytes)
	if err != nil {
		return nil, fmt.Errorf("failed to encrypt statement document: %w", err)
	}

	var batch StatementImportBatch

	err = database.WithFamilyUserTx(ctx, s.pool, familyID, userID, func(tx pgx.Tx) error {
		// 1. Acquire two-slot concurrency lock for family
		_, err := AcquireFamilyImportSlot(ctx, tx, familyID)
		if err != nil {
			return err
		}

		// 2. Verify account exists and lock row, retrieving selector criteria
		var accountCurrency, accountName, accountType string
		var accountExtID *string
		var isArchived bool
		err = tx.QueryRow(ctx, `
			SELECT currency, name, type, external_id, is_archived
			FROM public.accounts
			WHERE family_id = $1 AND id = $2
			FOR UPDATE
		`, familyID, accountID).Scan(&accountCurrency, &accountName, &accountType, &accountExtID, &isArchived)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("target account not found: %w", pgx.ErrNoRows)
			}
			return fmt.Errorf("failed to query account: %w", err)
		}
		if isArchived {
			return ErrAccountArchived
		}

		// Retrieve registered card masks for account to aid deterministic filtering
		cardRows, err := tx.Query(ctx, `
			SELECT masked_pan FROM public.cards
			WHERE family_id = $1 AND account_id = $2
		`, familyID, accountID)
		var cardMasks []string
		if err == nil {
			for cardRows.Next() {
				var pan string
				if err := cardRows.Scan(&pan); err == nil {
					cardMasks = append(cardMasks, pan)
				}
			}
			cardRows.Close()
		}

		extIDStr := ""
		if accountExtID != nil {
			extIDStr = *accountExtID
		}

		selector := AccountSelector{
			AccountID:   accountID,
			AccountName: accountName,
			AccountType: accountType,
			Currency:    accountCurrency,
			ExternalID:  extIDStr,
			CardMasks:   cardMasks,
		}
		parseCtx := WithAccountSelector(ctx, selector)

		// 3. Insert encrypted document record
		doc := StatementDocument{
			ID:               docID,
			FamilyID:         familyID,
			UploadedByUserID: userID,
			OriginalFilename: cleanFilename,
			FileSizeBytes:    int64(len(rawBytes)),
			ContentHash:      contentHash,
			MIMEType:         "text/csv",
			EncryptedContent: encryptedBytes,
			CreatedAt:        time.Now().UTC(),
		}
		if err := s.repo.InsertDocument(ctx, tx, &doc); err != nil {
			return err
		}

		// 4. Parse document using resolved parser
		parsed, err := parser.Parse(parseCtx, bytes.NewReader(rawBytes), accountCurrency)
		if err != nil {
			return fmt.Errorf("parser failed: %w", err)
		}
		if len(parsed.Rows) > 50000 {
			return ErrTooManyRows
		}

		// 5. Evaluate balance reconciliation
		recon, err := EvaluateReconciliation(
			accountCurrency,
			parsed.PeriodStartDate, parsed.PeriodEndDate,
			parsed.OpeningBalanceMinor, parsed.ClosingBalanceMinor,
			parsed.Rows,
		)
		if err != nil {
			return fmt.Errorf("failed to evaluate reconciliation: %w", err)
		}

		// 6. Match staged rows against database
		stagedRows, err := MatchStagedRows(ctx, tx, familyID, accountID, batchID, parsed.Rows)
		if err != nil {
			return fmt.Errorf("deduplication matching failed: %w", err)
		}

		duplicateCount := 0
		discrepancyCount := 0
		if recon.Classification == ReconciliationDiscrepancy {
			discrepancyCount++
		}
		for _, row := range stagedRows {
			if row.DuplicateStatus == DuplicateStatusConfirmed {
				duplicateCount++
			}
			if row.DuplicateStatus == DuplicateStatusPotential {
				discrepancyCount++
			}
		}

		// 7. Insert statement import batch
		batch = StatementImportBatch{
			ID:                     batchID,
			FamilyID:               familyID,
			AccountID:              accountID,
			DocumentID:             docID,
			SourceFormat:           parser.Profile().FormatID,
			ParserVersion:          parsed.ParserVersion,
			Status:                 BatchStatusStaged,
			ReconciliationStatus:   recon.Classification,
			PeriodStartDate:        parsed.PeriodStartDate,
			PeriodEndDate:          parsed.PeriodEndDate,
			TotalRows:              len(parsed.Rows),
			StagedCount:            len(stagedRows),
			DuplicateCount:         duplicateCount,
			DiscrepancyCount:       discrepancyCount,
			OpeningBalanceMinor:    parsed.OpeningBalanceMinor,
			ClosingBalanceMinor:    parsed.ClosingBalanceMinor,
			CalculatedBalanceMinor: recon.CalculatedBalanceMinor,
			BatchRevision:          1,
			UnmatchedRowsCount:     parsed.UnmatchedRowsCount,
			DiscoveredAccounts:     parsed.DiscoveredAccounts,
			UnmatchedAccounts:      parsed.UnmatchedAccounts,
			CreatedAt:              time.Now().UTC(),
			UpdatedAt:              time.Now().UTC(),
		}
		if err := s.repo.InsertBatch(ctx, tx, &batch); err != nil {
			return err
		}

		// 8. Insert staged rows buffer
		if err := s.repo.InsertStagedTransactions(ctx, tx, stagedRows); err != nil {
			return err
		}

		// 9. Record audit event
		_ = recordAuditEvent(ctx, tx, familyID, &userID, "statement_import_batch", batchID, "statement_uploaded", nil, map[string]any{
			"account_id":    accountID,
			"source_format": parser.Profile().FormatID,
			"total_rows":    len(parsed.Rows),
			"filename":      cleanFilename,
		})

		return nil
	})
	if err != nil {
		return nil, err
	}

	return &batch, nil
}

// GetImportPreview constructs a comprehensive, safe preview of an import batch and all its staged rows.
func (s *Service) GetImportPreview(ctx context.Context, familyID, batchID uuid.UUID) (*ImportPreviewResponse, error) {
	if familyID == uuid.Nil || batchID == uuid.Nil {
		return nil, ErrTenantContextMismatch
	}

	var preview ImportPreviewResponse

	err := database.WithFamilyTx(ctx, s.pool, familyID, func(tx pgx.Tx) error {
		batch, err := s.repo.GetBatchByID(ctx, tx, familyID, batchID)
		if err != nil {
			return err
		}

		doc, err := s.repo.GetDocumentByID(ctx, tx, familyID, batch.DocumentID)
		if err != nil {
			return err
		}

		stagedRows, err := s.repo.GetStagedTransactionsByBatch(ctx, tx, familyID, batchID)
		if err != nil {
			return err
		}

		// Compute metrics
		summary := ImportSummary{
			ImportID:               batch.ID,
			AccountID:              batch.AccountID,
			Status:                 batch.Status,
			BatchRevision:          batch.BatchRevision,
			ApprovedBatchRevision:  batch.ApprovedBatchRevision,
			SourceFormat:           batch.SourceFormat,
			ParserVersion:          batch.ParserVersion,
			OriginalFilename:       doc.OriginalFilename,
			TotalRows:              batch.TotalRows,
			DiscrepancyCount:       batch.DiscrepancyCount,
			ReconciliationStatus:   batch.ReconciliationStatus,
			OpeningBalanceMinor:    batch.OpeningBalanceMinor,
			ClosingBalanceMinor:    batch.ClosingBalanceMinor,
			CalculatedBalanceMinor: batch.CalculatedBalanceMinor,
			PeriodStartDate:        batch.PeriodStartDate,
			PeriodEndDate:          batch.PeriodEndDate,
			ApprovedByUserID:       batch.ApprovedByUserID,
			ApprovedAt:             batch.ApprovedAt,
			ErrorCode:              batch.ErrorCode,
			ErrorMessage:           batch.ErrorMessage,
			CreatedAt:              batch.CreatedAt,
			UpdatedAt:              batch.UpdatedAt,
		}

		rowsPreview := make([]StagedRowPreview, 0, len(stagedRows))
		for _, row := range stagedRows {
			isCancelled := row.BookingStatus == "cancelled"
			isConfirmedDup := row.DuplicateStatus == DuplicateStatusConfirmed
			isPotentialDup := row.DuplicateStatus == DuplicateStatusPotential
			isPendingRow := row.BookingStatus == "pending"
			isPendingResolution := row.ResolutionAction == ResolutionActionPending
			isTransfer := row.OperationType == "transfer_in" || row.OperationType == "transfer_out"
			isRefund := row.OperationType == "refund"
			isReleasePending := row.ResolutionAction == ResolutionActionReleasePending
			isApplySettlement := row.ResolutionAction == ResolutionActionApplySettlement

			if (!isCancelled && !isConfirmedDup && row.ResolutionAction != ResolutionActionSkipCancelled) || isReleasePending {
				summary.EligibleRows++
			}
			if isConfirmedDup {
				summary.DuplicateRows++
			}
			if isPendingRow {
				summary.PendingRows++
			}
			if isCancelled {
				summary.CancelledRows++
			}
			if isTransfer {
				summary.TransferCandidates++
			}
			if isRefund {
				summary.RefundCandidates++
			}
			if isPendingResolution || isPotentialDup {
				summary.AmbiguousRows++
			}

			var warnings []string
			if isCancelled && isReleasePending {
				warnings = append(warnings, "Cancelled bank operation: will release and neutralize matching pending authorization hold")
			} else if isCancelled {
				warnings = append(warnings, "Cancelled bank operation: prohibited from ledger promotion")
			}
			if isApplySettlement {
				warnings = append(warnings, "Settlement of prior pending authorization hold")
			}
			if isPotentialDup {
				warnings = append(warnings, "Ambiguous candidate: review against existing transactions required")
			}
			if isPendingRow {
				warnings = append(warnings, "Authorization hold / pending transaction: not posted")
			}
			if isPendingResolution {
				warnings = append(warnings, "Resolution action is pending user review")
			}

			isEligible := (!isCancelled && !isConfirmedDup) || isReleasePending
			if row.ResolutionAction == ResolutionActionSkipDuplicate || row.ResolutionAction == ResolutionActionSkipCancelled {
				isEligible = false
			}

			var candidateIDs []uuid.UUID
			if isPotentialDup || isPendingResolution {
				pRows, err := tx.Query(ctx, `
					SELECT id FROM public.bank_transactions
					WHERE family_id = $1 AND account_id = $2 AND booking_status = 'pending'
					ORDER BY ABS(EXTRACT(EPOCH FROM (transaction_time - $3::TIMESTAMPTZ))) ASC
					LIMIT 5
				`, familyID, row.AccountID, row.TransactionTime.UTC())
				if err == nil {
					for pRows.Next() {
						var cid uuid.UUID
						if err := pRows.Scan(&cid); err == nil {
							candidateIDs = append(candidateIDs, cid)
						}
					}
					pRows.Close()
				}
			}

			rowsPreview = append(rowsPreview, StagedRowPreview{
				ID:                     row.ID,
				RowIndex:               row.RowIndex,
				TransactionTime:        row.TransactionTime,
				SettledTime:            row.SettledTime,
				AmountMinor:            row.AmountMinor,
				Currency:               row.Currency,
				AccountAmountMinor:     row.AccountAmountMinor,
				AccountCurrency:        row.AccountCurrency,
				RawDescription:         row.RawDescription,
				MerchantName:           row.MerchantName,
				BankCategory:           row.BankCategory,
				CategoryID:             row.CategoryID,
				BookingStatus:          row.BookingStatus,
				OperationType:          row.OperationType,
				DuplicateStatus:        row.DuplicateStatus,
				MatchedExistingTxID:    row.MatchedExistingTxID,
				ResolutionAction:       row.ResolutionAction,
				IsEligibleForPromotion: isEligible,
				RequiresReview:         isPendingResolution || isPotentialDup,
				Warnings:               warnings,
				CandidatePendingTxIDs:  candidateIDs,
			})
		}

		preview.Summary = summary
		preview.Rows = rowsPreview
		return nil
	})
	if err != nil {
		return nil, err
	}

	return &preview, nil
}

// GetImportSummary retrieves the statistical summary for a single import batch.
func (s *Service) GetImportSummary(ctx context.Context, familyID, batchID uuid.UUID) (*ImportSummary, error) {
	prev, err := s.GetImportPreview(ctx, familyID, batchID)
	if err != nil {
		return nil, err
	}
	return &prev.Summary, nil
}

// UpdateStagedRow allows the user to reclassify, change category, or change resolution on a staged row.
// Modifying a staged row increments the batch revision and revokes any prior approval snapshot.
func (s *Service) UpdateStagedRow(
	ctx context.Context,
	familyID, userID, batchID, rowID uuid.UUID,
	req UpdateStagedRowRequest,
) (*ImportSummary, error) {
	if familyID == uuid.Nil || userID == uuid.Nil || batchID == uuid.Nil || rowID == uuid.Nil {
		return nil, ErrTenantContextMismatch
	}

	err := database.WithFamilyUserTx(ctx, s.pool, familyID, userID, func(tx pgx.Tx) error {
		// 1. Lock batch FOR UPDATE
		var batchStatus string
		err := tx.QueryRow(ctx, `
			SELECT status FROM public.statement_import_batches
			WHERE family_id = $1 AND id = $2
			FOR UPDATE
		`, familyID, batchID).Scan(&batchStatus)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrBatchNotFound
			}
			return fmt.Errorf("failed to lock batch: %w", err)
		}
		if batchStatus == BatchStatusCommitted {
			return ErrBatchAlreadyCommitted
		}
		if batchStatus == BatchStatusCancelled || batchStatus == BatchStatusPromoting {
			return fmt.Errorf("%w: cannot update staged row on batch in status %s", ErrInvalidBatchState, batchStatus)
		}

		// 2. Retrieve staged row
		row, err := s.repo.GetStagedTransactionByID(ctx, tx, familyID, rowID)
		if err != nil {
			return err
		}
		if row.BatchID != batchID {
			return ErrStagedTransactionNotFound
		}

		// 3. Validate resolution action & cancelled commit prohibition
		if req.ResolutionAction != nil {
			if err := validateResolutionAction(*req.ResolutionAction); err != nil {
				return err
			}
			if row.BookingStatus == "cancelled" && *req.ResolutionAction == ResolutionActionCommit {
				return ErrCannotCommitCancelled
			}
		}

		// 4. Validate operation_type if supplied
		effectiveOpType := row.OperationType
		if req.OperationType != nil {
			switch *req.OperationType {
			case "purchase", "refund", "transfer_out", "transfer_in", "atm_cash", "fee", "card_check":
				effectiveOpType = *req.OperationType
			default:
				return fmt.Errorf("invalid operation_type: %s", *req.OperationType)
			}
		}

		// 5. Validate category if supplied
		if req.CategoryID != nil {
			var catExists bool
			err = tx.QueryRow(ctx, `
				SELECT EXISTS(
					SELECT 1 FROM public.categories
					WHERE family_id = $1 AND id = $2
				)
			`, familyID, *req.CategoryID).Scan(&catExists)
			if err != nil {
				return fmt.Errorf("failed to check category: %w", err)
			}
			if !catExists {
				return errors.New("selected category does not exist in family")
			}
		}

		// 6. Determine effective resolution action & target ID
		effectiveAction := row.ResolutionAction
		if req.ResolutionAction != nil {
			effectiveAction = *req.ResolutionAction
		}
		targetTxID := req.MatchedExistingTxID
		if targetTxID == nil {
			targetTxID = row.MatchedExistingTxID
		}

		isLifecycleAction := effectiveAction == ResolutionActionApplySettlement || effectiveAction == ResolutionActionReleasePending
		isExplicitLifecycleOverride := isLifecycleAction && (req.MatchedExistingTxID != nil || req.ResolutionAction != nil)

		// 7. Validate settlement or cancellation target and hard financial invariants
		if isLifecycleAction && targetTxID == nil {
			return fmt.Errorf("cannot set resolution action %s: missing matched existing transaction ID", effectiveAction)
		}

		var targetEx *externalIDExistingTx
		if isExplicitLifecycleOverride || req.MatchedExistingTxID != nil {
			lookupID := targetTxID
			if req.MatchedExistingTxID != nil {
				lookupID = req.MatchedExistingTxID
			}
			if lookupID != nil {
				var lookupErr error
				targetEx, lookupErr = lookupExistingTxByID(ctx, tx, familyID, row.AccountID, *lookupID)
				if lookupErr != nil {
					if errors.Is(lookupErr, pgx.ErrNoRows) {
						return fmt.Errorf("target settlement transaction not found or belongs to different account")
					}
					return fmt.Errorf("failed to query target transaction: %w", lookupErr)
				}
				if isLifecycleAction {
					if err := validateHardLifecycleInvariants(row, effectiveOpType, targetEx, effectiveAction, false); err != nil {
						return err
					}
				} else if targetEx.bookingStatus != "pending" {
					return fmt.Errorf("target transaction is in status %s, expected pending", targetEx.bookingStatus)
				}
			}
		}

		// 8. Explicit manual lifecycle override path: delegate atomically to DB-enforced
		//    SECURITY DEFINER public.record_staged_lifecycle_override (never trusting audit_logs).
		if isExplicitLifecycleOverride {
			reason := "explicit_user_staged_row_link"
			if req.OverrideReason != nil {
				trimmed := strings.TrimSpace(*req.OverrideReason)
				if trimmed == "" {
					return errors.New("manual lifecycle override reason cannot be empty")
				}
				reason = trimmed
			}

			postUpdateRow := *row
			postUpdateRow.OperationType = effectiveOpType
			postUpdateRow.RowRevision = row.RowRevision + 1
			expectedStagedDigest := computeStagedRowIdentityDigest(&postUpdateRow)
			expectedTargetDigest := computeExistingTxIdentityDigest(targetEx)

			var overrideID uuid.UUID
			err = tx.QueryRow(ctx, `
				SELECT public.record_staged_lifecycle_override(
					$1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11
				)
			`,
				familyID, userID, batchID, rowID, *targetTxID,
				effectiveAction, req.CategoryID, req.OperationType, reason,
				expectedStagedDigest, expectedTargetDigest,
			).Scan(&overrideID)
			if err != nil {
				var pgErr *pgconn.PgError
				if errors.As(err, &pgErr) && pgErr.Code == "23505" {
					return ErrDuplicateSettlementTarget
				}
				return fmt.Errorf("failed to record manual lifecycle override: %w", err)
			}
			return nil
		}

		// 9. Non-override update path: enforce canonical parent->child lock order and increment
		//    batch revision / revoke prior approval FIRST so trg_record_staged_cancellation_decision
		//    observes the post-mutation batch_revision, approved_batch_revision, and batch_status.
		newBatchRev, err := s.repo.IncrementBatchRevision(ctx, tx, familyID, batchID)
		if err != nil {
			return err
		}

		// 10. Update staged row (clears matched_existing_tx_id when leaving lifecycle actions,
		//     increments row_revision via trigger, and permanently revokes any prior active override)
		err = s.repo.UpdateStagedRow(ctx, tx, familyID, rowID, req.CategoryID, req.OperationType, req.ResolutionAction, req.MatchedExistingTxID)
		if err != nil {
			return err
		}

		// 11. Audit log (always record effective non-null resolution_action and updated revisions)
		effectiveCatID := row.CategoryID
		if req.CategoryID != nil {
			effectiveCatID = req.CategoryID
		}
		effectiveMatchedID := targetTxID
		if req.MatchedExistingTxID == nil && req.ResolutionAction != nil &&
			*req.ResolutionAction != ResolutionActionApplySettlement && *req.ResolutionAction != ResolutionActionReleasePending &&
			(row.ResolutionAction == ResolutionActionApplySettlement || row.ResolutionAction == ResolutionActionReleasePending) {
			effectiveMatchedID = nil
		}
		postRow := *row
		postRow.OperationType = effectiveOpType
		postRow.RowRevision = row.RowRevision + 1

		newAuditValues := map[string]any{
			"category_id":            effectiveCatID,
			"operation_type":         effectiveOpType,
			"resolution_action":      effectiveAction,
			"matched_existing_tx_id": effectiveMatchedID,
			"batch_revision":         newBatchRev,
			"row_revision":           postRow.RowRevision,
			"staged_identity_digest": computeStagedRowIdentityDigest(&postRow),
		}
		if err := recordAuditEvent(ctx, tx, familyID, &userID, "staged_bank_transaction", rowID, "staged_row_updated", map[string]any{
			"category_id":            row.CategoryID,
			"operation_type":         row.OperationType,
			"resolution_action":      row.ResolutionAction,
			"matched_existing_tx_id": row.MatchedExistingTxID,
			"row_revision":           row.RowRevision,
		}, newAuditValues); err != nil {
			return fmt.Errorf("failed to record staged row update audit event: %w", err)
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	return s.GetImportSummary(ctx, familyID, batchID)
}

// ApproveBatch records explicit user approval for a reviewed batch snapshot.
func (s *Service) ApproveBatch(
	ctx context.Context,
	familyID, userID, batchID uuid.UUID,
	req ApproveBatchRequest,
) (*ImportSummary, error) {
	if familyID == uuid.Nil || userID == uuid.Nil || batchID == uuid.Nil {
		return nil, ErrTenantContextMismatch
	}

	err := database.WithFamilyUserTx(ctx, s.pool, familyID, userID, func(tx pgx.Tx) error {
		// 1. Lock batch FOR UPDATE
		var status, reconStatus string
		var revision int
		err := tx.QueryRow(ctx, `
			SELECT status, reconciliation_status, batch_revision
			FROM public.statement_import_batches
			WHERE family_id = $1 AND id = $2
			FOR UPDATE
		`, familyID, batchID).Scan(&status, &reconStatus, &revision)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrBatchNotFound
			}
			return fmt.Errorf("failed to lock batch: %w", err)
		}
		if status == BatchStatusCommitted {
			return ErrBatchAlreadyCommitted
		}
		if status == BatchStatusCancelled {
			return fmt.Errorf("%w: cannot approve a cancelled batch", ErrInvalidBatchState)
		}

		// 2. Reconciliation Discrepancy Gate
		if reconStatus == ReconciliationDiscrepancy {
			hasOverride, err := s.repo.HasReconciliationOverride(ctx, tx, familyID, batchID)
			if err != nil {
				return err
			}
			if !hasOverride {
				return ErrOverrideRequired
			}
		}

		// 3. Staged Rows Verification: No pending resolution, no cancelled commit, no duplicate settlement targets
		stagedRows, err := s.repo.GetStagedTransactionsByBatch(ctx, tx, familyID, batchID)
		if err != nil {
			return err
		}
		claimedTargets := make(map[uuid.UUID]int)
		for _, row := range stagedRows {
			if row.ResolutionAction == ResolutionActionPending {
				return fmt.Errorf("%w: staged row %d is pending review", ErrUnresolvedStagedRows, row.RowIndex)
			}
			if row.BookingStatus == "cancelled" && row.ResolutionAction == ResolutionActionCommit {
				return ErrCannotCommitCancelled
			}
			if row.MatchedExistingTxID != nil && (row.ResolutionAction == ResolutionActionApplySettlement || row.ResolutionAction == ResolutionActionReleasePending) {
				if prevIdx, found := claimedTargets[*row.MatchedExistingTxID]; found {
					return fmt.Errorf("%w: target transaction %s is targeted by rows %d and %d", ErrDuplicateSettlementTarget, row.MatchedExistingTxID.String(), prevIdx, row.RowIndex)
				}
				claimedTargets[*row.MatchedExistingTxID] = row.RowIndex
			}
		}

		// 4. Update status to approved and record approval snapshot revision
		err = s.repo.UpdateBatchStatus(ctx, tx, familyID, batchID, BatchStatusApproved, &userID, &revision)
		if err != nil {
			return err
		}

		// 5. Audit log
		_ = recordAuditEvent(ctx, tx, familyID, &userID, "statement_import_batch", batchID, "statement_batch_approved", nil, map[string]any{
			"approved_batch_revision": revision,
			"notes":                   req.Notes,
		})

		return nil
	})
	if err != nil {
		return nil, err
	}

	return s.GetImportSummary(ctx, familyID, batchID)
}

// CancelBatch transitions a staged or approved batch to cancelled.
func (s *Service) CancelBatch(ctx context.Context, familyID, userID, batchID uuid.UUID) (*ImportSummary, error) {
	if familyID == uuid.Nil || userID == uuid.Nil || batchID == uuid.Nil {
		return nil, ErrTenantContextMismatch
	}

	err := database.WithFamilyUserTx(ctx, s.pool, familyID, userID, func(tx pgx.Tx) error {
		var status string
		err := tx.QueryRow(ctx, `
			SELECT status FROM public.statement_import_batches
			WHERE family_id = $1 AND id = $2
			FOR UPDATE
		`, familyID, batchID).Scan(&status)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrBatchNotFound
			}
			return fmt.Errorf("failed to query batch: %w", err)
		}
		if status == BatchStatusCommitted {
			return ErrBatchAlreadyCommitted
		}

		err = s.repo.UpdateBatchStatus(ctx, tx, familyID, batchID, BatchStatusCancelled, nil, nil)
		if err != nil {
			return err
		}

		_ = recordAuditEvent(ctx, tx, familyID, &userID, "statement_import_batch", batchID, "statement_batch_cancelled", map[string]any{"previous_status": status}, nil)
		return nil
	})
	if err != nil {
		return nil, err
	}

	return s.GetImportSummary(ctx, familyID, batchID)
}

// CreateReconciliationOverride creates an attributable override for closing balance discrepancies.
func (s *Service) CreateReconciliationOverride(
	ctx context.Context,
	familyID, userID, batchID uuid.UUID,
	reason string,
) error {
	if familyID == uuid.Nil || userID == uuid.Nil || batchID == uuid.Nil {
		return ErrTenantContextMismatch
	}
	if strings.TrimSpace(reason) == "" {
		return errors.New("reconciliation override reason cannot be empty")
	}

	var override StatementReconciliationOverride

	err := database.WithFamilyUserTx(ctx, s.pool, familyID, userID, func(tx pgx.Tx) error {
		// Lock parent batch FOR UPDATE first (canonical parent -> child lock order)
		var lockedStatus string
		if err := tx.QueryRow(ctx, `
			SELECT status FROM public.statement_import_batches
			WHERE family_id = $1 AND id = $2
			FOR UPDATE
		`, familyID, batchID).Scan(&lockedStatus); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrBatchNotFound
			}
			return fmt.Errorf("failed to lock batch: %w", err)
		}

		batch, err := s.repo.GetBatchByID(ctx, tx, familyID, batchID)
		if err != nil {
			return err
		}
		if batch.Status == BatchStatusCommitted {
			return fmt.Errorf("%w: batch is already committed", ErrInvalidBatchState)
		}
		if batch.ReconciliationStatus != ReconciliationDiscrepancy {
			return errors.New("cannot create override for statement without closing balance discrepancy")
		}

		opening := int64(0)
		closing := int64(0)
		calculated := int64(0)
		if batch.OpeningBalanceMinor != nil {
			opening = *batch.OpeningBalanceMinor
		}
		if batch.ClosingBalanceMinor != nil {
			closing = *batch.ClosingBalanceMinor
		}
		if batch.CalculatedBalanceMinor != nil {
			calculated = *batch.CalculatedBalanceMinor
		}
		delta := closing - calculated

		override = StatementReconciliationOverride{
			ID:                     uuid.New(),
			FamilyID:               familyID,
			BatchID:                batchID,
			OverriddenByUserID:     userID,
			OpeningBalanceMinor:    opening,
			ClosingBalanceMinor:    closing,
			CalculatedBalanceMinor: calculated,
			DiscrepancyDeltaMinor:  delta,
			Reason:                 strings.TrimSpace(reason),
			CreatedAt:              time.Now().UTC(),
		}

		// Invalidate any approval and increment revision FIRST (parent batch ROW EXCLUSIVE)
		_, err = s.repo.IncrementBatchRevision(ctx, tx, familyID, batchID)
		if err != nil {
			return err
		}

		if err := s.repo.InsertReconciliationOverride(ctx, tx, &override); err != nil {
			return err
		}

		_ = recordAuditEvent(ctx, tx, familyID, &userID, "statement_reconciliation_override", override.ID, "reconciliation_override_created", nil, map[string]any{
			"batch_id": batchID,
			"delta":    delta,
			"reason":   override.Reason,
		})

		return nil
	})
	if err != nil {
		return err
	}

	return nil
}

// ResolveStagedTransaction updates the resolution action for an individual staged row in system/unattributed
// context (leaving audit actor NULL rather than spoofing a user). Uses canonical parent->child lock ordering
// (statement_import_batches before staged_bank_transactions) to prevent AB-BA deadlocks with downgrade archival.
func (s *Service) ResolveStagedTransaction(
	ctx context.Context,
	familyID, stagedID uuid.UUID,
	action string,
) error {
	if familyID == uuid.Nil || stagedID == uuid.Nil {
		return ErrTenantContextMismatch
	}
	if err := validateResolutionAction(action); err != nil {
		return err
	}

	return database.WithFamilyTx(ctx, s.pool, familyID, func(tx pgx.Tx) error {
		return s.resolveStagedTransactionTx(ctx, tx, familyID, stagedID, action)
	})
}

// ResolveStagedTransactionAsUser updates the resolution action for an individual staged row under an
// authenticated family member's user context so audit triggers attribute the mutation to that member.
func (s *Service) ResolveStagedTransactionAsUser(
	ctx context.Context,
	familyID, userID, stagedID uuid.UUID,
	action string,
) error {
	if familyID == uuid.Nil || userID == uuid.Nil || stagedID == uuid.Nil {
		return ErrTenantContextMismatch
	}
	if err := validateResolutionAction(action); err != nil {
		return err
	}

	return database.WithFamilyUserTx(ctx, s.pool, familyID, userID, func(tx pgx.Tx) error {
		return s.resolveStagedTransactionTx(ctx, tx, familyID, stagedID, action)
	})
}

func validateResolutionAction(action string) error {
	switch action {
	case ResolutionActionPending, ResolutionActionCommit, ResolutionActionSkipDuplicate, ResolutionActionSkipCancelled, ResolutionActionApplySettlement, ResolutionActionReleasePending:
		return nil
	default:
		return fmt.Errorf("invalid resolution action: %s", action)
	}
}

func (s *Service) resolveStagedTransactionTx(
	ctx context.Context,
	tx pgx.Tx,
	familyID, stagedID uuid.UUID,
	action string,
) error {
	// 1. Read-only lookup of parent batch ID (ACCESS SHARE does not conflict with archival locks)
	rowMeta, err := s.repo.GetStagedTransactionByID(ctx, tx, familyID, stagedID)
	if err != nil {
		return err
	}

	// 2. Lock parent batch FOR UPDATE first (canonical parent -> child lock order)
	var batchStatus string
	err = tx.QueryRow(ctx, `
		SELECT status FROM public.statement_import_batches
		WHERE family_id = $1 AND id = $2
		FOR UPDATE
	`, familyID, rowMeta.BatchID).Scan(&batchStatus)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrBatchNotFound
		}
		return fmt.Errorf("failed to lock batch: %w", err)
	}
	if batchStatus == BatchStatusCommitted {
		return ErrBatchAlreadyCommitted
	}
	if batchStatus == BatchStatusCancelled {
		return fmt.Errorf("%w: cannot resolve row on cancelled batch", ErrInvalidBatchState)
	}

	// 3. Re-read staged row under batch lock and validate invariants
	row, err := s.repo.GetStagedTransactionByID(ctx, tx, familyID, stagedID)
	if err != nil {
		return err
	}
	if row.BookingStatus == "cancelled" && action == ResolutionActionCommit {
		return ErrCannotCommitCancelled
	}
	if (action == ResolutionActionApplySettlement || action == ResolutionActionReleasePending) && row.MatchedExistingTxID == nil {
		return fmt.Errorf("cannot set resolution action %s: missing matched existing transaction ID", action)
	}
	if row.MatchedExistingTxID != nil && (action == ResolutionActionApplySettlement || action == ResolutionActionReleasePending) {
		var countConflict int
		if err := tx.QueryRow(ctx, `
			SELECT count(*)
			FROM public.staged_bank_transactions
			WHERE family_id = $1 AND batch_id = $2 AND id != $3
			  AND matched_existing_tx_id = $4
			  AND resolution_action IN ('apply_settlement', 'release_pending')
		`, familyID, row.BatchID, stagedID, *row.MatchedExistingTxID).Scan(&countConflict); err != nil {
			return fmt.Errorf("failed to check duplicate settlement target: %w", err)
		}
		if countConflict > 0 {
			return ErrDuplicateSettlementTarget
		}
	}

	// 4. Increment parent batch revision / revoke prior approval FIRST (acquires ROW EXCLUSIVE on
	//    statement_import_batches before staged_bank_transactions, preventing AB-BA deadlocks with
	//    archive_staged_cancellation_decisions_for_downgrade and keeping audit trigger revisions accurate).
	if _, err := s.repo.IncrementBatchRevision(ctx, tx, familyID, row.BatchID); err != nil {
		return err
	}

	// 5. Update staged row resolution
	return s.repo.UpdateStagedResolution(ctx, tx, familyID, stagedID, action)
}

// PromoteBatch atomically promotes approved staged transactions into the double-entry ledger.
func (s *Service) PromoteBatch(
	ctx context.Context,
	familyID, userID, batchID uuid.UUID,
) (*PromotionResult, error) {
	if familyID == uuid.Nil || userID == uuid.Nil || batchID == uuid.Nil {
		return nil, ErrTenantContextMismatch
	}

	var result PromotionResult
	result.BatchID = batchID

	err := database.WithFamilyUserTx(ctx, s.pool, familyID, userID, func(tx pgx.Tx) error {
		// 1. Lock batch row FOR UPDATE
		var status, reconStatus string
		var accountID uuid.UUID
		var closingBalanceMinor *int64
		var periodEndDate *time.Time
		var batchRevision int
		var approvedRevision *int

		err := tx.QueryRow(ctx, `
			SELECT status, reconciliation_status, account_id, closing_balance_minor, period_end_date,
			       batch_revision, approved_batch_revision
			FROM public.statement_import_batches
			WHERE family_id = $1 AND id = $2
			FOR UPDATE
		`, familyID, batchID).Scan(&status, &reconStatus, &accountID, &closingBalanceMinor, &periodEndDate, &batchRevision, &approvedRevision)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrBatchNotFound
			}
			return fmt.Errorf("failed to query batch under lock: %w", err)
		}

		if status == BatchStatusCommitted {
			// Idempotent promotion: batch was already committed by another concurrent or prior request.
			return nil
		}
		if status == BatchStatusStaged {
			return ErrBatchNotApproved
		}
		if status == BatchStatusCancelled {
			return fmt.Errorf("%w: cannot promote cancelled batch", ErrInvalidBatchState)
		}
		if status != BatchStatusApproved {
			return fmt.Errorf("%w: batch is in status %s, expected %s", ErrInvalidBatchState, status, BatchStatusApproved)
		}

		if approvedRevision == nil || *approvedRevision != batchRevision {
			return fmt.Errorf("%w: batch revision %d does not match approved revision %v", ErrRevisionMismatch, batchRevision, approvedRevision)
		}

		// Transition to promoting status
		_, err = tx.Exec(ctx, `
			UPDATE public.statement_import_batches
			SET status = $1, updated_at = NOW()
			WHERE family_id = $2 AND id = $3
		`, BatchStatusPromoting, familyID, batchID)
		if err != nil {
			return fmt.Errorf("failed to update batch status to promoting: %w", err)
		}

		// 2. Reconciliation Discrepancy Gate
		if reconStatus == ReconciliationDiscrepancy {
			hasOverride, err := s.repo.HasReconciliationOverride(ctx, tx, familyID, batchID)
			if err != nil {
				return err
			}
			if !hasOverride {
				return ErrOverrideRequired
			}
		}

		// 3. Lock & Revalidate all staged rows
		stagedRows, err := s.repo.GetStagedTransactionsByBatch(ctx, tx, familyID, batchID)
		if err != nil {
			return err
		}

		claimedTargetsInBatch := make(map[uuid.UUID]int)
		for _, row := range stagedRows {
			if row.ResolutionAction == ResolutionActionPending {
				return fmt.Errorf("%w: staged row %d is pending review", ErrUnresolvedStagedRows, row.RowIndex)
			}
			if row.BookingStatus == "cancelled" && row.ResolutionAction == ResolutionActionCommit {
				return ErrCannotCommitCancelled
			}
			if row.MatchedExistingTxID != nil && (row.ResolutionAction == ResolutionActionApplySettlement || row.ResolutionAction == ResolutionActionReleasePending) {
				if prevIdx, found := claimedTargetsInBatch[*row.MatchedExistingTxID]; found {
					return fmt.Errorf("%w: target transaction %s is targeted by rows %d and %d", ErrDuplicateSettlementTarget, row.MatchedExistingTxID.String(), prevIdx, row.RowIndex)
				}
				claimedTargetsInBatch[*row.MatchedExistingTxID] = row.RowIndex
			}
		}

		// 4. Lock Target Account FOR UPDATE
		var currentBalanceMinor *int64
		var balanceUpdatedAt *time.Time
		err = tx.QueryRow(ctx, `
			SELECT current_balance_minor, balance_updated_at
			FROM public.accounts
			WHERE family_id = $1 AND id = $2
			FOR UPDATE
		`, familyID, accountID).Scan(&currentBalanceMinor, &balanceUpdatedAt)
		if err != nil {
			return fmt.Errorf("failed to lock target account: %w", err)
		}

		// Determine multi-card status under accounts FOR UPDATE lock for promotion-time identity revalidation.
		stagedCardDTOs := make([]StagedRowDTO, len(stagedRows))
		for idx, sr := range stagedRows {
			stagedCardDTOs[idx] = StagedRowDTO{CardMask: sr.CardMask}
		}
		multiCardAccount, err := accountHasMultipleCards(ctx, tx, familyID, accountID, stagedCardDTOs)
		if err != nil {
			return fmt.Errorf("failed to evaluate account multi-card status during promotion: %w", err)
		}

		// 5. Promote Staged Rows
		// Under the account FOR UPDATE lock and BEFORE inserting any row from this batch,
		// eagerly snapshot pre-existing fingerprint matches for every distinct fingerprint
		// in the batch. Pre-mark any existing transactions already accounted for at staging
		// (matched_existing_tx_id) so explicit user overrides cannot inflate baselines or cause
		// subsequent approved new/commit rows to be silently dropped.
		preExistingFpMatches := make(map[string][]fingerprintMatchRow)
		claimedPreExistingIDs := make(map[uuid.UUID]bool)
		for _, row := range stagedRows {
			if row.BookingStatus == "cancelled" {
				continue
			}
			if row.MatchedExistingTxID != nil {
				claimedPreExistingIDs[*row.MatchedExistingTxID] = true
			}
			if _, loaded := preExistingFpMatches[row.ImportFingerprint]; loaded {
				continue
			}
			var legacyPendingFp string
			if row.BookingStatus == "posted" {
				legacyPendingFp = ComputeImportFingerprint(
					accountID,
					"pending",
					nil,
					row.TransactionTime,
					row.AccountAmountMinor,
					row.AccountCurrency,
					row.RawDescription,
				)
			}
			candidateFps := domain.ComputeCrossSourceCandidateFingerprints(
				accountID,
				row.BookingStatus,
				row.SettledTime,
				row.TransactionTime,
				row.AccountAmountMinor,
				row.AccountCurrency,
				row.RawDescription,
			)
			hasExactFP := false
			for _, cfp := range candidateFps {
				if cfp == row.ImportFingerprint {
					hasExactFP = true
					break
				}
			}
			if !hasExactFP {
				candidateFps = append([]string{row.ImportFingerprint}, candidateFps...)
			}
			existingMatches, err := queryFingerprintMatches(
				ctx, tx, familyID, accountID, candidateFps, row.BookingStatus, legacyPendingFp, row.AccountAmountMinor,
			)
			if err != nil {
				return fmt.Errorf("failed to snapshot pre-existing fingerprint multiplicity for row %d: %w", row.RowIndex, err)
			}
			preExistingFpMatches[row.ImportFingerprint] = existingMatches
		}

		markConcurrentlySkipped := func(row StagedBankTransaction, matchedTxID uuid.UUID, reason string) error {
			_, err := tx.Exec(ctx, `
				UPDATE public.staged_bank_transactions
				SET duplicate_status = $1,
				    resolution_action = $2,
				    matched_existing_tx_id = $3
				WHERE family_id = $4 AND id = $5
			`, DuplicateStatusConfirmed, ResolutionActionSkipDuplicate, matchedTxID, familyID, row.ID)
			if err != nil {
				return fmt.Errorf("failed to update concurrently skipped staged row %d: %w", row.RowIndex, err)
			}
			if err := recordAuditEvent(ctx, tx, familyID, &userID, "staged_bank_transaction", row.ID, "staged_row_concurrent_duplicate_skipped", map[string]any{
				"duplicate_status":       row.DuplicateStatus,
				"resolution_action":      row.ResolutionAction,
				"matched_existing_tx_id": row.MatchedExistingTxID,
			}, map[string]any{
				"batch_id":               batchID,
				"row_index":              row.RowIndex,
				"reason":                 reason,
				"duplicate_status":       DuplicateStatusConfirmed,
				"resolution_action":      ResolutionActionSkipDuplicate,
				"matched_existing_tx_id": matchedTxID,
			}); err != nil {
				return fmt.Errorf("failed to record audit log for concurrently skipped staged row %d: %w", row.RowIndex, err)
			}
			result.TransactionsSkipped++
			return nil
		}

		for rowIdx, row := range stagedRows {
			// Skip duplicate and skip cancelled rows
			if row.ResolutionAction == ResolutionActionSkipDuplicate || row.ResolutionAction == ResolutionActionSkipCancelled {
				result.TransactionsSkipped++
				continue
			}

			// Strict safeguard: cancelled operations cannot be committed to bank_transactions
			if row.BookingStatus == "cancelled" && row.ResolutionAction != ResolutionActionReleasePending {
				result.TransactionsSkipped++
				continue
			}

			switch row.ResolutionAction {
			case ResolutionActionCommit:
				// Revalidate deduplication against the pre-loop snapshot under account FOR UPDATE lock
				// for auto-staged 'new' rows (explicit user overrides of duplicate/potential rows to 'commit' are honored).
				if row.DuplicateStatus == DuplicateStatusNew {
					if row.SourceExternalID != nil && strings.TrimSpace(*row.SourceExternalID) != "" {
						extID := strings.TrimSpace(*row.SourceExternalID)
						ex, err := lookupExternalIDExistingTx(ctx, tx, familyID, accountID, extID, row.ImportFingerprint, row.BookingStatus)
						if err == nil {
							safeToSkip := false
							switch row.BookingStatus {
							case "posted":
								legacyPendingFp := ComputeImportFingerprint(
									accountID, "pending", nil, row.TransactionTime,
									row.AccountAmountMinor, row.AccountCurrency, row.RawDescription,
								)
								// Only auto-skip an incoming posted row when existing external_id is already posted
								// with exact financial identity, compatible card/merchant identity, AND verified
								// content identity (canonical fingerprint, posted alias, or legacy fallback).
								safeToSkip = ex.isVerifiedPostedDuplicate(
									row.AccountAmountMinor, row.AccountCurrency,
									row.AmountMinor, row.Currency,
									row.ImportFingerprint, legacyPendingFp,
									row.MerchantName, row.RawDescription,
									row.CardMask, multiCardAccount,
								)
							case "pending":
								// An incoming pending hold can be safely skipped only when:
								//   - existing is posted and verified as originating from this pending hold fingerprint, OR
								//   - existing is pending with identical financial/card/merchant/fingerprint identity.
								// Any conflict (including existing cancelled or divergent pending details) fails closed.
								if ex.bookingStatus == "posted" {
									safeToSkip = ex.isVerifiedPendingReimportOfPosted(
										row.AccountAmountMinor, row.AccountCurrency,
										row.AmountMinor, row.Currency,
										row.ImportFingerprint,
										row.MerchantName, row.RawDescription,
										row.CardMask, multiCardAccount,
									)
								} else if ex.bookingStatus == "pending" {
									safeToSkip = ex.isVerifiedPendingDuplicate(
										row.AccountAmountMinor, row.AccountCurrency,
										row.AmountMinor, row.Currency,
										row.ImportFingerprint,
										row.MerchantName, row.RawDescription,
										row.CardMask, multiCardAccount,
									)
								}
							}
							if !safeToSkip {
								return fmt.Errorf("%w: concurrent external_id financial/content conflict for row %d (existing status=%s amount=%d %s/%d %s vs incoming status=%s amount=%d %s/%d %s); re-review required",
									ErrUnresolvedStagedRows, row.RowIndex,
									ex.bookingStatus, ex.accountAmountMinor, ex.accountCurrency, ex.amountMinor, ex.currency,
									row.BookingStatus, row.AccountAmountMinor, row.AccountCurrency, row.AmountMinor, row.Currency)
							}
							claimedPreExistingIDs[ex.id] = true
							if err := markConcurrentlySkipped(row, ex.id, "concurrent_external_id_match"); err != nil {
								return err
							}
							continue
						} else if !errors.Is(err, pgx.ErrNoRows) {
							return fmt.Errorf("failed to revalidate external_id for row %d: %w", row.RowIndex, err)
						}
					}

					// Exclude already-claimed pre-existing transactions, conflicting external_ids, >2s clearing
					// collisions, and canonically contradictory merchants colliding on generic prefix aliases.
					eligiblePreMatches := filterValidFingerprintMatches(
						preExistingFpMatches[row.ImportFingerprint],
						row.BookingStatus,
						row.TransactionTime,
						row.MerchantName,
						row.RawDescription,
						row.SourceExternalID,
						claimedPreExistingIDs,
					)
					if len(eligiblePreMatches) > 0 {
						canonRowDesc := CanonicalizeDescription(row.RawDescription)
						normRowMerch := CleanMerchantName(row.MerchantName)
						remainingNewForFp := 0
						for j := rowIdx; j < len(stagedRows); j++ {
							rj := stagedRows[j]
							if rj.BookingStatus != "cancelled" &&
								rj.ResolutionAction == ResolutionActionCommit &&
								rj.DuplicateStatus == DuplicateStatusNew &&
								rj.ImportFingerprint == row.ImportFingerprint &&
								CanonicalizeDescription(rj.RawDescription) == canonRowDesc &&
								CleanMerchantName(rj.MerchantName) == normRowMerch &&
								domain.AbsDuration(rj.TransactionTime, row.TransactionTime) <= 2*time.Second &&
								!externalIDsConflict(rj.SourceExternalID, row.SourceExternalID) {
								remainingNewForFp++
							}
						}
						unambiguous := (len(eligiblePreMatches) == 1 && !eligiblePreMatches[0].matchedManualAlias && !eligiblePreMatches[0].matchedAmbiguous) ||
							(len(eligiblePreMatches) > 1 && isHomogeneousMultiplicity(eligiblePreMatches) && remainingNewForFp >= len(eligiblePreMatches))
						if !unambiguous {
							return fmt.Errorf("%w: concurrent ambiguous fingerprint match detected for row %d during promotion; re-review required", ErrUnresolvedStagedRows, row.RowIndex)
						}
						matchedID := eligiblePreMatches[0].id
						claimedPreExistingIDs[matchedID] = true
						if err := markConcurrentlySkipped(row, matchedID, "concurrent_fingerprint_match"); err != nil {
							return err
						}
						continue
					}
				}

				newTxID := uuid.New()
				var postedTime *time.Time
				if row.BookingStatus == "posted" {
					if row.SettledTime != nil && !row.SettledTime.IsZero() {
						postedTime = row.SettledTime
					} else {
						tTime := row.TransactionTime
						postedTime = &tTime
					}
				}

				// Allocate fingerprint sequence to support multiple identical transactions without collision
				var dbMaxSeq int
				err = tx.QueryRow(ctx, `
					SELECT COALESCE(MAX(fingerprint_sequence), 0)
					FROM public.bank_transactions
					WHERE family_id = $1 AND account_id = $2 AND fingerprint_hash = $3
				`, familyID, accountID, row.ImportFingerprint).Scan(&dbMaxSeq)
				if err != nil {
					return fmt.Errorf("failed to query fingerprint sequence for row %d: %w", row.RowIndex, err)
				}
				txSeq := dbMaxSeq + 1

				// Resolve unique card_id on the target account when card_mask unambiguously identifies one card
				resolvedCardID, err := resolveUniqueCardIDForMask(ctx, tx, familyID, accountID, row.CardMask)
				if err != nil {
					return fmt.Errorf("failed to resolve card for row %d: %w", row.RowIndex, err)
				}

				// Insert bank_transactions (preserving immutable card_mask evidence alongside optional card_id)
				_, err = tx.Exec(ctx, `
					INSERT INTO public.bank_transactions (
						id, family_id, account_id, card_id, external_id, fingerprint_hash, fingerprint_sequence,
						amount_minor, currency, account_amount_minor, account_currency,
						booking_status, operation_type, transaction_time, posted_time,
						merchant_name, raw_description, mcc, bank_category, card_mask
					) VALUES (
						$1, $2, $3, $4, $5, $6, $7,
						$8, $9, $10, $11,
						$12, $13, $14, $15,
						$16, $17, $18, $19, $20
					)
				`,
					newTxID, familyID, accountID, resolvedCardID, row.SourceExternalID, row.ImportFingerprint, txSeq,
					row.AmountMinor, row.Currency, row.AccountAmountMinor, row.AccountCurrency,
					row.BookingStatus, row.OperationType, row.TransactionTime, postedTime,
					row.MerchantName, row.RawDescription, row.MCC, row.BankCategory, row.CardMask,
				)
				if err != nil {
					return fmt.Errorf("failed to commit bank_transaction for row %d: %w", row.RowIndex, err)
				}

				// Register initial fingerprint in alias table
				aliasType := "initial_posted"
				if row.BookingStatus == "pending" {
					aliasType = "initial_pending"
				}
				_, err = tx.Exec(ctx, `
					INSERT INTO public.bank_transaction_fingerprint_aliases (
						family_id, account_id, bank_transaction_id, fingerprint_hash, alias_type
					) VALUES (
						$1, $2, $3, $4, $5
					) ON CONFLICT (family_id, account_id, fingerprint_hash, bank_transaction_id) DO NOTHING
				`, familyID, accountID, newTxID, row.ImportFingerprint, aliasType)
				if err != nil {
					return fmt.Errorf("failed to register fingerprint alias for row %d: %w", row.RowIndex, err)
				}

				// Insert default unsplit accounting_entries using shared domain classification rules
				classification := domain.ClassifyBankEntryAccounting(row.BookingStatus, row.OperationType, row.AccountAmountMinor)

				_, err = tx.Exec(ctx, `
					INSERT INTO public.accounting_entries (
						id, family_id, bank_transaction_id, account_id, category_id,
						amount_minor, currency, classification,
						payer_user_id, beneficiary_type, entry_time,
						is_split, is_manual
					) VALUES (
						$1, $2, $3, $4, $5,
						$6, $7, $8,
						$9, 'household', $10,
						FALSE, FALSE
					)
				`,
					uuid.New(), familyID, newTxID, accountID, row.CategoryID,
					row.AccountAmountMinor, row.AccountCurrency, classification,
					userID, row.TransactionTime,
				)
				if err != nil {
					return fmt.Errorf("failed to insert accounting_entry for row %d: %w", row.RowIndex, err)
				}
				result.TransactionsCommitted++

			case ResolutionActionApplySettlement:
				if row.MatchedExistingTxID == nil {
					return fmt.Errorf("%w: cannot apply settlement for row %d: missing matched existing transaction ID", ErrUnresolvedStagedRows, row.RowIndex)
				}

				// Independent promotion-time identity & lifecycle revalidation under accounts FOR UPDATE.
				// Staging-time decisions alone are never sufficient evidence for promotion.
				targetEx, err := lookupExistingTxByID(ctx, tx, familyID, accountID, *row.MatchedExistingTxID)
				if err != nil {
					if errors.Is(err, pgx.ErrNoRows) {
						return fmt.Errorf("%w: target pending transaction %s not found for row %d", ErrUnresolvedStagedRows, *row.MatchedExistingTxID, row.RowIndex)
					}
					return fmt.Errorf("failed to revalidate settlement target for row %d: %w", row.RowIndex, err)
				}
				if err := validateHardLifecycleInvariants(&row, row.OperationType, targetEx, ResolutionActionApplySettlement, false); err != nil {
					return fmt.Errorf("%w: promotion-time settlement invariant conflict for row %d against target %s (%v)", ErrUnresolvedStagedRows, row.RowIndex, targetEx.id, err)
				}
				manualOverride, err := consumeDBStagedLifecycleOverride(ctx, tx, familyID, accountID, batchID, &row, targetEx, ResolutionActionApplySettlement)
				if err != nil {
					return fmt.Errorf("failed to verify manual settlement override for row %d: %w", row.RowIndex, err)
				}
				if !manualOverride {
					strictOneSidedCard := (row.SourceExternalID != nil && strings.TrimSpace(*row.SourceExternalID) != "") || multiCardAccount
					if ok, reason := evaluatePendingToPostedIdentity(targetEx, &row, strictOneSidedCard); !ok {
						return fmt.Errorf("%w: promotion-time settlement identity revalidation failed for row %d (%s)", ErrUnresolvedStagedRows, row.RowIndex, reason)
					}
				}

				settledTime := row.TransactionTime
				if row.SettledTime != nil && !row.SettledTime.IsZero() {
					settledTime = *row.SettledTime
				}

				// Compute posted fingerprint for settled transaction
				postedFp := ComputeImportFingerprint(
					accountID,
					"posted",
					&settledTime,
					row.TransactionTime,
					row.AccountAmountMinor,
					row.AccountCurrency,
					row.RawDescription,
				)

				// Execute atomic transition via SECURITY DEFINER routine passing posted fingerprint alias
				_, err = tx.Exec(ctx, `
					SELECT public.settle_pending_bank_transaction($1, $2, $3, $4, $5, $6, $7)
				`, familyID, accountID, *row.MatchedExistingTxID, settledTime, row.AccountAmountMinor, row.SourceExternalID, postedFp)
				if err != nil {
					return fmt.Errorf("failed to settle pending transaction for row %d: %w", row.RowIndex, err)
				}
				result.TransactionsSettled++

			case ResolutionActionReleasePending:
				if row.MatchedExistingTxID == nil {
					return fmt.Errorf("%w: cannot release pending hold for row %d: missing matched existing transaction ID", ErrUnresolvedStagedRows, row.RowIndex)
				}

				// Independent promotion-time cancellation identity & lifecycle revalidation under accounts FOR UPDATE.
				targetEx, err := lookupExistingTxByID(ctx, tx, familyID, accountID, *row.MatchedExistingTxID)
				if err != nil {
					if errors.Is(err, pgx.ErrNoRows) {
						return fmt.Errorf("%w: target pending hold %s not found for row %d", ErrUnresolvedStagedRows, *row.MatchedExistingTxID, row.RowIndex)
					}
					return fmt.Errorf("failed to revalidate cancellation target for row %d: %w", row.RowIndex, err)
				}
				if err := validateHardLifecycleInvariants(&row, row.OperationType, targetEx, ResolutionActionReleasePending, true); err != nil {
					return fmt.Errorf("%w: promotion-time cancellation invariant conflict for row %d against target %s (%v)", ErrUnresolvedStagedRows, row.RowIndex, targetEx.id, err)
				}
				manualOverride, err := consumeDBStagedLifecycleOverride(ctx, tx, familyID, accountID, batchID, &row, targetEx, ResolutionActionReleasePending)
				if err != nil {
					return fmt.Errorf("failed to verify manual cancellation override for row %d: %w", row.RowIndex, err)
				}
				if !manualOverride {
					strictOneSidedCard := (row.SourceExternalID != nil && strings.TrimSpace(*row.SourceExternalID) != "") || multiCardAccount
					if ok, reason := evaluatePendingToCancelledIdentity(targetEx, &row, true, strictOneSidedCard); !ok {
						return fmt.Errorf("%w: promotion-time cancellation identity revalidation failed for row %d (%s)", ErrUnresolvedStagedRows, row.RowIndex, reason)
					}
				}

				// Execute atomic account-locked cancellation via SECURITY DEFINER routine.
				// Returns TRUE iff THIS invocation transitioned pending -> cancelled; returns FALSE
				// iff the hold was already cancelled by another transaction (zero TOCTOU window).
				// Fails closed with an error if the hold is already posted, missing, or mismatched.
				var cancelledByUs bool
				err = tx.QueryRow(ctx, `
					SELECT public.cancel_pending_bank_transaction_atomic($1, $2, $3)
				`, familyID, accountID, *row.MatchedExistingTxID).Scan(&cancelledByUs)
				if err != nil {
					return fmt.Errorf("failed to cancel pending transaction for row %d: %w", row.RowIndex, err)
				}
				if !cancelledByUs {
					if _, err := tx.Exec(ctx, `
						UPDATE public.staged_bank_transactions
						SET duplicate_status = $1,
						    resolution_action = $2
						WHERE family_id = $3 AND id = $4
					`, DuplicateStatusConfirmed, ResolutionActionSkipCancelled, familyID, row.ID); err != nil {
						return fmt.Errorf("failed to reconcile concurrently cancelled staged row %d: %w", row.RowIndex, err)
					}
					if err := recordAuditEvent(ctx, tx, familyID, &userID, "staged_bank_transaction", row.ID, "staged_row_concurrent_cancellation_skipped", map[string]any{
						"duplicate_status":       row.DuplicateStatus,
						"resolution_action":      row.ResolutionAction,
						"matched_existing_tx_id": row.MatchedExistingTxID,
					}, map[string]any{
						"batch_id":               batchID,
						"row_index":              row.RowIndex,
						"reason":                 "target_hold_already_cancelled",
						"duplicate_status":       DuplicateStatusConfirmed,
						"resolution_action":      ResolutionActionSkipCancelled,
						"matched_existing_tx_id": *row.MatchedExistingTxID,
					}); err != nil {
						return fmt.Errorf("failed to record audit log for concurrently cancelled staged row %d: %w", row.RowIndex, err)
					}
					result.TransactionsSkipped++
					continue
				}
				result.TransactionsCancelled++

			case ResolutionActionSkipDuplicate, ResolutionActionSkipCancelled:
				result.TransactionsSkipped++
			}
		}

		// 6. Monotonic Account Balance Snapshot Update
		if reconStatus == ReconciliationReconciled && closingBalanceMinor != nil && periodEndDate != nil {
			if balanceUpdatedAt == nil || periodEndDate.After(*balanceUpdatedAt) {
				_, err := tx.Exec(ctx, `
					UPDATE public.accounts
					SET current_balance_minor = $1,
					    balance_updated_at = $2,
					    balance_source = 'statement_file',
					    updated_at = NOW()
					WHERE family_id = $3 AND id = $4
				`, *closingBalanceMinor, *periodEndDate, familyID, accountID)
				if err != nil {
					return fmt.Errorf("failed to update account balance snapshot: %w", err)
				}
				result.BalanceSnapshotUpdated = true
				result.NewAccountBalanceMinor = closingBalanceMinor
				result.BalanceUpdatedAt = periodEndDate
			}
		}

		// 7. Update Batch Status to Committed
		now := time.Now().UTC()
		_, err = tx.Exec(ctx, `
			UPDATE public.statement_import_batches
			SET status = $1,
			    approved_by_user_id = COALESCE(approved_by_user_id, $2),
			    approved_at = COALESCE(approved_at, $3),
			    updated_at = $3
			WHERE family_id = $4 AND id = $5
		`, BatchStatusCommitted, userID, now, familyID, batchID)
		if err != nil {
			return fmt.Errorf("failed to finalize batch status: %w", err)
		}

		_ = recordAuditEvent(ctx, tx, familyID, &userID, "statement_import_batch", batchID, "statement_batch_promoted", nil, map[string]any{
			"committed": result.TransactionsCommitted,
			"settled":   result.TransactionsSettled,
			"cancelled": result.TransactionsCancelled,
			"skipped":   result.TransactionsSkipped,
		})

		return nil
	})
	if err != nil {
		return nil, err
	}

	return &result, nil
}

// ListImportHistory retrieves a paginated history of imported statement batches for the authenticated family.
func (s *Service) ListImportHistory(
	ctx context.Context,
	familyID uuid.UUID,
	accountID *uuid.UUID,
	status *string,
	page, limit int,
) (*ImportHistoryResponse, error) {
	if familyID == uuid.Nil {
		return nil, ErrTenantContextMismatch
	}
	if page < 1 {
		page = 1
	}
	if limit < 1 || limit > 100 {
		limit = 20
	}
	offset := (page - 1) * limit

	var resp ImportHistoryResponse
	resp.Page = page
	resp.Limit = limit

	err := database.WithFamilyTx(ctx, s.pool, familyID, func(tx pgx.Tx) error {
		total, err := s.repo.CountBatches(ctx, tx, familyID, accountID, status)
		if err != nil {
			return err
		}
		resp.Total = total

		batches, err := s.repo.ListBatches(ctx, tx, familyID, accountID, status, limit, offset)
		if err != nil {
			return err
		}

		items := make([]ImportSummary, 0, len(batches))
		for _, b := range batches {
			doc, _ := s.repo.GetDocumentByID(ctx, tx, familyID, b.DocumentID)
			filename := ""
			if doc != nil {
				filename = doc.OriginalFilename
			}
			items = append(items, ImportSummary{
				ImportID:               b.ID,
				AccountID:              b.AccountID,
				Status:                 b.Status,
				BatchRevision:          b.BatchRevision,
				ApprovedBatchRevision:  b.ApprovedBatchRevision,
				SourceFormat:           b.SourceFormat,
				ParserVersion:          b.ParserVersion,
				OriginalFilename:       filename,
				TotalRows:              b.TotalRows,
				DuplicateRows:          b.DuplicateCount,
				DiscrepancyCount:       b.DiscrepancyCount,
				ReconciliationStatus:   b.ReconciliationStatus,
				OpeningBalanceMinor:    b.OpeningBalanceMinor,
				ClosingBalanceMinor:    b.ClosingBalanceMinor,
				CalculatedBalanceMinor: b.CalculatedBalanceMinor,
				PeriodStartDate:        b.PeriodStartDate,
				PeriodEndDate:          b.PeriodEndDate,
				ApprovedByUserID:       b.ApprovedByUserID,
				ApprovedAt:             b.ApprovedAt,
				ErrorCode:              b.ErrorCode,
				ErrorMessage:           b.ErrorMessage,
				CreatedAt:              b.CreatedAt,
				UpdatedAt:              b.UpdatedAt,
			})
		}
		resp.Items = items
		return nil
	})
	if err != nil {
		return nil, err
	}

	return &resp, nil
}

// resolveUniqueCardIDForMask returns the matching card ID when card_mask's normalized
// last-4 digits match exactly one card belonging to (familyID, accountID).
// Zero matches, multiple ambiguous matches, or invalid/empty masks fail open with nil
// so statement import still succeeds and preserves raw card_mask evidence.
func resolveUniqueCardIDForMask(ctx context.Context, tx pgx.Tx, familyID, accountID uuid.UUID, cardMask *string) (*uuid.UUID, error) {
	if cardMask == nil {
		return nil, nil
	}
	targetLast4, ok := domain.NormalizeCardLast4(*cardMask)
	if !ok {
		return nil, nil
	}

	rows, err := tx.Query(ctx, `
		SELECT id, masked_pan
		FROM public.cards
		WHERE family_id = $1 AND account_id = $2
	`, familyID, accountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var matchedID uuid.UUID
	var matchCount int
	for rows.Next() {
		var id uuid.UUID
		var mask string
		if err := rows.Scan(&id, &mask); err != nil {
			return nil, err
		}
		candLast4, valid := domain.NormalizeCardLast4(mask)
		if !valid || candLast4 != targetLast4 {
			continue
		}
		matchedID = id
		matchCount++
		if matchCount > 1 {
			return nil, nil
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if matchCount != 1 {
		return nil, nil
	}
	return &matchedID, nil
}
