package transaction

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/khaliullov/family-finance/internal/connector"
	"github.com/khaliullov/family-finance/internal/domain"
)

// PreserveRawPayload atomically stores sanitized bank response payloads in raw_bank_payloads.
// Deduplicates identical payloads within the same family tenant and bank connection by payload_hash
// using PostgreSQL-level atomic INSERT ... ON CONFLICT DO NOTHING with NULLS NOT DISTINCT uniqueness.
// Stores both queryable JSONB and verbatim BYTEA for byte-for-byte non-repudiation.
func PreserveRawPayload(
	ctx context.Context,
	tx pgx.Tx,
	familyID uuid.UUID,
	connectionID *uuid.UUID,
	source string,
	rawBytes []byte,
) (uuid.UUID, error) {
	if len(rawBytes) == 0 {
		return uuid.Nil, fmt.Errorf("cannot preserve empty raw payload")
	}

	// Enforce sanitization boundary: redact credentials, tokens, cookies, auth headers, and full PANs
	sanitizedBytes, err := SanitizeRawPayload(rawBytes)
	if err != nil {
		return uuid.Nil, fmt.Errorf("sanitization boundary violation: %w", err)
	}

	payloadHash := ComputePayloadHash(sanitizedBytes)

	// Atomically insert using ON CONFLICT DO NOTHING against unique index
	// uq_raw_bank_payloads_conn_hash (NULLS NOT DISTINCT).
	// Under high concurrency, if another transaction inserted the row, ON CONFLICT DO NOTHING
	// serializes on the index lock until the other transaction commits, returning 0 rows.
	// We then select the committed canonical ID.
	for attempt := 0; attempt < 3; attempt++ {
		newID := uuid.New()
		var insertedID uuid.UUID
		err := tx.QueryRow(ctx, `
			INSERT INTO public.raw_bank_payloads (
				id, family_id, bank_connection_id, source, payload_hash, raw_json, raw_payload_bytes
			) VALUES ($1, $2, $3, $4, $5, $6, $7)
			ON CONFLICT (family_id, bank_connection_id, payload_hash) DO NOTHING
			RETURNING id
		`, newID, familyID, connectionID, source, payloadHash, sanitizedBytes, sanitizedBytes).Scan(&insertedID)
		if err == nil {
			return insertedID, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return uuid.Nil, fmt.Errorf("failed to atomically insert raw bank payload: %w", err)
		}

		var existingID uuid.UUID
		err = tx.QueryRow(ctx, `
			SELECT id FROM public.raw_bank_payloads
			WHERE family_id = $1 AND bank_connection_id IS NOT DISTINCT FROM $2 AND payload_hash = $3
			LIMIT 1
		`, familyID, connectionID, payloadHash).Scan(&existingID)
		if err == nil {
			return existingID, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return uuid.Nil, fmt.Errorf("failed to query existing canonical raw bank payload: %w", err)
		}
	}

	return uuid.Nil, fmt.Errorf("exhausted attempts to atomically preserve raw bank payload")
}

// IngestBatch processes and persists a batch of normalized canonical bank transactions.
// Executes multi-priority deduplication (ExternalID -> ExternalAuthID -> Synthetic Fingerprint),
// lifecycle transitions, and provisions the default unsplit accounting entry in the same transaction.
//
// Global lock-order invariant:
//
//	Before acquiring any bank_transactions row lock or executing inserts/updates that take implicit
//	FK KEY SHARE locks on public.accounts, IngestBatch resolves all distinct target account IDs,
//	sorts them deterministically by UUID, and locks every target account row FOR UPDATE in ascending
//	id order under tenant RLS. This enforces the canonical hierarchy:
//	  statement_import_batches -> accounts -> bank_transactions -> accounting_entries
//	eliminating cross-package AB-BA deadlocks with statement.Service.PromoteBatch and Migration 000023.
func IngestBatch(
	ctx context.Context,
	tx pgx.Tx,
	familyID uuid.UUID,
	connectionID *uuid.UUID,
	rawPayloadID *uuid.UUID,
	transactions []connector.CanonicalBankTransaction,
	accountMap map[string]uuid.UUID,
	cardMap map[string]uuid.UUID,
	ownerUserID uuid.UUID,
) (*SyncStats, error) {
	stats := &SyncStats{}
	if len(transactions) == 0 {
		return stats, nil
	}

	// 0. Enforce global account-first lock order BEFORE any bank_transactions lock or mutation.
	//    Validate every target account exists in accountMap, deduplicate, sort by UUID bytes
	//    (matching PostgreSQL ORDER BY id ASC), and lock all target accounts atomically FOR UPDATE
	//    under family_id + RLS ownership checks.
	distinctAccountSet := make(map[uuid.UUID]struct{}, len(accountMap))
	distinctAccountIDs := make([]uuid.UUID, 0, len(accountMap))
	for _, dto := range transactions {
		accountID, ok := accountMap[dto.AccountExternalID]
		if !ok || accountID == uuid.Nil {
			return nil, fmt.Errorf("%w: account external id %q", ErrAccountNotFound, dto.AccountExternalID)
		}
		if _, seen := distinctAccountSet[accountID]; !seen {
			distinctAccountSet[accountID] = struct{}{}
			distinctAccountIDs = append(distinctAccountIDs, accountID)
		}
	}
	sort.Slice(distinctAccountIDs, func(i, j int) bool {
		return bytes.Compare(distinctAccountIDs[i][:], distinctAccountIDs[j][:]) < 0
	})
	accountIDStrings := make([]string, len(distinctAccountIDs))
	for i, id := range distinctAccountIDs {
		accountIDStrings[i] = id.String()
	}

	lockRows, err := tx.Query(ctx, `
		SELECT id
		FROM public.accounts
		WHERE family_id = $1 AND id = ANY($2::uuid[])
		ORDER BY id ASC
		FOR UPDATE
	`, familyID, accountIDStrings)
	if err != nil {
		return nil, fmt.Errorf("failed to acquire account-first locks: %w", err)
	}
	lockedCount := 0
	for lockRows.Next() {
		var lockedID uuid.UUID
		if err := lockRows.Scan(&lockedID); err != nil {
			lockRows.Close()
			return nil, fmt.Errorf("failed to scan locked account id: %w", err)
		}
		if _, expected := distinctAccountSet[lockedID]; !expected {
			lockRows.Close()
			return nil, fmt.Errorf("%w: unexpected account %s returned under lock", ErrAccountNotFound, lockedID)
		}
		lockedCount++
	}
	if err := lockRows.Err(); err != nil {
		lockRows.Close()
		return nil, fmt.Errorf("error iterating locked accounts: %w", err)
	}
	lockRows.Close()
	if lockedCount != len(distinctAccountIDs) {
		return nil, fmt.Errorf("%w: locked %d of %d target accounts for family %s", ErrAccountNotFound, lockedCount, len(distinctAccountIDs), familyID)
	}

	batchFingerprintCount := make(map[string]int)
	claimedExistingIDs := make(map[uuid.UUID]bool)

	for txIdx, dto := range transactions {
		// 1. Resolve Account instrument
		accountID, ok := accountMap[dto.AccountExternalID]
		if !ok {
			return nil, fmt.Errorf("%w: account external id %q", ErrAccountNotFound, dto.AccountExternalID)
		}

		// 2. Resolve Card instrument if referenced
		var cardID *uuid.UUID
		if dto.CardExternalID != nil && strings.TrimSpace(*dto.CardExternalID) != "" {
			if cid, exists := cardMap[*dto.CardExternalID]; exists {
				cardID = &cid
			}
		}

		// 3. Normalize amounts, currency, and signed accounting convention
		opType := strings.TrimSpace(dto.OperationType)
		if opType == "" {
			opType = "purchase"
		}

		accountCurrency := strings.ToUpper(strings.TrimSpace(dto.AccountAmount.Currency))
		if accountCurrency == "" {
			accountCurrency = strings.ToUpper(strings.TrimSpace(dto.Amount.Currency))
		}
		nominalCurrency := strings.ToUpper(strings.TrimSpace(dto.Amount.Currency))
		if nominalCurrency == "" {
			nominalCurrency = accountCurrency
		}

		nominalMinor, err := NormalizeSignedAmount(opType, dto.Amount.MinorUnits)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid nominal amount: %w", ErrInvalidTransactionData, err)
		}
		accountMinor, err := NormalizeSignedAmount(opType, dto.AccountAmount.MinorUnits)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid account amount: %w", ErrInvalidTransactionData, err)
		}

		if dto.TransactionTime.IsZero() {
			return nil, fmt.Errorf("%w: zero transaction time", ErrInvalidTransactionData)
		}

		bookingStatus := domain.BookingStatus(strings.ToLower(strings.TrimSpace(dto.BookingStatus)))
		if !bookingStatus.IsValid() {
			bookingStatus = domain.StatusPosted
		}

		var extIDPtr *string
		if strings.TrimSpace(dto.ExternalID) != "" {
			trimmed := strings.TrimSpace(dto.ExternalID)
			extIDPtr = &trimmed
		}

		var extAuthIDPtr *string
		if dto.ExternalAuthID != nil && strings.TrimSpace(*dto.ExternalAuthID) != "" {
			trimmed := strings.TrimSpace(*dto.ExternalAuthID)
			extAuthIDPtr = &trimmed
		}

		rawDesc := strings.TrimSpace(dto.RawDescription)
		if rawDesc == "" {
			rawDesc = "UNSPECIFIED"
		}
		var incomingMerchantPtr *string
		if m := strings.TrimSpace(dto.MerchantName); m != "" {
			incomingMerchantPtr = &m
		}
		var incomingCardMask *string
		if cardID != nil {
			var mask *string
			err := tx.QueryRow(ctx, `
				SELECT masked_pan
				FROM public.cards
				WHERE family_id = $1 AND account_id = $2 AND id = $3
			`, familyID, accountID, *cardID).Scan(&mask)
			if err != nil && err != pgx.ErrNoRows {
				return nil, fmt.Errorf("failed to query incoming card mask: %w", err)
			}
			if mask != nil && strings.TrimSpace(*mask) != "" {
				trimmed := strings.TrimSpace(*mask)
				incomingCardMask = &trimmed
			}
		}

		// 4. Deduplication Priority 1: Match by ExternalID (family + account scoped).
		// Note: provider external_id correlates lifecycle updates, but MUST NEVER bypass financial,
		// currency/sign, card, lifecycle window, or canonical merchant identity validation (ADV-71R5-002).
		if extIDPtr != nil {
			var existingBT domain.BankTransaction
			var existingAmountMinor, existingAccountMinor int64
			var existingCur, existingAccCur string
			var existingStatus string
			var existingBTCardMask, existingCardPAN *string

			err := tx.QueryRow(ctx, `
				SELECT bt.id, bt.family_id, bt.account_id, bt.card_id, bt.raw_payload_id,
				       bt.external_id, bt.external_auth_id, bt.fingerprint_hash, bt.fingerprint_sequence,
				       bt.amount_minor, bt.currency, bt.account_amount_minor, bt.account_currency,
				       bt.booking_status, bt.operation_type, bt.transaction_time, bt.posted_time,
				       bt.merchant_name, bt.raw_description, bt.mcc, bt.bank_category,
				       bt.card_mask, c.masked_pan
				FROM public.bank_transactions bt
				LEFT JOIN public.cards c ON c.family_id = bt.family_id AND c.account_id = bt.account_id AND c.id = bt.card_id
				WHERE bt.family_id = $1 AND bt.account_id = $2 AND bt.external_id = $3
				FOR UPDATE OF bt
			`, familyID, accountID, *extIDPtr).Scan(
				&existingBT.ID, &existingBT.FamilyID, &existingBT.AccountID, &existingBT.CardID, &existingBT.RawPayloadID,
				&existingBT.ExternalID, &existingBT.ExternalAuthID, &existingBT.FingerprintHash, &existingBT.FingerprintSequence,
				&existingAmountMinor, &existingCur, &existingAccountMinor, &existingAccCur,
				&existingStatus, &existingBT.OperationType, &existingBT.TransactionTime, &existingBT.PostedTime,
				&existingBT.MerchantName, &existingBT.RawDescription, &existingBT.MCC, &existingBT.BankCategory,
				&existingBTCardMask, &existingCardPAN,
			)

			if err == nil {
				claimedExistingIDs[existingBT.ID] = true
				existingBT.Amount = domain.MustNewMoney(existingAmountMinor, existingCur)
				existingBT.AccountAmount = domain.MustNewMoney(existingAccountMinor, existingAccCur)
				existingBT.BookingStatus = domain.BookingStatus(existingStatus)

				cardConflict, cardAmbig, err := evaluateOnlinePriority1Card(
					ctx, tx, familyID, accountID, existingBT.CardID, cardID, existingBTCardMask, existingCardPAN, incomingCardMask,
				)
				if err != nil {
					return nil, err
				}

				// Already in final immutable state (posted or cancelled) -> skip and record all discrepancies
				if existingBT.IsTerminal() {
					stats.TransactionsSkipped++
					disc := collectOnlineTerminalDiscrepancies(
						familyID, connectionID, *extIDPtr, existingBT,
						nominalMinor, nominalCurrency, accountMinor, accountCurrency,
						dto.SettledTime, bookingStatus, incomingMerchantPtr, rawDesc,
						cardConflict || cardAmbig,
					)
					if err := persistOnlineDiscrepancies(ctx, tx, familyID, disc, stats); err != nil {
						return nil, err
					}
					if len(disc) > 0 {
						slog.WarnContext(ctx, "Provider attempted modification of immutable terminal transaction without separate correction event",
							"external_id", *extIDPtr,
							"transaction_id", existingBT.ID,
							"discrepancies_count", len(disc),
						)
					}
					continue
				}

				// Pending hold transitioning to posted settlement
				if existingBT.BookingStatus == domain.StatusPending && bookingStatus == domain.StatusPosted {
					disc := validateOnlinePendingToPosted(
						familyID, connectionID, *extIDPtr, existingBT,
						nominalMinor, nominalCurrency, accountMinor, accountCurrency,
						dto.TransactionTime, dto.SettledTime, incomingMerchantPtr, rawDesc, dto.MCC,
						cardConflict || cardAmbig,
					)
					if len(disc) > 0 {
						if err := persistOnlineDiscrepancies(ctx, tx, familyID, disc, stats); err != nil {
							return nil, err
						}
						stats.TransactionsSkipped++
						continue
					}
					settledTime := dto.TransactionTime
					if dto.SettledTime != nil && !dto.SettledTime.IsZero() {
						settledTime = *dto.SettledTime
					}
					settledAmount := domain.MustNewMoney(accountMinor, accountCurrency)
					if err := TransitionPendingToPosted(ctx, tx, familyID, existingBT, settledTime, settledAmount, extIDPtr); err != nil {
						return nil, fmt.Errorf("failed to settle pending transaction %s: %w", existingBT.ID, err)
					}
					fpOnline := ComputeFingerprint(accountID, dto.TransactionTime, accountMinor, accountCurrency, rawDesc)
					crossFPs := domain.ComputeCrossSourceCandidateFingerprints(accountID, string(domain.StatusPosted), &settledTime, dto.TransactionTime, accountMinor, accountCurrency, rawDesc)
					if err := registerTxFingerprintAliases(ctx, tx, familyID, accountID, existingBT.ID, "settled_posted", append([]string{fpOnline}, crossFPs...)); err != nil {
						return nil, err
					}
					stats.TransactionsUpdated++
					continue
				}

				// Pending hold cancelled/voided
				if existingBT.BookingStatus == domain.StatusPending && bookingStatus == domain.StatusCancelled {
					disc := validateOnlinePendingToCancelled(
						familyID, connectionID, *extIDPtr, existingBT,
						nominalMinor, nominalCurrency, accountMinor, accountCurrency,
						dto.TransactionTime, dto.SettledTime, incomingMerchantPtr, rawDesc,
						cardConflict || cardAmbig,
					)
					if len(disc) > 0 {
						if err := persistOnlineDiscrepancies(ctx, tx, familyID, disc, stats); err != nil {
							return nil, err
						}
						stats.TransactionsSkipped++
						continue
					}
					if err := TransitionPendingToCancelled(ctx, tx, familyID, existingBT); err != nil {
						return nil, fmt.Errorf("failed to cancel pending transaction %s: %w", existingBT.ID, err)
					}
					stats.TransactionsUpdated++
					continue
				}

				// Pending -> Pending: validate financial, currency/sign, card, and canonical merchant identity
				// before treating the repeated event as a safe idempotent skip.
				disc := validateOnlinePendingToPending(
					familyID, connectionID, *extIDPtr, existingBT,
					nominalMinor, nominalCurrency, accountMinor, accountCurrency,
					incomingMerchantPtr, rawDesc,
					cardConflict || cardAmbig,
				)
				if len(disc) > 0 {
					if err := persistOnlineDiscrepancies(ctx, tx, familyID, disc, stats); err != nil {
						return nil, err
					}
				}
				stats.TransactionsSkipped++
				continue
			} else if err != pgx.ErrNoRows {
				return nil, fmt.Errorf("failed to query existing transaction by external_id: %w", err)
			}
		}

		// 5. Deduplication Priority 2: Match by ExternalAuthID (Hold Settlement)
		if extAuthIDPtr != nil {
			var existingBT domain.BankTransaction
			var existingAmountMinor, existingAccountMinor int64
			var existingCur, existingAccCur string
			var existingStatus string
			var existingBTCardMask, existingCardPAN *string

			err := tx.QueryRow(ctx, `
				SELECT bt.id, bt.family_id, bt.account_id, bt.card_id, bt.raw_payload_id,
				       bt.external_id, bt.external_auth_id, bt.fingerprint_hash, bt.fingerprint_sequence,
				       bt.amount_minor, bt.currency, bt.account_amount_minor, bt.account_currency,
				       bt.booking_status, bt.operation_type, bt.transaction_time, bt.posted_time,
				       bt.merchant_name, bt.raw_description, bt.mcc, bt.bank_category,
				       bt.card_mask, c.masked_pan
				FROM public.bank_transactions bt
				LEFT JOIN public.cards c ON c.family_id = bt.family_id AND c.account_id = bt.account_id AND c.id = bt.card_id
				WHERE bt.family_id = $1 AND bt.account_id = $2 AND bt.external_auth_id = $3 AND bt.booking_status = 'pending'
				FOR UPDATE OF bt
				LIMIT 1
			`, familyID, accountID, *extAuthIDPtr).Scan(
				&existingBT.ID, &existingBT.FamilyID, &existingBT.AccountID, &existingBT.CardID, &existingBT.RawPayloadID,
				&existingBT.ExternalID, &existingBT.ExternalAuthID, &existingBT.FingerprintHash, &existingBT.FingerprintSequence,
				&existingAmountMinor, &existingCur, &existingAccountMinor, &existingAccCur,
				&existingStatus, &existingBT.OperationType, &existingBT.TransactionTime, &existingBT.PostedTime,
				&existingBT.MerchantName, &existingBT.RawDescription, &existingBT.MCC, &existingBT.BankCategory,
				&existingBTCardMask, &existingCardPAN,
			)

			if err == nil {
				claimedExistingIDs[existingBT.ID] = true
				existingBT.Amount = domain.MustNewMoney(existingAmountMinor, existingCur)
				existingBT.AccountAmount = domain.MustNewMoney(existingAccountMinor, existingAccCur)
				existingBT.BookingStatus = domain.BookingStatus(existingStatus)
				authRef := *extAuthIDPtr
				if extIDPtr != nil {
					authRef = *extIDPtr
				}

				cardConflict, cardAmbig, err := evaluateOnlinePriority1Card(
					ctx, tx, familyID, accountID, existingBT.CardID, cardID, existingBTCardMask, existingCardPAN, incomingCardMask,
				)
				if err != nil {
					return nil, err
				}

				if bookingStatus == domain.StatusPosted {
					disc := validateOnlinePendingToPosted(
						familyID, connectionID, authRef, existingBT,
						nominalMinor, nominalCurrency, accountMinor, accountCurrency,
						dto.TransactionTime, dto.SettledTime, incomingMerchantPtr, rawDesc, dto.MCC,
						cardConflict || cardAmbig,
					)
					if len(disc) > 0 {
						if err := persistOnlineDiscrepancies(ctx, tx, familyID, disc, stats); err != nil {
							return nil, err
						}
						stats.TransactionsSkipped++
						continue
					}
					settledTime := dto.TransactionTime
					if dto.SettledTime != nil && !dto.SettledTime.IsZero() {
						settledTime = *dto.SettledTime
					}
					settledAmount := domain.MustNewMoney(accountMinor, accountCurrency)
					if err := TransitionPendingToPosted(ctx, tx, familyID, existingBT, settledTime, settledAmount, extIDPtr); err != nil {
						return nil, fmt.Errorf("failed to settle pending hold by auth id: %w", err)
					}
					fpOnline := ComputeFingerprint(accountID, dto.TransactionTime, accountMinor, accountCurrency, rawDesc)
					crossFPs := domain.ComputeCrossSourceCandidateFingerprints(accountID, string(domain.StatusPosted), &settledTime, dto.TransactionTime, accountMinor, accountCurrency, rawDesc)
					if err := registerTxFingerprintAliases(ctx, tx, familyID, accountID, existingBT.ID, "settled_posted", append([]string{fpOnline}, crossFPs...)); err != nil {
						return nil, err
					}
					stats.TransactionsUpdated++
					continue
				} else if bookingStatus == domain.StatusCancelled {
					disc := validateOnlinePendingToCancelled(
						familyID, connectionID, authRef, existingBT,
						nominalMinor, nominalCurrency, accountMinor, accountCurrency,
						dto.TransactionTime, dto.SettledTime, incomingMerchantPtr, rawDesc,
						cardConflict || cardAmbig,
					)
					if len(disc) > 0 {
						if err := persistOnlineDiscrepancies(ctx, tx, familyID, disc, stats); err != nil {
							return nil, err
						}
						stats.TransactionsSkipped++
						continue
					}
					if err := TransitionPendingToCancelled(ctx, tx, familyID, existingBT); err != nil {
						return nil, fmt.Errorf("failed to cancel pending hold by auth id: %w", err)
					}
					stats.TransactionsUpdated++
					continue
				}

				disc := validateOnlinePendingToPending(
					familyID, connectionID, authRef, existingBT,
					nominalMinor, nominalCurrency, accountMinor, accountCurrency,
					incomingMerchantPtr, rawDesc,
					cardConflict || cardAmbig,
				)
				if len(disc) > 0 {
					if err := persistOnlineDiscrepancies(ctx, tx, familyID, disc, stats); err != nil {
						return nil, err
					}
				}
				stats.TransactionsSkipped++
				continue
			} else if err != pgx.ErrNoRows {
				return nil, fmt.Errorf("failed to query pending hold by auth id: %w", err)
			}
		}

		// 6. Deduplication Priority 2.5 & Priority 3: Synthetic Fingerprint, Aliases & Cross-Source Matching
		fpHash := ComputeFingerprint(accountID, dto.TransactionTime, accountMinor, accountCurrency, dto.RawDescription)

		crossHandled, err := resolveCrossSourceMatch(
			ctx, tx, familyID, connectionID, accountID, cardID, accountMap,
			dto, bookingStatus, nominalMinor, nominalCurrency, accountMinor, accountCurrency, rawDesc,
			fpHash, extIDPtr, claimedExistingIDs, batchFingerprintCount, transactions[txIdx:], stats,
		)
		if err != nil {
			return nil, err
		}
		if crossHandled {
			continue
		}

		batchFingerprintCount[fpHash]++
		batchSeq := batchFingerprintCount[fpHash]

		var dbMaxSeq int
		err = tx.QueryRow(ctx, `
			SELECT COALESCE(MAX(fingerprint_sequence), 0)
			FROM public.bank_transactions
			WHERE family_id = $1 AND account_id = $2 AND fingerprint_hash = $3
		`, familyID, accountID, fpHash).Scan(&dbMaxSeq)
		if err != nil {
			return nil, fmt.Errorf("failed to query fingerprint sequence: %w", err)
		}

		// If this batch sequence count already exists in database, skip as duplicate
		if batchSeq <= dbMaxSeq {
			stats.TransactionsSkipped++
			continue
		}

		// New transaction: allocate sequence
		txSeq := dbMaxSeq + 1

		// 7. Insert new BankTransaction
		newTxID := uuid.New()
		var postedTime *time.Time
		if bookingStatus == domain.StatusPosted {
			if dto.SettledTime != nil && !dto.SettledTime.IsZero() {
				postedTime = dto.SettledTime
			} else {
				tTime := dto.TransactionTime
				postedTime = &tTime
			}
		}

		var merchantName *string
		if strings.TrimSpace(dto.MerchantName) != "" {
			trimmed := strings.TrimSpace(dto.MerchantName)
			merchantName = &trimmed
		}
		var bankCat *string
		if strings.TrimSpace(dto.BankCategory) != "" {
			trimmed := strings.TrimSpace(dto.BankCategory)
			bankCat = &trimmed
		}

		var insertedTxID uuid.UUID
		var insertQuery string

		if extIDPtr != nil {
			insertQuery = `
				INSERT INTO public.bank_transactions (
					id, family_id, account_id, card_id, raw_payload_id,
					external_id, external_auth_id, fingerprint_hash, fingerprint_sequence,
					amount_minor, currency, account_amount_minor, account_currency,
					booking_status, operation_type, transaction_time, posted_time,
					merchant_name, raw_description, mcc, bank_category
				) VALUES (
					$1, $2, $3, $4, $5,
					$6, $7, $8, $9,
					$10, $11, $12, $13,
					$14, $15, $16, $17,
					$18, $19, $20, $21
				)
				ON CONFLICT (family_id, account_id, external_id)
				DO NOTHING
				RETURNING id
			`
		} else {
			insertQuery = `
				INSERT INTO public.bank_transactions (
					id, family_id, account_id, card_id, raw_payload_id,
					external_id, external_auth_id, fingerprint_hash, fingerprint_sequence,
					amount_minor, currency, account_amount_minor, account_currency,
					booking_status, operation_type, transaction_time, posted_time,
					merchant_name, raw_description, mcc, bank_category
				) VALUES (
					$1, $2, $3, $4, $5,
					$6, $7, $8, $9,
					$10, $11, $12, $13,
					$14, $15, $16, $17,
					$18, $19, $20, $21
				)
				ON CONFLICT (family_id, account_id, fingerprint_hash, fingerprint_sequence)
				DO NOTHING
				RETURNING id
			`
		}

		err = tx.QueryRow(ctx, insertQuery,
			newTxID, familyID, accountID, cardID, rawPayloadID,
			extIDPtr, extAuthIDPtr, fpHash, txSeq,
			nominalMinor, nominalCurrency, accountMinor, accountCurrency,
			bookingStatus, opType, dto.TransactionTime, postedTime,
			merchantName, rawDesc, dto.MCC, bankCat,
		).Scan(&insertedTxID)

		if errors.Is(err, pgx.ErrNoRows) {
			// Row already inserted by a concurrent transaction
			stats.TransactionsSkipped++
			continue
		} else if err != nil {
			return nil, fmt.Errorf("failed to insert bank_transaction: %w", err)
		}

		// 8. Provision default unsplit AccountingEntry using shared domain classification rules.
		// Cancelled operations are stored with classification = 'excluded' so they never enter active ledger totals
		// while preserving raw bank evidence and satisfying trigger trg_bank_tx_split_integrity_deferred.
		classification := domain.ClassifyBankEntryAccounting(string(bookingStatus), opType, accountMinor)

		entryID := uuid.New()
		_, err = tx.Exec(ctx, `
			INSERT INTO public.accounting_entries (
				id, family_id, bank_transaction_id, account_id,
				amount_minor, currency, classification,
				payer_user_id, beneficiary_type, entry_time,
				is_split, is_manual
			) VALUES (
				$1, $2, $3, $4,
				$5, $6, $7,
				$8, 'household', $9,
				FALSE, FALSE
			)
		`,
			entryID, familyID, insertedTxID, accountID,
			accountMinor, accountCurrency, classification,
			ownerUserID, dto.TransactionTime,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to insert default accounting entry: %w", err)
		}

		claimedExistingIDs[insertedTxID] = true
		if bookingStatus == domain.StatusPosted || bookingStatus == domain.StatusPending {
			aliasType := "initial_posted"
			if bookingStatus == domain.StatusPending {
				aliasType = "initial_pending"
			}
			crossFPs := domain.ComputeCrossSourceCandidateFingerprints(
				accountID, string(bookingStatus), dto.SettledTime, dto.TransactionTime, accountMinor, accountCurrency, rawDesc,
			)
			if err := registerTxFingerprintAliases(ctx, tx, familyID, accountID, insertedTxID, aliasType, append([]string{fpHash}, crossFPs...)); err != nil {
				return nil, err
			}
		}

		stats.TransactionsIngested++
	}

	return stats, nil
}

func absDuration(a, b time.Time) time.Duration {
	d := a.UTC().Sub(b.UTC())
	if d < 0 {
		return -d
	}
	return d
}

func registerTxFingerprintAliases(
	ctx context.Context,
	tx pgx.Tx,
	familyID, accountID, bankTransactionID uuid.UUID,
	aliasType string,
	fingerprints []string,
) error {
	if len(fingerprints) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(fingerprints))
	unique := make([]string, 0, len(fingerprints))
	for _, fp := range fingerprints {
		fp = strings.TrimSpace(fp)
		if fp == "" {
			continue
		}
		if _, ok := seen[fp]; !ok {
			seen[fp] = struct{}{}
			unique = append(unique, fp)
		}
	}
	if len(unique) == 0 {
		return nil
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO public.bank_transaction_fingerprint_aliases (
			family_id, account_id, bank_transaction_id, fingerprint_hash, alias_type
		)
		SELECT $1, $2, $3, fp, $4
		FROM unnest($5::text[]) AS fp
		ON CONFLICT (family_id, account_id, fingerprint_hash, bank_transaction_id) DO NOTHING
	`, familyID, accountID, bankTransactionID, aliasType, unique)
	if err != nil {
		return fmt.Errorf("failed to register transaction fingerprint aliases: %w", err)
	}
	return nil
}

func resolveCrossSourceMatch(
	ctx context.Context,
	tx pgx.Tx,
	familyID uuid.UUID,
	connectionID *uuid.UUID,
	accountID uuid.UUID,
	cardID *uuid.UUID,
	accountMap map[string]uuid.UUID,
	dto connector.CanonicalBankTransaction,
	bookingStatus domain.BookingStatus,
	opMinor int64,
	opCurrency string,
	accountMinor int64,
	accountCurrency string,
	rawDesc string,
	fpHash string,
	extIDPtr *string,
	claimedExistingIDs map[uuid.UUID]bool,
	batchFingerprintCount map[string]int,
	remainingBatch []connector.CanonicalBankTransaction,
	stats *SyncStats,
) (bool, error) {
	crossFPs := domain.ComputeCrossSourceCandidateFingerprints(
		accountID, string(bookingStatus), dto.SettledTime, dto.TransactionTime, accountMinor, accountCurrency, rawDesc,
	)
	lookupFPs := make([]string, 0, 1+len(crossFPs)*2)
	lookupFPs = append(lookupFPs, fpHash)
	lookupFPs = append(lookupFPs, crossFPs...)
	if bookingStatus == domain.StatusPosted || bookingStatus == domain.StatusCancelled {
		pendingFPs := domain.ComputeCrossSourceCandidateFingerprints(
			accountID, string(domain.StatusPending), nil, dto.TransactionTime, accountMinor, accountCurrency, rawDesc,
		)
		lookupFPs = append(lookupFPs, pendingFPs...)
	}

	// Resolve incoming card mask and account card cardinality once so CSV pending <-> Online posted
	// matching enforces uniform card-identity fail-closed checks (ADV-71R1-001).
	var incomingCardMask *string
	if cardID != nil {
		var mask *string
		err := tx.QueryRow(ctx, `
			SELECT masked_pan
			FROM public.cards
			WHERE family_id = $1 AND account_id = $2 AND id = $3
		`, familyID, accountID, *cardID).Scan(&mask)
		if err != nil && err != pgx.ErrNoRows {
			return false, fmt.Errorf("failed to query incoming card mask: %w", err)
		}
		if mask != nil && strings.TrimSpace(*mask) != "" {
			trimmed := strings.TrimSpace(*mask)
			incomingCardMask = &trimmed
		}
	}
	multiCardAccount, err := onlineAccountHasMultipleCards(ctx, tx, familyID, accountID, incomingCardMask)
	if err != nil {
		return false, err
	}

	// Anchor time-window search on authoritative TransactionTime (operation timestamp), never batch SettledTime (ADV-71-001).
	txRefTime := dto.TransactionTime.UTC()

	rows, err := tx.Query(ctx, `
		SELECT bt.id, bt.family_id, bt.account_id, bt.card_id, bt.raw_payload_id,
		       bt.external_id, bt.external_auth_id, bt.fingerprint_hash, bt.fingerprint_sequence,
		       bt.amount_minor, bt.currency, bt.account_amount_minor, bt.account_currency,
		       bt.booking_status, bt.operation_type, bt.transaction_time, bt.posted_time, bt.created_at,
		       bt.merchant_name, bt.raw_description, bt.mcc, bt.bank_category,
		       bt.card_mask, c.masked_pan,
		       (
		           bt.fingerprint_hash = ANY($6)
		           OR EXISTS (
		               SELECT 1 FROM public.bank_transaction_fingerprint_aliases fa
		               WHERE fa.family_id = bt.family_id
		                 AND fa.account_id = bt.account_id
		                 AND fa.bank_transaction_id = bt.id
		                 AND fa.fingerprint_hash = ANY($6)
		                 AND fa.alias_type IN ('initial_pending', 'initial_posted', 'settled_posted')
		           )
		       ) AS matched_by_hash
		FROM public.bank_transactions bt
		LEFT JOIN public.cards c ON c.family_id = bt.family_id AND c.account_id = bt.account_id AND c.id = bt.card_id
		WHERE bt.family_id = $1
		  AND bt.account_id = $2
		  AND UPPER(bt.account_currency) = UPPER($4)
		  AND (
		      (
		          bt.account_amount_minor = $3
		          AND (
		              bt.fingerprint_hash = ANY($6)
		              OR EXISTS (
		                  SELECT 1 FROM public.bank_transaction_fingerprint_aliases fa
		                  WHERE fa.family_id = bt.family_id
		                    AND fa.account_id = bt.account_id
		                    AND fa.bank_transaction_id = bt.id
		                    AND fa.fingerprint_hash = ANY($6)
		                    AND fa.alias_type IN ('initial_pending', 'initial_posted', 'settled_posted')
		              )
		              OR (
		                  bt.external_id IS NULL
		                  AND bt.transaction_time BETWEEN ($5::TIMESTAMPTZ - INTERVAL '14 days') AND ($5::TIMESTAMPTZ + INTERVAL '48 hours')
		              )
		          )
		      )
		      OR (
		          $7 = 'posted'
		          AND bt.booking_status = 'pending'
		          AND bt.external_id IS NULL
		          AND ((bt.account_amount_minor < 0 AND $3 < 0) OR (bt.account_amount_minor > 0 AND $3 > 0))
		          AND bt.transaction_time BETWEEN ($5::TIMESTAMPTZ - INTERVAL '14 days') AND ($5::TIMESTAMPTZ + INTERVAL '48 hours')
		      )
		  )
		ORDER BY bt.transaction_time ASC, bt.created_at ASC, bt.id ASC
		FOR UPDATE OF bt
	`, familyID, accountID, accountMinor, accountCurrency, txRefTime, lookupFPs, string(bookingStatus))
	if err != nil {
		return false, fmt.Errorf("failed to query cross-source deduplication candidates: %w", err)
	}
	defer rows.Close()

	type candidate struct {
		bt                 domain.BankTransaction
		cardMask           *string
		cardMaskedPan      *string
		matchedByHash      bool
		txDiff             time.Duration
		amountExact        bool
		confidence         domain.MerchantMatchClassification
		cardAmbiguous      bool
		autoSettleInelig   bool
		unresolvedReason   string
		exactAmountForSame bool
	}
	var allCandidates []candidate
	for rows.Next() {
		var c candidate
		var amtMinor, accMinor int64
		var cur, accCur, status string
		if err := rows.Scan(
			&c.bt.ID, &c.bt.FamilyID, &c.bt.AccountID, &c.bt.CardID, &c.bt.RawPayloadID,
			&c.bt.ExternalID, &c.bt.ExternalAuthID, &c.bt.FingerprintHash, &c.bt.FingerprintSequence,
			&amtMinor, &cur, &accMinor, &accCur,
			&status, &c.bt.OperationType, &c.bt.TransactionTime, &c.bt.PostedTime, &c.bt.CreatedAt,
			&c.bt.MerchantName, &c.bt.RawDescription, &c.bt.MCC, &c.bt.BankCategory,
			&c.cardMask, &c.cardMaskedPan,
			&c.matchedByHash,
		); err != nil {
			return false, fmt.Errorf("failed to scan cross-source candidate: %w", err)
		}
		c.bt.Amount = domain.MustNewMoney(amtMinor, cur)
		c.bt.AccountAmount = domain.MustNewMoney(accMinor, accCur)
		c.bt.BookingStatus = domain.BookingStatus(status)
		allCandidates = append(allCandidates, c)
	}
	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("error iterating cross-source candidates: %w", err)
	}
	rows.Close()

	var incomingMerchantPtr *string
	if trimmedMerchant := strings.TrimSpace(dto.MerchantName); trimmedMerchant != "" {
		incomingMerchantPtr = &trimmedMerchant
	}

	var exactMatches []candidate
	var settlementPending []candidate
	var unresolvedPending []candidate
	var tiedAmbiguousPending []candidate
	for _, c := range allCandidates {
		if claimedExistingIDs[c.bt.ID] {
			continue
		}
		if extIDPtr != nil && c.bt.ExternalID != nil && *c.bt.ExternalID != *extIDPtr {
			continue
		}

		// Evaluate internal DB card metadata consistency (bt.card_mask vs c.masked_pan)
		btCardInconsistent := false
		var effectiveCandMask *string
		btMaskTrim := ""
		if c.cardMask != nil {
			btMaskTrim = strings.TrimSpace(*c.cardMask)
		}
		cardPanTrim := ""
		if c.cardMaskedPan != nil {
			cardPanTrim = strings.TrimSpace(*c.cardMaskedPan)
		}
		if btMaskTrim != "" {
			effectiveCandMask = c.cardMask
			if cardPanTrim != "" {
				okInternal, ambigInternal := domain.EvaluateCardMaskCompatibility(c.cardMask, c.cardMaskedPan, false)
				if !okInternal || ambigInternal {
					btCardInconsistent = true
				}
			}
		} else if cardPanTrim != "" {
			effectiveCandMask = c.cardMaskedPan
		}

		// Check card identity: hard card_id or card_mask conflict rejects the candidate.
		hardCardIDConflict := cardID != nil && c.bt.CardID != nil && *cardID != *c.bt.CardID
		isPendingTransition := c.bt.BookingStatus == domain.StatusPending && c.bt.ExternalID == nil &&
			(bookingStatus == domain.StatusPosted || bookingStatus == domain.StatusCancelled)
		requireBothMasks := multiCardAccount && isPendingTransition
		cardOK, cardAmbiguous := domain.EvaluateCardMaskCompatibility(incomingCardMask, effectiveCandMask, requireBothMasks)
		hardCardMaskConflict := !cardOK && !cardAmbiguous
		if btCardInconsistent {
			cardAmbiguous = true
		}

		// Evaluate unified merchant identity (ADV-71R1-001 / ADV-71R2-001):
		// Canonical EvaluateMerchantMatch governs all pending settlement and cancellation transitions
		// with no comment-suffix override. CSV " - " comment stripping is permitted strictly for
		// same-status exact duplicates when merchant_name metadata has no unshared or conflicting tokens.
		ev := domain.EvaluateMerchantMatch(incomingMerchantPtr, rawDesc, c.bt.MerchantName, c.bt.RawDescription)
		descCrossMatch := domain.DescriptionsMatchCrossSource(c.bt.RawDescription, rawDesc)
		c.confidence = ev.Classification

		c.txDiff = absDuration(c.bt.TransactionTime, dto.TransactionTime)
		txClose := c.txDiff <= 2*time.Second
		c.amountExact = c.bt.AccountAmount.AmountMinor() == accountMinor &&
			c.bt.Amount.AmountMinor() == opMinor &&
			strings.EqualFold(c.bt.Amount.Currency(), opCurrency)

		if isPendingTransition {
			if bookingStatus == domain.StatusPosted {
				if !domain.IsWithinLifecycleTimeWindow(c.bt.TransactionTime, dto.TransactionTime, dto.SettledTime, true) {
					continue
				}
				if btCardInconsistent {
					if ev.Classification == domain.MerchantContradictory && !descCrossMatch {
						continue
					}
					c.unresolvedReason = "internal_card_inconsistency"
					unresolvedPending = append(unresolvedPending, c)
					continue
				}
				if hardCardIDConflict || hardCardMaskConflict {
					// Hard card conflict: different card on multi-card account, cannot match.
					continue
				}
				if ev.Classification == domain.MerchantContradictory {
					if descCrossMatch {
						// Contradictory merchant on shared CSV " - " comment prefix (e.g. generic "Purchase"
						// vs "Purchase - Hotel"): fail closed without settling and emit discrepancy (ADV-71R2-001).
						c.unresolvedReason = "merchant_ambiguous_or_conflicting"
						unresolvedPending = append(unresolvedPending, c)
					}
					continue
				}

				amountInBounds := domain.IsSettlementAmountWithinBounds(
					c.bt.AccountAmount.AmountMinor(), accountMinor, c.bt.AccountAmount.Currency(), accountCurrency,
					c.bt.Amount.AmountMinor(), opMinor, c.bt.Amount.Currency(), opCurrency,
					c.bt.MCC, dto.MCC,
				)

				// Exact-amount identical stopword-only holds (e.g. multiple "Taxi Co" -60000 holds) tie into
				// ambiguous_pending_candidates fail-closed bucket cleanly.
				sameCanonicalDesc := domain.CanonicalizeDescription(c.bt.RawDescription) == domain.CanonicalizeDescription(rawDesc)
				if c.amountExact && !cardAmbiguous && sameCanonicalDesc && !ev.HasConflictingTokens && ev.Classification == domain.MerchantAmbiguous {
					tiedAmbiguousPending = append(tiedAmbiguousPending, c)
					continue
				}

				if cardAmbiguous {
					c.unresolvedReason = "card_identity_ambiguous"
					unresolvedPending = append(unresolvedPending, c)
					continue
				}
				merchantEligible := ev.AutoSettleEligible && ev.Classification >= domain.MerchantProbableMatch
				if !merchantEligible {
					c.unresolvedReason = "merchant_ambiguous_or_conflicting"
					unresolvedPending = append(unresolvedPending, c)
					continue
				}
				if ev.Classification == domain.MerchantProbableMatch && !c.amountExact {
					c.unresolvedReason = "probable_merchant_amount_mismatch"
					unresolvedPending = append(unresolvedPending, c)
					continue
				}
				if !amountInBounds {
					c.unresolvedReason = "amount_out_of_bounds"
					unresolvedPending = append(unresolvedPending, c)
					continue
				}

				c.cardAmbiguous = cardAmbiguous
				if txClose && c.amountExact {
					exactMatches = append(exactMatches, c)
				} else {
					settlementPending = append(settlementPending, c)
				}
				continue
			}

			// Pending -> Cancelled requires strict canonical merchant eligibility (no suffix bridge).
			if ev.Classification == domain.MerchantContradictory {
				continue
			}
			if btCardInconsistent || hardCardIDConflict || hardCardMaskConflict || cardAmbiguous {
				continue
			}
			if !ev.AutoSettleEligible || ev.Classification < domain.MerchantProbableMatch {
				continue
			}
			if !c.amountExact || !domain.IsWithinLifecycleTimeWindow(c.bt.TransactionTime, dto.TransactionTime, dto.SettledTime, false) {
				continue
			}
			if txClose {
				exactMatches = append(exactMatches, c)
			} else {
				settlementPending = append(settlementPending, c)
			}
			continue
		}

		// Non-pending or already external_id-owned row: hard card conflict rejects candidate.
		if hardCardIDConflict || hardCardMaskConflict || btCardInconsistent || cardAmbiguous {
			continue
		}

		// Same-status duplicate or terminal status conflict: require exact account amount and
		// strict TransactionTime identity (<= 2s). SettledTime/PostedTime proximity or hash alone
		// MUST NEVER collapse distinct purchases hours apart (ADV-71-001).
		if c.bt.AccountAmount.AmountMinor() != accountMinor || !strings.EqualFold(c.bt.AccountAmount.Currency(), accountCurrency) {
			continue
		}
		if !txClose {
			continue
		}

		sameStatusBridgeAllowed := c.bt.BookingStatus == bookingStatus && c.amountExact
		sameStatusCompatibleMerchant, _ := domain.EvaluateSameStatusDuplicateMerchant(
			incomingMerchantPtr, rawDesc,
			c.bt.MerchantName, c.bt.RawDescription,
			sameStatusBridgeAllowed,
		)
		if !sameStatusCompatibleMerchant {
			continue
		}
		exactMatches = append(exactMatches, c)
	}

	recordDiscrepancy := func(btID uuid.UUID, field, recorded, incoming string) error {
		extVal := rawDesc
		if extIDPtr != nil {
			extVal = *extIDPtr
		}
		hash := ComputeDiscrepancyIdempotencyHash(familyID, btID, field, recorded, incoming)
		now := time.Now().UTC()
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.reconciliation_discrepancies (
				family_id, bank_connection_id, bank_transaction_id,
				external_id, field, recorded_value, incoming_value,
				idempotency_hash, detected_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
			ON CONFLICT (family_id, idempotency_hash) DO NOTHING
		`, familyID, connectionID, btID, extVal, field, recorded, incoming, hash, now); err != nil {
			return fmt.Errorf("failed to persist cross-source discrepancy: %w", err)
		}
		stats.DiscrepanciesDetected++
		stats.Discrepancies = append(stats.Discrepancies, ReconciliationDiscrepancy{
			FamilyID:          familyID,
			BankConnectionID:  connectionID,
			BankTransactionID: &btID,
			ExternalID:        extVal,
			TransactionID:     btID,
			Field:             field,
			RecordedValue:     recorded,
			IncomingValue:     incoming,
			IdempotencyHash:   hash,
			DetectedAt:        now,
		})
		return nil
	}

	nonBoundsUnresolvedCount := 0
	for _, u := range unresolvedPending {
		if u.unresolvedReason != "amount_out_of_bounds" {
			nonBoundsUnresolvedCount++
		}
	}

	if len(exactMatches) > 0 {
		sort.SliceStable(exactMatches, func(i, j int) bool {
			if exactMatches[i].txDiff != exactMatches[j].txDiff {
				return exactMatches[i].txDiff < exactMatches[j].txDiff
			}
			sameI := exactMatches[i].bt.BookingStatus == bookingStatus
			sameJ := exactMatches[j].bt.BookingStatus == bookingStatus
			if sameI != sameJ {
				return sameI
			}
			if exactMatches[i].amountExact != exactMatches[j].amountExact {
				return exactMatches[i].amountExact
			}
			if !exactMatches[i].bt.CreatedAt.Equal(exactMatches[j].bt.CreatedAt) {
				return exactMatches[i].bt.CreatedAt.Before(exactMatches[j].bt.CreatedAt)
			}
			return exactMatches[i].bt.ID.String() < exactMatches[j].bt.ID.String()
		})

		bestDiff := exactMatches[0].txDiff
		var bestTier []candidate
		for _, c := range exactMatches {
			if c.txDiff == bestDiff {
				bestTier = append(bestTier, c)
			}
		}

		// Prefer unique same-status duplicate over mixing pending holds when tied on txDiff.
		if len(bestTier) > 1 {
			var sameStatusTier, pendingTier []candidate
			for _, c := range bestTier {
				if c.bt.BookingStatus == bookingStatus {
					sameStatusTier = append(sameStatusTier, c)
				} else if c.bt.BookingStatus == domain.StatusPending {
					pendingTier = append(pendingTier, c)
				}
			}

			if len(sameStatusTier) == 1 && len(pendingTier) == 0 {
				bestTier = sameStatusTier
			} else if len(pendingTier) > 0 && (bookingStatus == domain.StatusPosted || bookingStatus == domain.StatusCancelled) && len(sameStatusTier) == 0 {
				// Tied pending holds MUST fail closed into reconciliation_discrepancies (ADV-71-003).
				if err := recordDiscrepancy(
					pendingTier[0].bt.ID,
					"cross_source_identity",
					SanitizeDiscrepancyValue(fmt.Sprintf("ambiguous_pending_candidates:%d", len(pendingTier))),
					SanitizeDiscrepancyValue(rawDesc),
				); err != nil {
					return false, err
				}
				stats.TransactionsSkipped++
				return true, nil
			} else {
				// Multiple exact candidates tied on timestamp: require strict homogeneous metadata + batch cardinality parity.
				homogeneous := len(sameStatusTier) == len(bestTier)
				first := bestTier[0].bt
				firstDesc := domain.CanonicalizeDescription(first.RawDescription)
				for _, c := range bestTier[1:] {
					if domain.CanonicalizeDescription(c.bt.RawDescription) != firstDesc ||
						c.bt.OperationType != first.OperationType ||
						!optIntEqual(c.bt.MCC, first.MCC) ||
						!optUUIDEqual(c.bt.CardID, first.CardID) ||
						!optStrEqual(c.bt.MerchantName, first.MerchantName) ||
						optStrConflict(c.bt.ExternalID, first.ExternalID) {
						homogeneous = false
						break
					}
				}
				remainingCompatible := countRemainingCompatibleOnline(
					remainingBatch, accountMap, accountID, bookingStatus,
					accountMinor, accountCurrency, dto.TransactionTime, rawDesc, first.MerchantName, first.ExternalID,
				)
				if !homogeneous || remainingCompatible < len(bestTier) {
					if err := recordDiscrepancy(
						bestTier[0].bt.ID,
						"cross_source_identity",
						SanitizeDiscrepancyValue(fmt.Sprintf("ambiguous_exact_candidates:%d", len(bestTier))),
						SanitizeDiscrepancyValue(rawDesc),
					); err != nil {
						return false, err
					}
					stats.TransactionsSkipped++
					return true, nil
				}
			}
		}

		chosen := bestTier[0]
		if chosen.bt.BookingStatus == domain.StatusPending && (bookingStatus == domain.StatusPosted || bookingStatus == domain.StatusCancelled) &&
			(len(settlementPending) > 0 || len(tiedAmbiguousPending) > 0 || nonBoundsUnresolvedCount > 0) {
			totalCompeting := 1 + len(settlementPending) + len(tiedAmbiguousPending) + nonBoundsUnresolvedCount
			if err := recordDiscrepancy(
				chosen.bt.ID,
				"cross_source_identity",
				SanitizeDiscrepancyValue(fmt.Sprintf("ambiguous_pending_candidates:%d", totalCompeting)),
				SanitizeDiscrepancyValue(rawDesc),
			); err != nil {
				return false, err
			}
			stats.TransactionsSkipped++
			return true, nil
		}

		claimedExistingIDs[chosen.bt.ID] = true

		if chosen.bt.IsTerminal() && chosen.bt.BookingStatus != bookingStatus {
			stats.TransactionsSkipped++
			if chosen.bt.FingerprintHash == fpHash {
				batchFingerprintCount[fpHash]++
			}
			if err := recordDiscrepancy(
				chosen.bt.ID,
				"booking_status",
				SanitizeDiscrepancyValue(string(chosen.bt.BookingStatus)),
				SanitizeDiscrepancyValue(string(bookingStatus)),
			); err != nil {
				return false, err
			}
			return true, nil
		}

		if chosen.bt.BookingStatus == domain.StatusPending && bookingStatus == domain.StatusPosted {
			settledTime := dto.TransactionTime
			if dto.SettledTime != nil && !dto.SettledTime.IsZero() {
				settledTime = *dto.SettledTime
			}
			settledAmount := domain.MustNewMoney(accountMinor, accountCurrency)
			if err := TransitionPendingToPosted(ctx, tx, familyID, chosen.bt, settledTime, settledAmount, extIDPtr); err != nil {
				return false, fmt.Errorf("failed to settle cross-source pending transaction %s: %w", chosen.bt.ID, err)
			}
			if err := registerTxFingerprintAliases(ctx, tx, familyID, accountID, chosen.bt.ID, "settled_posted", append([]string{fpHash}, crossFPs...)); err != nil {
				return false, err
			}
			stats.TransactionsUpdated++
			return true, nil
		}

		if chosen.bt.BookingStatus == domain.StatusPending && bookingStatus == domain.StatusCancelled {
			if err := TransitionPendingToCancelled(ctx, tx, familyID, chosen.bt); err != nil {
				return false, fmt.Errorf("failed to cancel cross-source pending transaction %s: %w", chosen.bt.ID, err)
			}
			stats.TransactionsUpdated++
			return true, nil
		}

		// Same booking state across CSV and Online -> deduplicate cleanly and register online aliases
		if bookingStatus == domain.StatusPosted || bookingStatus == domain.StatusPending {
			aliasType := "initial_posted"
			if bookingStatus == domain.StatusPending {
				aliasType = "initial_pending"
			}
			if err := registerTxFingerprintAliases(ctx, tx, familyID, accountID, chosen.bt.ID, aliasType, append([]string{fpHash}, crossFPs...)); err != nil {
				return false, err
			}
		}
		if chosen.bt.FingerprintHash == fpHash {
			batchFingerprintCount[fpHash]++
		}
		stats.TransactionsSkipped++
		return true, nil
	}

	if len(settlementPending) == 1 && len(tiedAmbiguousPending) == 0 && nonBoundsUnresolvedCount == 0 {
		chosen := settlementPending[0]
		claimedExistingIDs[chosen.bt.ID] = true

		if bookingStatus == domain.StatusPosted {
			settledTime := dto.TransactionTime
			if dto.SettledTime != nil && !dto.SettledTime.IsZero() {
				settledTime = *dto.SettledTime
			}
			settledAmount := domain.MustNewMoney(accountMinor, accountCurrency)
			if err := TransitionPendingToPosted(ctx, tx, familyID, chosen.bt, settledTime, settledAmount, extIDPtr); err != nil {
				return false, fmt.Errorf("failed to settle cross-source pending transaction %s: %w", chosen.bt.ID, err)
			}
			if err := registerTxFingerprintAliases(ctx, tx, familyID, accountID, chosen.bt.ID, "settled_posted", append([]string{fpHash}, crossFPs...)); err != nil {
				return false, err
			}
			stats.TransactionsUpdated++
			return true, nil
		}

		if bookingStatus == domain.StatusCancelled {
			if err := TransitionPendingToCancelled(ctx, tx, familyID, chosen.bt); err != nil {
				return false, fmt.Errorf("failed to cancel cross-source pending transaction %s: %w", chosen.bt.ID, err)
			}
			stats.TransactionsUpdated++
			return true, nil
		}
	} else if len(settlementPending)+len(tiedAmbiguousPending)+nonBoundsUnresolvedCount > 1 &&
		(len(settlementPending) > 0 || len(tiedAmbiguousPending) > 1) {
		// Fail closed on ambiguous/competing pending holds rather than silently merging or double-counting
		var repID uuid.UUID
		totalAmb := len(settlementPending) + len(tiedAmbiguousPending) + nonBoundsUnresolvedCount
		if len(settlementPending) > 0 {
			repID = settlementPending[0].bt.ID
		} else {
			repID = tiedAmbiguousPending[0].bt.ID
		}
		if err := recordDiscrepancy(
			repID,
			"cross_source_identity",
			SanitizeDiscrepancyValue(fmt.Sprintf("ambiguous_pending_candidates:%d", totalAmb)),
			SanitizeDiscrepancyValue(rawDesc),
		); err != nil {
			return false, err
		}
		stats.TransactionsSkipped++
		return true, nil
	}

	// Unresolved pending hold candidates (e.g., amount variance outside policy bounds such as
	// Hotel Deposit without MCC/auth_id, card identity ambiguity, internal DB card inconsistency,
	// or ambiguous/conflicting merchant qualifiers): fail closed by leaving both transactions
	// intact/unresolved AND emitting explicit reconciliation_discrepancies (ADV-71R1-001).
	if len(unresolvedPending) > 0 || len(tiedAmbiguousPending) == 1 {
		var rep candidate
		var reason string
		if len(unresolvedPending) > 0 {
			rep = unresolvedPending[0]
			reason = rep.unresolvedReason
		} else {
			rep = tiedAmbiguousPending[0]
			reason = "merchant_ambiguous_or_conflicting"
		}
		if err := recordDiscrepancy(
			rep.bt.ID,
			"cross_source_identity",
			SanitizeDiscrepancyValue(fmt.Sprintf("pending_settlement_unresolved:%s", reason)),
			SanitizeDiscrepancyValue(fmt.Sprintf("%d %s | %s", accountMinor, accountCurrency, rawDesc)),
		); err != nil {
			return false, err
		}
	}

	return false, nil
}

func onlineAccountHasMultipleCards(
	ctx context.Context,
	tx pgx.Tx,
	familyID, accountID uuid.UUID,
	incomingCardMask *string,
) (bool, error) {
	var activeCardCount int
	if err := tx.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM public.cards
		WHERE family_id = $1 AND account_id = $2 AND status <> 'CLOSED'
	`, familyID, accountID).Scan(&activeCardCount); err != nil {
		return false, fmt.Errorf("failed to count active cards for account %s: %w", accountID, err)
	}
	if activeCardCount >= 2 {
		return true, nil
	}

	masks := make(map[string]struct{})
	if m4 := domain.NormalizeCardMaskLast4(incomingCardMask); m4 != "" {
		masks[m4] = struct{}{}
	}

	rows, err := tx.Query(ctx, `
		SELECT DISTINCT mask4 FROM (
			SELECT RIGHT(REGEXP_REPLACE(masked_pan, '[^0-9]', '', 'g'), 4) AS mask4
			FROM public.cards
			WHERE family_id = $1 AND account_id = $2 AND status <> 'CLOSED'
			UNION
			SELECT RIGHT(REGEXP_REPLACE(COALESCE(bt.card_mask, c.masked_pan), '[^0-9]', '', 'g'), 4) AS mask4
			FROM public.bank_transactions bt
			LEFT JOIN public.cards c ON c.family_id = bt.family_id AND c.account_id = bt.account_id AND c.id = bt.card_id
			WHERE bt.family_id = $1 AND bt.account_id = $2
			  AND COALESCE(bt.card_mask, c.masked_pan) IS NOT NULL
		) m
		WHERE length(mask4) = 4
	`, familyID, accountID)
	if err != nil {
		return false, fmt.Errorf("failed to inspect card masks for account %s: %w", accountID, err)
	}
	defer rows.Close()

	for rows.Next() {
		var mask4 string
		if err := rows.Scan(&mask4); err != nil {
			return false, fmt.Errorf("failed to scan account card mask: %w", err)
		}
		if mask4 != "" {
			masks[mask4] = struct{}{}
		}
	}
	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("error iterating account card masks: %w", err)
	}
	return len(masks) >= 2, nil
}

func countRemainingCompatibleOnline(
	remainingBatch []connector.CanonicalBankTransaction,
	accountMap map[string]uuid.UUID,
	accountID uuid.UUID,
	targetStatus domain.BookingStatus,
	accountMinor int64,
	accountCurrency string,
	txTime time.Time,
	rawDesc string,
	merchantName *string,
	existingExtID *string,
) int {
	count := 0
	for _, rem := range remainingBatch {
		remAccID, ok := accountMap[rem.AccountExternalID]
		if !ok || remAccID != accountID {
			continue
		}
		remStatus := domain.BookingStatus(strings.ToLower(strings.TrimSpace(rem.BookingStatus)))
		if !remStatus.IsValid() {
			remStatus = domain.StatusPosted
		}
		if remStatus != targetStatus {
			continue
		}
		remOpType := strings.TrimSpace(rem.OperationType)
		if remOpType == "" {
			remOpType = "purchase"
		}
		remMinor, err := NormalizeSignedAmount(remOpType, rem.AccountAmount.MinorUnits)
		if err != nil || remMinor != accountMinor {
			continue
		}
		remCur := strings.ToUpper(strings.TrimSpace(rem.AccountAmount.Currency))
		if remCur == "" {
			remCur = strings.ToUpper(strings.TrimSpace(rem.Amount.Currency))
		}
		if !strings.EqualFold(remCur, accountCurrency) {
			continue
		}
		if absDuration(rem.TransactionTime, txTime) > 2*time.Second {
			continue
		}
		remDesc := strings.TrimSpace(rem.RawDescription)
		if remDesc == "" {
			remDesc = "UNSPECIFIED"
		}
		var remMerchantPtr *string
		if m := strings.TrimSpace(rem.MerchantName); m != "" {
			remMerchantPtr = &m
		}
		if compat, _ := domain.EvaluateSameStatusDuplicateMerchant(remMerchantPtr, remDesc, merchantName, rawDesc, true); !compat {
			continue
		}
		if existingExtID != nil && strings.TrimSpace(rem.ExternalID) != "" && strings.TrimSpace(rem.ExternalID) != strings.TrimSpace(*existingExtID) {
			continue
		}
		count++
	}
	return count
}

func optIntEqual(a, b *int) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

func optUUIDEqual(a, b *uuid.UUID) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

func optStrEqual(a, b *string) bool {
	sa, sb := "", ""
	if a != nil {
		sa = strings.TrimSpace(*a)
	}
	if b != nil {
		sb = strings.TrimSpace(*b)
	}
	return strings.EqualFold(sa, sb)
}

func optStrConflict(a, b *string) bool {
	if a == nil || b == nil {
		return false
	}
	sa := strings.TrimSpace(*a)
	sb := strings.TrimSpace(*b)
	return sa != "" && sb != "" && sa != sb
}

// ComputeDiscrepancyIdempotencyHash computes an unambiguous, collision-free SHA-256 hash
// using length-prefixed binary encoding over the 5 logical idempotency dimensions:
// family_id, transaction_id, field, recorded_value, incoming_value.
// This prevents delimiter-based collisions (e.g. strings containing colons or JSON structures).
func ComputeDiscrepancyIdempotencyHash(familyID, transactionID uuid.UUID, field, recordedValue, incomingValue string) string {
	h := sha256.New()
	h.Write(familyID[:])
	h.Write(transactionID[:])
	writeLengthPrefixed := func(s string) {
		var lenBuf [4]byte
		binary.BigEndian.PutUint32(lenBuf[:], uint32(len(s)))
		h.Write(lenBuf[:])
		h.Write([]byte(s))
	}
	writeLengthPrefixed(field)
	writeLengthPrefixed(recordedValue)
	writeLengthPrefixed(incomingValue)
	return fmt.Sprintf("%x", h.Sum(nil))
}

func newOnlineDiscrepancy(
	familyID uuid.UUID,
	connectionID *uuid.UUID,
	txID uuid.UUID,
	extID, field, recorded, incoming string,
	now time.Time,
) ReconciliationDiscrepancy {
	return ReconciliationDiscrepancy{
		FamilyID:          familyID,
		BankConnectionID:  connectionID,
		BankTransactionID: &txID,
		ExternalID:        extID,
		TransactionID:     txID,
		Field:             field,
		RecordedValue:     SanitizeDiscrepancyValue(recorded),
		IncomingValue:     SanitizeDiscrepancyValue(incoming),
		DetectedAt:        now,
	}
}

func formatOptUUID(id *uuid.UUID) string {
	if id == nil {
		return ""
	}
	return id.String()
}

func evaluateOnlinePriority1Card(
	ctx context.Context,
	tx pgx.Tx,
	familyID, accountID uuid.UUID,
	existingCardID, incomingCardID *uuid.UUID,
	existingBTMask, existingCardPAN, incomingCardMask *string,
) (hardConflict bool, ambiguous bool, err error) {
	if existingCardID == nil && incomingCardID == nil &&
		existingBTMask == nil && existingCardPAN == nil && incomingCardMask == nil {
		return false, false, nil
	}

	btCardInconsistent := false
	var effectiveCandMask *string
	btMaskTrim := ""
	if existingBTMask != nil {
		btMaskTrim = strings.TrimSpace(*existingBTMask)
	}
	cardPanTrim := ""
	if existingCardPAN != nil {
		cardPanTrim = strings.TrimSpace(*existingCardPAN)
	}
	if btMaskTrim != "" {
		effectiveCandMask = existingBTMask
		if cardPanTrim != "" {
			okInternal, ambigInternal := domain.EvaluateCardMaskCompatibility(existingBTMask, existingCardPAN, false)
			if !okInternal || ambigInternal {
				btCardInconsistent = true
			}
		}
	} else if cardPanTrim != "" {
		effectiveCandMask = existingCardPAN
	}

	hardCardIDConflict := existingCardID != nil && incomingCardID != nil && *existingCardID != *incomingCardID
	multiCardAccount, err := onlineAccountHasMultipleCards(ctx, tx, familyID, accountID, incomingCardMask)
	if err != nil {
		return false, false, err
	}
	cardOK, cardAmbig := domain.EvaluateCardMaskCompatibility(incomingCardMask, effectiveCandMask, multiCardAccount)
	hardCardMaskConflict := !cardOK && !cardAmbig
	oneSidedCardAmbig := multiCardAccount && ((existingCardID != nil) != (incomingCardID != nil))
	return hardCardIDConflict || hardCardMaskConflict, cardAmbig || btCardInconsistent || oneSidedCardAmbig, nil
}

func collectOnlineTerminalDiscrepancies(
	familyID uuid.UUID,
	connectionID *uuid.UUID,
	extID string,
	existingBT domain.BankTransaction,
	nominalMinor int64,
	nominalCurrency string,
	accountMinor int64,
	accountCurrency string,
	settledTime *time.Time,
	incomingStatus domain.BookingStatus,
	incomingMerchant *string,
	incomingRawDesc string,
	cardMismatch bool,
) []ReconciliationDiscrepancy {
	var disc []ReconciliationDiscrepancy
	now := time.Now().UTC()
	if existingBT.AccountAmount.AmountMinor() != accountMinor {
		disc = append(disc, newOnlineDiscrepancy(familyID, connectionID, existingBT.ID, extID, "amount",
			fmt.Sprintf("%d", existingBT.AccountAmount.AmountMinor()), fmt.Sprintf("%d", accountMinor), now))
	} else if existingBT.Amount.AmountMinor() != nominalMinor {
		disc = append(disc, newOnlineDiscrepancy(familyID, connectionID, existingBT.ID, extID, "nominal_amount",
			fmt.Sprintf("%d", existingBT.Amount.AmountMinor()), fmt.Sprintf("%d", nominalMinor), now))
	}
	if existingBT.AccountAmount.Currency() != accountCurrency {
		disc = append(disc, newOnlineDiscrepancy(familyID, connectionID, existingBT.ID, extID, "currency",
			existingBT.AccountAmount.Currency(), accountCurrency, now))
	} else if existingBT.Amount.Currency() != nominalCurrency {
		disc = append(disc, newOnlineDiscrepancy(familyID, connectionID, existingBT.ID, extID, "nominal_currency",
			existingBT.Amount.Currency(), nominalCurrency, now))
	}
	if strings.TrimSpace(existingBT.RawDescription) != strings.TrimSpace(incomingRawDesc) {
		disc = append(disc, newOnlineDiscrepancy(familyID, connectionID, existingBT.ID, extID, "description",
			existingBT.RawDescription, incomingRawDesc, now))
	}
	if domain.CleanMerchantName(existingBT.MerchantName) != domain.CleanMerchantName(incomingMerchant) {
		disc = append(disc, newOnlineDiscrepancy(familyID, connectionID, existingBT.ID, extID, "merchant_name",
			domain.CleanMerchantName(existingBT.MerchantName), domain.CleanMerchantName(incomingMerchant), now))
	}
	if cardMismatch {
		disc = append(disc, newOnlineDiscrepancy(familyID, connectionID, existingBT.ID, extID, "card_identity",
			formatOptUUID(existingBT.CardID), "conflicting_or_ambiguous_card", now))
	}
	if settledTime != nil && !settledTime.IsZero() && existingBT.PostedTime != nil && !existingBT.PostedTime.Equal(*settledTime) {
		disc = append(disc, newOnlineDiscrepancy(familyID, connectionID, existingBT.ID, extID, "settled_time",
			existingBT.PostedTime.Format(time.RFC3339), settledTime.Format(time.RFC3339), now))
	}
	if existingBT.BookingStatus != incomingStatus {
		disc = append(disc, newOnlineDiscrepancy(familyID, connectionID, existingBT.ID, extID, "booking_status",
			string(existingBT.BookingStatus), string(incomingStatus), now))
	}
	return disc
}

func validateOnlinePendingToPosted(
	familyID uuid.UUID,
	connectionID *uuid.UUID,
	extID string,
	existingBT domain.BankTransaction,
	nominalMinor int64,
	nominalCurrency string,
	accountMinor int64,
	accountCurrency string,
	txTime time.Time,
	settledTime *time.Time,
	incomingMerchant *string,
	incomingRawDesc string,
	incomingMCC *int,
	cardMismatch bool,
) []ReconciliationDiscrepancy {
	var disc []ReconciliationDiscrepancy
	now := time.Now().UTC()
	if (existingBT.AccountAmount.AmountMinor() < 0 && accountMinor > 0) ||
		(existingBT.AccountAmount.AmountMinor() > 0 && accountMinor < 0) {
		disc = append(disc, newOnlineDiscrepancy(familyID, connectionID, existingBT.ID, extID, "amount_sign",
			fmt.Sprintf("%d", existingBT.AccountAmount.AmountMinor()), fmt.Sprintf("%d", accountMinor), now))
	}
	if !strings.EqualFold(existingBT.AccountAmount.Currency(), accountCurrency) {
		disc = append(disc, newOnlineDiscrepancy(familyID, connectionID, existingBT.ID, extID, "currency",
			existingBT.AccountAmount.Currency(), accountCurrency, now))
	} else if existingBT.Amount.Currency() != "" && nominalCurrency != "" &&
		!strings.EqualFold(existingBT.Amount.Currency(), nominalCurrency) {
		disc = append(disc, newOnlineDiscrepancy(familyID, connectionID, existingBT.ID, extID, "nominal_currency",
			existingBT.Amount.Currency(), nominalCurrency, now))
	}
	if cardMismatch {
		disc = append(disc, newOnlineDiscrepancy(familyID, connectionID, existingBT.ID, extID, "card_identity",
			formatOptUUID(existingBT.CardID), "conflicting_or_ambiguous_card", now))
	}
	if !domain.IsWithinLifecycleTimeWindow(existingBT.TransactionTime, txTime, settledTime, true) {
		disc = append(disc, newOnlineDiscrepancy(familyID, connectionID, existingBT.ID, extID, "lifecycle_window",
			existingBT.TransactionTime.UTC().Format(time.RFC3339), txTime.UTC().Format(time.RFC3339), now))
	}
	ev := domain.EvaluateMerchantMatch(incomingMerchant, incomingRawDesc, existingBT.MerchantName, existingBT.RawDescription)
	if !ev.AutoSettleEligible || ev.Classification < domain.MerchantProbableMatch {
		disc = append(disc, newOnlineDiscrepancy(familyID, connectionID, existingBT.ID, extID, "merchant_name",
			existingBT.RawDescription, incomingRawDesc, now))
	}
	amountExact := existingBT.AccountAmount.AmountMinor() == accountMinor &&
		existingBT.Amount.AmountMinor() == nominalMinor &&
		strings.EqualFold(existingBT.Amount.Currency(), nominalCurrency)
	if ev.Classification == domain.MerchantProbableMatch && !amountExact {
		disc = append(disc, newOnlineDiscrepancy(familyID, connectionID, existingBT.ID, extID, "amount",
			fmt.Sprintf("%d", existingBT.AccountAmount.AmountMinor()), fmt.Sprintf("%d", accountMinor), now))
	} else if !domain.IsSettlementAmountWithinBounds(
		existingBT.AccountAmount.AmountMinor(), accountMinor, existingBT.AccountAmount.Currency(), accountCurrency,
		existingBT.Amount.AmountMinor(), nominalMinor, existingBT.Amount.Currency(), nominalCurrency,
		existingBT.MCC, incomingMCC,
	) {
		disc = append(disc, newOnlineDiscrepancy(familyID, connectionID, existingBT.ID, extID, "amount",
			fmt.Sprintf("%d", existingBT.AccountAmount.AmountMinor()), fmt.Sprintf("%d", accountMinor), now))
	}
	return disc
}

func validateOnlinePendingToCancelled(
	familyID uuid.UUID,
	connectionID *uuid.UUID,
	extID string,
	existingBT domain.BankTransaction,
	nominalMinor int64,
	nominalCurrency string,
	accountMinor int64,
	accountCurrency string,
	txTime time.Time,
	settledTime *time.Time,
	incomingMerchant *string,
	incomingRawDesc string,
	cardMismatch bool,
) []ReconciliationDiscrepancy {
	var disc []ReconciliationDiscrepancy
	now := time.Now().UTC()
	if !strings.EqualFold(existingBT.AccountAmount.Currency(), accountCurrency) {
		disc = append(disc, newOnlineDiscrepancy(familyID, connectionID, existingBT.ID, extID, "currency",
			existingBT.AccountAmount.Currency(), accountCurrency, now))
	} else if existingBT.Amount.Currency() != "" && nominalCurrency != "" &&
		!strings.EqualFold(existingBT.Amount.Currency(), nominalCurrency) {
		disc = append(disc, newOnlineDiscrepancy(familyID, connectionID, existingBT.ID, extID, "nominal_currency",
			existingBT.Amount.Currency(), nominalCurrency, now))
	}
	if existingBT.AccountAmount.AmountMinor() != accountMinor {
		disc = append(disc, newOnlineDiscrepancy(familyID, connectionID, existingBT.ID, extID, "amount",
			fmt.Sprintf("%d", existingBT.AccountAmount.AmountMinor()), fmt.Sprintf("%d", accountMinor), now))
	} else if existingBT.Amount.AmountMinor() != nominalMinor {
		disc = append(disc, newOnlineDiscrepancy(familyID, connectionID, existingBT.ID, extID, "nominal_amount",
			fmt.Sprintf("%d", existingBT.Amount.AmountMinor()), fmt.Sprintf("%d", nominalMinor), now))
	}
	if cardMismatch {
		disc = append(disc, newOnlineDiscrepancy(familyID, connectionID, existingBT.ID, extID, "card_identity",
			formatOptUUID(existingBT.CardID), "conflicting_or_ambiguous_card", now))
	}
	if !domain.IsWithinLifecycleTimeWindow(existingBT.TransactionTime, txTime, settledTime, false) {
		disc = append(disc, newOnlineDiscrepancy(familyID, connectionID, existingBT.ID, extID, "lifecycle_window",
			existingBT.TransactionTime.UTC().Format(time.RFC3339), txTime.UTC().Format(time.RFC3339), now))
	}
	ev := domain.EvaluateMerchantMatch(incomingMerchant, incomingRawDesc, existingBT.MerchantName, existingBT.RawDescription)
	if !ev.AutoSettleEligible || ev.Classification < domain.MerchantProbableMatch {
		disc = append(disc, newOnlineDiscrepancy(familyID, connectionID, existingBT.ID, extID, "merchant_name",
			existingBT.RawDescription, incomingRawDesc, now))
	}
	return disc
}

func validateOnlinePendingToPending(
	familyID uuid.UUID,
	connectionID *uuid.UUID,
	extID string,
	existingBT domain.BankTransaction,
	nominalMinor int64,
	nominalCurrency string,
	accountMinor int64,
	accountCurrency string,
	incomingMerchant *string,
	incomingRawDesc string,
	cardMismatch bool,
) []ReconciliationDiscrepancy {
	var disc []ReconciliationDiscrepancy
	now := time.Now().UTC()
	if existingBT.AccountAmount.AmountMinor() != accountMinor {
		disc = append(disc, newOnlineDiscrepancy(familyID, connectionID, existingBT.ID, extID, "amount",
			fmt.Sprintf("%d", existingBT.AccountAmount.AmountMinor()), fmt.Sprintf("%d", accountMinor), now))
	} else if existingBT.Amount.AmountMinor() != nominalMinor {
		disc = append(disc, newOnlineDiscrepancy(familyID, connectionID, existingBT.ID, extID, "nominal_amount",
			fmt.Sprintf("%d", existingBT.Amount.AmountMinor()), fmt.Sprintf("%d", nominalMinor), now))
	}
	if !strings.EqualFold(existingBT.AccountAmount.Currency(), accountCurrency) {
		disc = append(disc, newOnlineDiscrepancy(familyID, connectionID, existingBT.ID, extID, "currency",
			existingBT.AccountAmount.Currency(), accountCurrency, now))
	} else if existingBT.Amount.Currency() != "" && nominalCurrency != "" &&
		!strings.EqualFold(existingBT.Amount.Currency(), nominalCurrency) {
		disc = append(disc, newOnlineDiscrepancy(familyID, connectionID, existingBT.ID, extID, "nominal_currency",
			existingBT.Amount.Currency(), nominalCurrency, now))
	}
	if cardMismatch {
		disc = append(disc, newOnlineDiscrepancy(familyID, connectionID, existingBT.ID, extID, "card_identity",
			formatOptUUID(existingBT.CardID), "conflicting_or_ambiguous_card", now))
	}
	compat, conflict := domain.EvaluateSameStatusDuplicateMerchant(incomingMerchant, incomingRawDesc, existingBT.MerchantName, existingBT.RawDescription, true)
	if conflict || !compat {
		field := "merchant_name"
		recVal := domain.CleanMerchantName(existingBT.MerchantName)
		incVal := domain.CleanMerchantName(incomingMerchant)
		if recVal == incVal {
			field = "description"
			recVal = existingBT.RawDescription
			incVal = incomingRawDesc
		}
		disc = append(disc, newOnlineDiscrepancy(familyID, connectionID, existingBT.ID, extID, field, recVal, incVal, now))
	}
	return disc
}

func persistOnlineDiscrepancies(
	ctx context.Context,
	tx pgx.Tx,
	familyID uuid.UUID,
	disc []ReconciliationDiscrepancy,
	stats *SyncStats,
) error {
	if len(disc) == 0 {
		return nil
	}
	for i := range disc {
		hash := ComputeDiscrepancyIdempotencyHash(
			familyID, *disc[i].BankTransactionID, disc[i].Field, disc[i].RecordedValue, disc[i].IncomingValue,
		)
		disc[i].IdempotencyHash = hash
		_, err := tx.Exec(ctx, `
			INSERT INTO public.reconciliation_discrepancies (
				family_id, bank_connection_id, bank_transaction_id,
				external_id, field, recorded_value, incoming_value,
				idempotency_hash, detected_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
			ON CONFLICT (family_id, idempotency_hash) DO NOTHING
		`, familyID, disc[i].BankConnectionID, disc[i].BankTransactionID, disc[i].ExternalID, disc[i].Field, disc[i].RecordedValue, disc[i].IncomingValue, hash, disc[i].DetectedAt)
		if err != nil {
			return fmt.Errorf("failed to persist reconciliation discrepancy: %w", err)
		}
	}
	stats.DiscrepanciesDetected += len(disc)
	stats.Discrepancies = append(stats.Discrepancies, disc...)
	return nil
}
