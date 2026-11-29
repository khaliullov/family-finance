package analytics

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/khaliullov/family-finance/internal/database"
	"github.com/khaliullov/family-finance/internal/transfermatch"
)

// Service provides read-only transaction, transfer, and financial analytics queries
// strictly scoped to the authenticated family via database.WithFamilyTx and PostgreSQL 16 FORCE RLS.
type Service struct {
	pool *pgxpool.Pool
}

// NewService constructs a read-only analytics Service using dependency injection.
func NewService(pool *pgxpool.Pool) *Service {
	return &Service{pool: pool}
}

// ListTransactions returns a keyset-paginated list of unified TransactionView records
// (bank-backed transactions + manual cash operations) ordered deterministically by
// (event_time DESC, view_id DESC) with zero N+1 queries.
func (s *Service) ListTransactions(ctx context.Context, familyID uuid.UUID, filter TransactionFilter) ([]TransactionRecord, bool, error) {
	if s.pool == nil {
		return nil, false, ErrServiceUnavailable
	}

	limit := filter.Limit
	if limit <= 0 {
		limit = DefaultListLimit
	}
	if limit > MaxListLimit {
		limit = MaxListLimit
	}
	fetchLimit := limit + 1

	var searchPattern string
	if s := strings.TrimSpace(filter.Search); s != "" {
		searchPattern = "%" + EscapeLikePattern(s) + "%"
	}

	var curTime *time.Time
	var curViewID string
	if filter.Cursor != nil {
		utc := filter.Cursor.EventTime.UTC()
		curTime = &utc
		curViewID = filter.Cursor.TieID
	}

	var records []TransactionRecord
	err := database.WithFamilyTx(ctx, s.pool, familyID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			WITH unified AS (
				SELECT
					('bt:' || bt.id::text) AS view_id,
					bt.id AS record_id,
					'bank'::text AS source,
					bt.account_id,
					a.name AS account_name,
					a.type AS account_type,
					a.currency AS account_currency,
					a.is_archived AS account_is_archived,
					bt.card_id,
					bt.account_amount_minor AS amount_minor,
					bt.account_currency AS currency,
					bt.amount_minor AS original_amount_minor,
					bt.currency AS original_currency,
					bt.booking_status,
					bt.operation_type,
					bt.transaction_time AS event_time,
					bt.posted_time,
					bt.merchant_name,
					bt.raw_description AS description,
					bt.mcc,
					bt.bank_category,
					bt.related_bank_transaction_id,
					bt.created_at,
					bt.updated_at
				FROM public.bank_transactions bt
				JOIN public.accounts a ON a.family_id = bt.family_id AND a.id = bt.account_id
				WHERE bt.family_id = $1
				  AND ($2::uuid IS NULL OR bt.account_id = $2)
				  AND ($3::uuid IS NULL OR EXISTS (
				      SELECT 1 FROM public.accounting_entries ce
				      WHERE ce.family_id = bt.family_id
				        AND ce.bank_transaction_id = bt.id
				        AND ce.category_id = $3
				  ))
				  AND ($4 = '' OR bt.booking_status = $4)
				  AND ($5 = '' OR bt.operation_type = $5)
				  AND ($6 = '' OR EXISTS (
				      SELECT 1 FROM public.accounting_entries cl
				      WHERE cl.family_id = bt.family_id
				        AND cl.bank_transaction_id = bt.id
				        AND cl.classification = $6
				  ))
				  AND ($7::timestamptz IS NULL OR bt.transaction_time >= $7)
				  AND ($8::timestamptz IS NULL OR bt.transaction_time <= $8)
				  AND ($9::bigint IS NULL OR bt.account_amount_minor >= $9)
				  AND ($10::bigint IS NULL OR bt.account_amount_minor <= $10)
				  AND ($11 = '' OR
				      COALESCE(bt.merchant_name, '') ILIKE $11 ESCAPE '\' OR
				      bt.raw_description ILIKE $11 ESCAPE '\' OR
				      EXISTS (
				          SELECT 1 FROM public.accounting_entries se
				          WHERE se.family_id = bt.family_id
				            AND se.bank_transaction_id = bt.id
				            AND COALESCE(se.user_comment, '') ILIKE $11 ESCAPE '\'
				      )
				  )
				  AND ($12::boolean OR a.is_archived = FALSE)

				UNION ALL

				SELECT
					('manual:' || e.id::text) AS view_id,
					e.id AS record_id,
					'manual'::text AS source,
					e.account_id,
					a.name AS account_name,
					a.type AS account_type,
					a.currency AS account_currency,
					a.is_archived AS account_is_archived,
					NULL::uuid AS card_id,
					e.amount_minor,
					e.currency,
					NULL::bigint AS original_amount_minor,
					NULL::varchar(3) AS original_currency,
					'posted'::varchar(30) AS booking_status,
					e.classification AS operation_type,
					e.entry_time AS event_time,
					e.entry_time AS posted_time,
					NULL::varchar(255) AS merchant_name,
					COALESCE(e.user_comment, '') AS description,
					NULL::integer AS mcc,
					NULL::varchar(100) AS bank_category,
					NULL::uuid AS related_bank_transaction_id,
					e.created_at,
					e.updated_at
				FROM public.accounting_entries e
				JOIN public.accounts a ON a.family_id = e.family_id AND a.id = e.account_id
				WHERE e.family_id = $1
				  AND e.bank_transaction_id IS NULL
				  AND ($2::uuid IS NULL OR e.account_id = $2)
				  AND ($3::uuid IS NULL OR e.category_id = $3)
				  AND ($4 = '' OR 'posted' = $4)
				  AND ($5 = '')
				  AND ($6 = '' OR e.classification = $6)
				  AND ($7::timestamptz IS NULL OR e.entry_time >= $7)
				  AND ($8::timestamptz IS NULL OR e.entry_time <= $8)
				  AND ($9::bigint IS NULL OR e.amount_minor >= $9)
				  AND ($10::bigint IS NULL OR e.amount_minor <= $10)
				  AND ($11 = '' OR COALESCE(e.user_comment, '') ILIKE $11 ESCAPE '\')
				  AND ($12::boolean OR a.is_archived = FALSE)
			)
			SELECT
				view_id, record_id, source,
				account_id, account_name, account_type, account_currency, account_is_archived,
				card_id, amount_minor, currency, original_amount_minor, original_currency,
				booking_status, operation_type, event_time, posted_time,
				merchant_name, description, mcc, bank_category, related_bank_transaction_id,
				created_at, updated_at
			FROM unified
			WHERE ($13::timestamptz IS NULL OR event_time < $13 OR (event_time = $13 AND view_id < $14))
			ORDER BY event_time DESC, view_id DESC
			LIMIT $15
		`,
			familyID,
			filter.AccountID,
			filter.CategoryID,
			filter.Status,
			filter.OperationType,
			filter.Classification,
			filter.From,
			filter.To,
			filter.MinAmountMinor,
			filter.MaxAmountMinor,
			searchPattern,
			filter.IncludeArchived,
			curTime,
			curViewID,
			fetchLimit,
		)
		if err != nil {
			return fmt.Errorf("query transactions: %w", err)
		}
		defer rows.Close()

		for rows.Next() {
			var rec TransactionRecord
			if err := rows.Scan(
				&rec.ViewID, &rec.ID, &rec.Source,
				&rec.Account.ID, &rec.Account.Name, &rec.Account.Type, &rec.Account.Currency, &rec.Account.IsArchived,
				&rec.CardID, &rec.AmountMinor, &rec.Currency, &rec.OriginalAmountMinor, &rec.OriginalCurrency,
				&rec.BookingStatus, &rec.OperationType, &rec.TransactionTime, &rec.PostedTime,
				&rec.MerchantName, &rec.Description, &rec.MCC, &rec.BankCategory, &rec.RelatedBankTransactionID,
				&rec.CreatedAt, &rec.UpdatedAt,
			); err != nil {
				return fmt.Errorf("scan transaction: %w", err)
			}
			rec.TransactionTime = rec.TransactionTime.UTC()
			if rec.PostedTime != nil {
				utc := rec.PostedTime.UTC()
				rec.PostedTime = &utc
			}
			rec.CreatedAt = rec.CreatedAt.UTC()
			rec.UpdatedAt = rec.UpdatedAt.UTC()
			records = append(records, rec)
		}
		if err := rows.Err(); err != nil {
			return err
		}

		if len(records) == 0 {
			return nil
		}

		// Trim lookahead row BEFORE batch-loading split entries so we only hydrate the returned page.
		hydrateCount := len(records)
		if hydrateCount > limit {
			hydrateCount = limit
		}
		return s.hydrateEntries(ctx, tx, familyID, records[:hydrateCount])
	})
	if err != nil {
		return nil, false, err
	}

	hasMore := len(records) > limit
	if hasMore {
		records = records[:limit]
	}
	return records, hasMore, nil
}

// GetTransactionDetail resolves a single TransactionView by "bt:<uuid>", "manual:<uuid>",
// or a raw UUID (matching bank_transactions.id or accounting_entries.id including split sibling resolution).
func (s *Service) GetTransactionDetail(ctx context.Context, familyID uuid.UUID, rawID string) (*TransactionRecord, error) {
	if s.pool == nil {
		return nil, ErrServiceUnavailable
	}

	kind := "any"
	idPart := strings.TrimSpace(rawID)
	if strings.HasPrefix(idPart, "bt:") {
		kind = "bank"
		idPart = strings.TrimPrefix(idPart, "bt:")
	} else if strings.HasPrefix(idPart, "manual:") {
		kind = "manual"
		idPart = strings.TrimPrefix(idPart, "manual:")
	}

	targetID, err := uuid.Parse(idPart)
	if err != nil || targetID == uuid.Nil {
		return nil, ErrTransactionNotFound
	}

	var result *TransactionRecord
	err = database.WithFamilyTx(ctx, s.pool, familyID, func(tx pgx.Tx) error {
		if kind == "bank" || kind == "any" {
			rec, err := s.loadBankTransactionByID(ctx, tx, familyID, targetID)
			if err == nil {
				recs := []TransactionRecord{*rec}
				if err := s.hydrateEntries(ctx, tx, familyID, recs); err != nil {
					return err
				}
				result = &recs[0]
				return nil
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			if kind == "bank" {
				return ErrTransactionNotFound
			}
		}

		// Resolve accounting_entries by ID (handles manual:<uuid> AND split entry raw UUID)
		var bankTxID *uuid.UUID
		err := tx.QueryRow(ctx, `
			SELECT bank_transaction_id
			FROM public.accounting_entries
			WHERE family_id = $1 AND id = $2
		`, familyID, targetID).Scan(&bankTxID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrTransactionNotFound
		}
		if err != nil {
			return fmt.Errorf("lookup accounting entry: %w", err)
		}

		if bankTxID != nil {
			if kind == "manual" {
				// Entry is bank-backed, not a manual cash transaction
				return ErrTransactionNotFound
			}
			rec, err := s.loadBankTransactionByID(ctx, tx, familyID, *bankTxID)
			if err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return ErrTransactionNotFound
				}
				return err
			}
			recs := []TransactionRecord{*rec}
			if err := s.hydrateEntries(ctx, tx, familyID, recs); err != nil {
				return err
			}
			result = &recs[0]
			return nil
		}

		// Manual cash entry
		rec, err := s.loadManualTransactionByID(ctx, tx, familyID, targetID)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrTransactionNotFound
			}
			return err
		}
		recs := []TransactionRecord{*rec}
		if err := s.hydrateEntries(ctx, tx, familyID, recs); err != nil {
			return err
		}
		result = &recs[0]
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func (s *Service) loadBankTransactionByID(ctx context.Context, tx pgx.Tx, familyID, bankTxID uuid.UUID) (*TransactionRecord, error) {
	var rec TransactionRecord
	err := tx.QueryRow(ctx, `
		SELECT
			('bt:' || bt.id::text) AS view_id,
			bt.id,
			'bank'::text,
			bt.account_id,
			a.name,
			a.type,
			a.currency,
			a.is_archived,
			bt.card_id,
			bt.account_amount_minor,
			bt.account_currency,
			bt.amount_minor,
			bt.currency,
			bt.booking_status,
			bt.operation_type,
			bt.transaction_time,
			bt.posted_time,
			bt.merchant_name,
			bt.raw_description,
			bt.mcc,
			bt.bank_category,
			bt.related_bank_transaction_id,
			bt.created_at,
			bt.updated_at
		FROM public.bank_transactions bt
		JOIN public.accounts a ON a.family_id = bt.family_id AND a.id = bt.account_id
		WHERE bt.family_id = $1 AND bt.id = $2
	`, familyID, bankTxID).Scan(
		&rec.ViewID, &rec.ID, &rec.Source,
		&rec.Account.ID, &rec.Account.Name, &rec.Account.Type, &rec.Account.Currency, &rec.Account.IsArchived,
		&rec.CardID, &rec.AmountMinor, &rec.Currency, &rec.OriginalAmountMinor, &rec.OriginalCurrency,
		&rec.BookingStatus, &rec.OperationType, &rec.TransactionTime, &rec.PostedTime,
		&rec.MerchantName, &rec.Description, &rec.MCC, &rec.BankCategory, &rec.RelatedBankTransactionID,
		&rec.CreatedAt, &rec.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	rec.TransactionTime = rec.TransactionTime.UTC()
	if rec.PostedTime != nil {
		utc := rec.PostedTime.UTC()
		rec.PostedTime = &utc
	}
	rec.CreatedAt = rec.CreatedAt.UTC()
	rec.UpdatedAt = rec.UpdatedAt.UTC()
	return &rec, nil
}

func (s *Service) loadManualTransactionByID(ctx context.Context, tx pgx.Tx, familyID, entryID uuid.UUID) (*TransactionRecord, error) {
	var rec TransactionRecord
	err := tx.QueryRow(ctx, `
		SELECT
			('manual:' || e.id::text) AS view_id,
			e.id,
			'manual'::text,
			e.account_id,
			a.name,
			a.type,
			a.currency,
			a.is_archived,
			e.amount_minor,
			e.currency,
			'posted'::varchar(30),
			e.classification,
			e.entry_time,
			e.entry_time,
			COALESCE(e.user_comment, ''),
			e.created_at,
			e.updated_at
		FROM public.accounting_entries e
		JOIN public.accounts a ON a.family_id = e.family_id AND a.id = e.account_id
		WHERE e.family_id = $1 AND e.id = $2 AND e.bank_transaction_id IS NULL
	`, familyID, entryID).Scan(
		&rec.ViewID, &rec.ID, &rec.Source,
		&rec.Account.ID, &rec.Account.Name, &rec.Account.Type, &rec.Account.Currency, &rec.Account.IsArchived,
		&rec.AmountMinor, &rec.Currency,
		&rec.BookingStatus, &rec.OperationType, &rec.TransactionTime, &rec.PostedTime,
		&rec.Description, &rec.CreatedAt, &rec.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	rec.TransactionTime = rec.TransactionTime.UTC()
	if rec.PostedTime != nil {
		utc := rec.PostedTime.UTC()
		rec.PostedTime = &utc
	}
	rec.CreatedAt = rec.CreatedAt.UTC()
	rec.UpdatedAt = rec.UpdatedAt.UTC()
	return &rec, nil
}

// hydrateEntries batch-loads all accounting_entries (+ safe category & transfer_match metadata)
// for a slice of TransactionRecord in a SINGLE SQL query (zero N+1).
func (s *Service) hydrateEntries(ctx context.Context, tx pgx.Tx, familyID uuid.UUID, records []TransactionRecord) error {
	if len(records) == 0 {
		return nil
	}

	var bankIDs []string
	var manualIDs []string
	for i := range records {
		records[i].Entries = make([]TransactionEntryRecord, 0, 1)
		if records[i].Source == "bank" {
			bankIDs = append(bankIDs, records[i].ID.String())
		} else {
			manualIDs = append(manualIDs, records[i].ID.String())
		}
	}

	rows, err := tx.Query(ctx, `
		SELECT
			e.id,
			e.bank_transaction_id,
			e.account_id,
			e.amount_minor,
			e.currency,
			e.classification,
			e.beneficiary_type,
			e.payer_user_id,
			e.category_id,
			c.parent_id,
			c.name,
			c.type,
			c.icon,
			c.color,
			e.category_source,
			e.categorized_by_rule_id,
			e.categorization_reason,
			e.categorized_at,
			e.transfer_match_id,
			tm.status,
			e.user_comment,
			e.is_split,
			e.is_manual,
			e.entry_time,
			e.created_at,
			e.updated_at
		FROM public.accounting_entries e
		LEFT JOIN public.categories c ON c.family_id = e.family_id AND c.id = e.category_id
		LEFT JOIN public.transfer_matches tm ON tm.family_id = e.family_id AND tm.id = e.transfer_match_id
		WHERE e.family_id = $1
		  AND (
		      (e.bank_transaction_id IS NOT NULL AND e.bank_transaction_id = ANY($2::uuid[]))
		      OR (e.bank_transaction_id IS NULL AND e.id = ANY($3::uuid[]))
		  )
		ORDER BY e.created_at ASC, e.id ASC
	`, familyID, bankIDs, manualIDs)
	if err != nil {
		return fmt.Errorf("batch load accounting entries: %w", err)
	}
	defer rows.Close()

	byBankID := make(map[uuid.UUID][]TransactionEntryRecord, len(bankIDs))
	byManualID := make(map[uuid.UUID][]TransactionEntryRecord, len(manualIDs))

	for rows.Next() {
		var (
			entry       TransactionEntryRecord
			bankTxID    *uuid.UUID
			catID       *uuid.UUID
			catParentID *uuid.UUID
			catName     *string
			catType     *string
			catIcon     *string
			catColor    *string
		)
		if err := rows.Scan(
			&entry.ID,
			&bankTxID,
			&entry.AccountID,
			&entry.AmountMinor,
			&entry.Currency,
			&entry.Classification,
			&entry.BeneficiaryType,
			&entry.PayerUserID,
			&catID,
			&catParentID,
			&catName,
			&catType,
			&catIcon,
			&catColor,
			&entry.CategorySource,
			&entry.CategorizedByRuleID,
			&entry.CategorizationReason,
			&entry.CategorizedAt,
			&entry.TransferMatchID,
			&entry.TransferMatchStatus,
			&entry.UserComment,
			&entry.IsSplit,
			&entry.IsManual,
			&entry.EntryTime,
			&entry.CreatedAt,
			&entry.UpdatedAt,
		); err != nil {
			return fmt.Errorf("scan accounting entry: %w", err)
		}
		if catID != nil && catName != nil && catType != nil {
			entry.Category = &SafeCategoryRef{
				ID:       *catID,
				ParentID: catParentID,
				Name:     *catName,
				Type:     *catType,
				Icon:     catIcon,
				Color:    catColor,
			}
		}
		entry.EntryTime = entry.EntryTime.UTC()
		entry.CreatedAt = entry.CreatedAt.UTC()
		entry.UpdatedAt = entry.UpdatedAt.UTC()
		if entry.CategorizedAt != nil {
			utc := entry.CategorizedAt.UTC()
			entry.CategorizedAt = &utc
		}

		if bankTxID != nil {
			byBankID[*bankTxID] = append(byBankID[*bankTxID], entry)
		} else {
			byManualID[entry.ID] = append(byManualID[entry.ID], entry)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}

	for i := range records {
		if records[i].Source == "bank" {
			entries := byBankID[records[i].ID]
			if entries != nil {
				records[i].Entries = entries
			}
			records[i].IsSplit = len(records[i].Entries) > 1
		} else {
			entries := byManualID[records[i].ID]
			if entries != nil {
				records[i].Entries = entries
			}
			records[i].IsSplit = false
		}
	}
	return nil
}

// ListTransfers returns keyset-paginated paired transfer_matches (zero duplicate legs) and,
// when requested via status="unmatched" or include_unmatched=true, one-sided unmatched transfers.
func (s *Service) ListTransfers(ctx context.Context, familyID uuid.UUID, filter TransferFilter) ([]TransferRecord, bool, error) {
	if s.pool == nil {
		return nil, false, ErrServiceUnavailable
	}

	limit := filter.Limit
	if limit <= 0 {
		limit = DefaultListLimit
	}
	if limit > MaxListLimit {
		limit = MaxListLimit
	}
	fetchLimit := limit + 1

	includeMatched := filter.Status != "unmatched"
	includeUnmatched := filter.Status == "unmatched" || (filter.IncludeUnmatched && filter.Status == "")
	if filter.MatchType != "" || (filter.IsCreditCardRepayment != nil && *filter.IsCreditCardRepayment) {
		// Unmatched one-sided rows have no match_type and are not confirmed credit card repayments.
		includeUnmatched = false
	}

	var curTime *time.Time
	var curKind string
	var curID *uuid.UUID
	if filter.Cursor != nil {
		utc := filter.Cursor.EventTime.UTC()
		curTime = &utc
		curKind = filter.Cursor.Kind
		if parsed, err := uuid.Parse(filter.Cursor.TieID); err == nil {
			curID = &parsed
		}
	}

	var records []TransferRecord
	err := database.WithFamilyTx(ctx, s.pool, familyID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			WITH transfer_feed AS (
				SELECT
					tm.id,
					'match'::text AS record_kind,
					tm.status::text AS status,
					tm.match_type::text AS match_type,
					tm.confidence_score::text AS confidence_score,
					tm.fee_minor,
					tm.is_credit_card_repayment,
					FALSE AS is_one_sided,
					tm.match_explanation,
					tm.matched_at AS event_time,
					tm.created_at,
					tm.updated_at,

					src.id AS src_tx_id,
					src.account_id AS src_acc_id,
					src_acc.name AS src_acc_name,
					src_acc.type AS src_acc_type,
					src_acc.currency AS src_acc_currency,
					src_acc.is_archived AS src_acc_archived,
					src.account_amount_minor AS src_amount_minor,
					src.account_currency AS src_currency,
					src.operation_type AS src_op_type,
					src.booking_status AS src_booking_status,
					src.transaction_time AS src_tx_time,
					src.posted_time AS src_posted_time,
					src.merchant_name AS src_merchant,
					src.raw_description AS src_desc,

					dst.id AS dst_tx_id,
					dst.account_id AS dst_acc_id,
					dst_acc.name AS dst_acc_name,
					dst_acc.type AS dst_acc_type,
					dst_acc.currency AS dst_acc_currency,
					dst_acc.is_archived AS dst_acc_archived,
					dst.account_amount_minor AS dst_amount_minor,
					dst.account_currency AS dst_currency,
					dst.operation_type AS dst_op_type,
					dst.booking_status AS dst_booking_status,
					dst.transaction_time AS dst_tx_time,
					dst.posted_time AS dst_posted_time,
					dst.merchant_name AS dst_merchant,
					dst.raw_description AS dst_desc
				FROM public.transfer_matches tm
				JOIN public.bank_transactions src ON src.family_id = tm.family_id AND src.id = tm.source_bank_transaction_id
				JOIN public.accounts src_acc ON src_acc.family_id = src.family_id AND src_acc.id = src.account_id
				JOIN public.bank_transactions dst ON dst.family_id = tm.family_id AND dst.id = tm.destination_bank_transaction_id
				JOIN public.accounts dst_acc ON dst_acc.family_id = dst.family_id AND dst_acc.id = dst.account_id
				WHERE $2::boolean
				  AND tm.family_id = $1
				  AND ($4 = '' OR tm.status = $4)
				  AND ($5 = '' OR tm.match_type = $5)
				  AND ($6::uuid IS NULL OR src.account_id = $6 OR dst.account_id = $6)
				  AND ($7::timestamptz IS NULL OR tm.matched_at >= $7)
				  AND ($8::timestamptz IS NULL OR tm.matched_at <= $8)
				  AND ($9::boolean IS NULL OR tm.is_credit_card_repayment = $9)

				UNION ALL

				SELECT
					bt.id,
					'unmatched'::text AS record_kind,
					'unmatched'::text AS status,
					NULL::text AS match_type,
					NULL::text AS confidence_score,
					0::bigint AS fee_minor,
					FALSE AS is_credit_card_repayment,
					TRUE AS is_one_sided,
					NULL::jsonb AS match_explanation,
					bt.transaction_time AS event_time,
					bt.created_at,
					bt.updated_at,

					CASE WHEN bt.operation_type = 'transfer_out' THEN bt.id ELSE NULL END AS src_tx_id,
					CASE WHEN bt.operation_type = 'transfer_out' THEN bt.account_id ELSE NULL END AS src_acc_id,
					CASE WHEN bt.operation_type = 'transfer_out' THEN a.name ELSE NULL END AS src_acc_name,
					CASE WHEN bt.operation_type = 'transfer_out' THEN a.type ELSE NULL END AS src_acc_type,
					CASE WHEN bt.operation_type = 'transfer_out' THEN a.currency ELSE NULL END AS src_acc_currency,
					CASE WHEN bt.operation_type = 'transfer_out' THEN a.is_archived ELSE NULL END AS src_acc_archived,
					CASE WHEN bt.operation_type = 'transfer_out' THEN bt.account_amount_minor ELSE NULL END AS src_amount_minor,
					CASE WHEN bt.operation_type = 'transfer_out' THEN bt.account_currency ELSE NULL END AS src_currency,
					CASE WHEN bt.operation_type = 'transfer_out' THEN bt.operation_type ELSE NULL END AS src_op_type,
					CASE WHEN bt.operation_type = 'transfer_out' THEN bt.booking_status ELSE NULL END AS src_booking_status,
					CASE WHEN bt.operation_type = 'transfer_out' THEN bt.transaction_time ELSE NULL END AS src_tx_time,
					CASE WHEN bt.operation_type = 'transfer_out' THEN bt.posted_time ELSE NULL END AS src_posted_time,
					CASE WHEN bt.operation_type = 'transfer_out' THEN bt.merchant_name ELSE NULL END AS src_merchant,
					CASE WHEN bt.operation_type = 'transfer_out' THEN bt.raw_description ELSE NULL END AS src_desc,

					CASE WHEN bt.operation_type = 'transfer_in' THEN bt.id ELSE NULL END AS dst_tx_id,
					CASE WHEN bt.operation_type = 'transfer_in' THEN bt.account_id ELSE NULL END AS dst_acc_id,
					CASE WHEN bt.operation_type = 'transfer_in' THEN a.name ELSE NULL END AS dst_acc_name,
					CASE WHEN bt.operation_type = 'transfer_in' THEN a.type ELSE NULL END AS dst_acc_type,
					CASE WHEN bt.operation_type = 'transfer_in' THEN a.currency ELSE NULL END AS dst_acc_currency,
					CASE WHEN bt.operation_type = 'transfer_in' THEN a.is_archived ELSE NULL END AS dst_acc_archived,
					CASE WHEN bt.operation_type = 'transfer_in' THEN bt.account_amount_minor ELSE NULL END AS dst_amount_minor,
					CASE WHEN bt.operation_type = 'transfer_in' THEN bt.account_currency ELSE NULL END AS dst_currency,
					CASE WHEN bt.operation_type = 'transfer_in' THEN bt.operation_type ELSE NULL END AS dst_op_type,
					CASE WHEN bt.operation_type = 'transfer_in' THEN bt.booking_status ELSE NULL END AS dst_booking_status,
					CASE WHEN bt.operation_type = 'transfer_in' THEN bt.transaction_time ELSE NULL END AS dst_tx_time,
					CASE WHEN bt.operation_type = 'transfer_in' THEN bt.posted_time ELSE NULL END AS dst_posted_time,
					CASE WHEN bt.operation_type = 'transfer_in' THEN bt.merchant_name ELSE NULL END AS dst_merchant,
					CASE WHEN bt.operation_type = 'transfer_in' THEN bt.raw_description ELSE NULL END AS dst_desc
				FROM public.bank_transactions bt
				JOIN public.accounts a ON a.family_id = bt.family_id AND a.id = bt.account_id
				WHERE $3::boolean
				  AND bt.family_id = $1
				  AND bt.operation_type IN ('transfer_out', 'transfer_in')
				  AND bt.booking_status <> 'cancelled'
				  AND NOT EXISTS (
				      SELECT 1 FROM public.accounting_entries ie
				      WHERE ie.family_id = bt.family_id
				        AND ie.bank_transaction_id = bt.id
				        AND ie.classification = 'income'
				  )
				  AND NOT EXISTS (
				      SELECT 1 FROM public.transfer_matches tm
				      WHERE tm.family_id = bt.family_id
				        AND tm.status IN ('auto_confirmed', 'confirmed', 'suggested')
				        AND (tm.source_bank_transaction_id = bt.id OR tm.destination_bank_transaction_id = bt.id)
				  )
				  AND ($6::uuid IS NULL OR bt.account_id = $6)
				  AND ($7::timestamptz IS NULL OR bt.transaction_time >= $7)
				  AND ($8::timestamptz IS NULL OR bt.transaction_time <= $8)
			)
			SELECT *
			FROM transfer_feed
			WHERE (
				$10::timestamptz IS NULL
				OR event_time < $10
				OR (event_time = $10 AND record_kind > $11)
				OR (event_time = $10 AND record_kind = $11 AND id < $12::uuid)
			)
			ORDER BY event_time DESC, record_kind ASC, id DESC
			LIMIT $13
		`,
			familyID,
			includeMatched,
			includeUnmatched,
			filter.Status,
			filter.MatchType,
			filter.AccountID,
			filter.From,
			filter.To,
			filter.IsCreditCardRepayment,
			curTime,
			curKind,
			curID,
			fetchLimit,
		)
		if err != nil {
			return fmt.Errorf("query transfers: %w", err)
		}
		defer rows.Close()

		for rows.Next() {
			var (
				rec       TransferRecord
				explBytes []byte

				srcTxID, srcAccID, dstTxID, dstAccID     *uuid.UUID
				srcAccName, srcAccType, srcAccCur        *string
				srcAccArch                               *bool
				srcAmt                                   *int64
				srcCur, srcOp, srcStatus, srcMerch, srcD *string
				srcTxTime, srcPosted                     *time.Time

				dstAccName, dstAccType, dstAccCur        *string
				dstAccArch                               *bool
				dstAmt                                   *int64
				dstCur, dstOp, dstStatus, dstMerch, dstD *string
				dstTxTime, dstPosted                     *time.Time
			)
			if err := rows.Scan(
				&rec.ID, &rec.RecordKind, &rec.Status, &rec.MatchType, &rec.ConfidenceScore,
				&rec.FeeMinor, &rec.IsCreditCardRepayment, &rec.IsOneSided, &explBytes,
				&rec.EventTime, &rec.CreatedAt, &rec.UpdatedAt,

				&srcTxID, &srcAccID, &srcAccName, &srcAccType, &srcAccCur, &srcAccArch,
				&srcAmt, &srcCur, &srcOp, &srcStatus, &srcTxTime, &srcPosted, &srcMerch, &srcD,

				&dstTxID, &dstAccID, &dstAccName, &dstAccType, &dstAccCur, &dstAccArch,
				&dstAmt, &dstCur, &dstOp, &dstStatus, &dstTxTime, &dstPosted, &dstMerch, &dstD,
			); err != nil {
				return fmt.Errorf("scan transfer: %w", err)
			}

			rec.EventTime = rec.EventTime.UTC()
			rec.CreatedAt = rec.CreatedAt.UTC()
			rec.UpdatedAt = rec.UpdatedAt.UTC()

			if len(explBytes) > 0 {
				var expl transfermatch.MatchExplanation
				if err := json.Unmarshal(explBytes, &expl); err == nil {
					if expl.EvidenceCodes == nil {
						expl.EvidenceCodes = make([]string, 0)
					}
					rec.Explanation = &expl
				}
			}

			if srcTxID != nil && srcAccID != nil {
				leg := &TransferLegRecord{
					BankTransactionID: *srcTxID,
					Account: SafeAccountRef{
						ID:         *srcAccID,
						Name:       derefStr(srcAccName),
						Type:       derefStr(srcAccType),
						Currency:   derefStr(srcAccCur),
						IsArchived: derefBool(srcAccArch),
					},
					AmountMinor:     derefInt64(srcAmt),
					Currency:        derefStr(srcCur),
					OperationType:   derefStr(srcOp),
					BookingStatus:   derefStr(srcStatus),
					TransactionTime: derefTimeUTC(srcTxTime),
					MerchantName:    srcMerch,
					Description:     derefStr(srcD),
				}
				if srcPosted != nil {
					utc := srcPosted.UTC()
					leg.PostedTime = &utc
				}
				rec.SourceLeg = leg
			}

			if dstTxID != nil && dstAccID != nil {
				leg := &TransferLegRecord{
					BankTransactionID: *dstTxID,
					Account: SafeAccountRef{
						ID:         *dstAccID,
						Name:       derefStr(dstAccName),
						Type:       derefStr(dstAccType),
						Currency:   derefStr(dstAccCur),
						IsArchived: derefBool(dstAccArch),
					},
					AmountMinor:     derefInt64(dstAmt),
					Currency:        derefStr(dstCur),
					OperationType:   derefStr(dstOp),
					BookingStatus:   derefStr(dstStatus),
					TransactionTime: derefTimeUTC(dstTxTime),
					MerchantName:    dstMerch,
					Description:     derefStr(dstD),
				}
				if dstPosted != nil {
					utc := dstPosted.UTC()
					leg.PostedTime = &utc
				}
				rec.DestinationLeg = leg
			}

			records = append(records, rec)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, false, err
	}

	hasMore := len(records) > limit
	if hasMore {
		records = records[:limit]
	}
	return records, hasMore, nil
}

// GetSummary computes multi-currency financial summaries reconciled with public.v_family_real_expenses.
// Currencies are NEVER merged without FX conversion; each currency is returned as an independent group.
func (s *Service) GetSummary(ctx context.Context, familyID uuid.UUID, filter AnalyticsFilter) ([]SummaryCurrencyTotals, error) {
	if s.pool == nil {
		return nil, ErrServiceUnavailable
	}

	var currentMap map[string]*SummaryCurrencyTotals
	var prevMap map[string]*SummaryCurrencyTotals
	var prevFrom, prevTo time.Time

	err := database.WithFamilyTx(ctx, s.pool, familyID, func(tx pgx.Tx) error {
		var err error
		currentMap, err = querySummaryPeriod(ctx, tx, familyID, filter.From, filter.To, filter.Currency, filter.AccountID, filter.IncludeArchived)
		if err != nil {
			return err
		}

		if filter.ComparePrevious {
			span := filter.To.Sub(filter.From)
			// Subtract 1 microsecond (PostgreSQL TIMESTAMPTZ resolution) so a transaction landing
			// exactly on filter.From is never double-counted in both periods.
			prevTo = filter.From.UTC().Truncate(time.Microsecond).Add(-time.Microsecond)
			prevFrom = prevTo.Add(-span)
			prevMap, err = querySummaryPeriod(ctx, tx, familyID, prevFrom, prevTo, filter.Currency, filter.AccountID, filter.IncludeArchived)
			if err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	// Merge currency keys if comparison requested so currencies present only in prior period still appear cleanly.
	currencySet := make(map[string]struct{}, len(currentMap))
	for c := range currentMap {
		currencySet[c] = struct{}{}
	}
	for c := range prevMap {
		currencySet[c] = struct{}{}
	}

	currencies := make([]string, 0, len(currencySet))
	for c := range currencySet {
		currencies = append(currencies, c)
	}
	sort.Strings(currencies)

	out := make([]SummaryCurrencyTotals, 0, len(currencies))
	for _, curr := range currencies {
		item := currentMap[curr]
		if item == nil {
			item = &SummaryCurrencyTotals{Currency: curr}
		}
		net, err := SafeAddInt64(item.TotalIncomeMinor, item.TotalExpenseMinor)
		if err != nil {
			return nil, err
		}
		item.NetCashflowMinor = net

		if filter.ComparePrevious {
			prev := prevMap[curr]
			if prev == nil {
				prev = &SummaryCurrencyTotals{Currency: curr}
			}
			prevNet, err := SafeAddInt64(prev.TotalIncomeMinor, prev.TotalExpenseMinor)
			if err != nil {
				return nil, err
			}
			incDelta, err := SafeAddInt64(item.TotalIncomeMinor, -prev.TotalIncomeMinor)
			if err != nil {
				return nil, err
			}
			expDelta, err := SafeAddInt64(item.TotalExpenseMinor, -prev.TotalExpenseMinor)
			if err != nil {
				return nil, err
			}
			netDelta, err := SafeAddInt64(item.NetCashflowMinor, -prevNet)
			if err != nil {
				return nil, err
			}
			item.Comparison = &PeriodComparison{
				From:                  prevFrom.UTC(),
				To:                    prevTo.UTC(),
				TotalIncomeMinor:      prev.TotalIncomeMinor,
				TotalExpenseMinor:     prev.TotalExpenseMinor,
				NetCashflowMinor:      prevNet,
				IncomeDeltaMinor:      incDelta,
				ExpenseDeltaMinor:     expDelta,
				NetCashflowDeltaMinor: netDelta,
				TransactionCount:      prev.TransactionCount,
				EntryCount:            prev.EntryCount,
			}
		}
		out = append(out, *item)
	}
	return out, nil
}

func querySummaryPeriod(
	ctx context.Context,
	tx pgx.Tx,
	familyID uuid.UUID,
	from, to time.Time,
	currency string,
	accountID *uuid.UUID,
	includeArchived bool,
) (map[string]*SummaryCurrencyTotals, error) {
	rows, err := tx.Query(ctx, `
		SELECT
			e.currency,
			COALESCE(SUM(e.amount_minor) FILTER (
				WHERE (bt.booking_status IS NULL OR bt.booking_status = 'posted')
				  AND (tm.id IS NULL OR tm.status NOT IN ('auto_confirmed', 'confirmed'))
				  AND e.classification = 'income'
			), 0)::bigint AS total_income_minor,
			COALESCE(SUM(e.amount_minor) FILTER (
				WHERE (bt.booking_status IS NULL OR bt.booking_status = 'posted')
				  AND (tm.id IS NULL OR tm.status NOT IN ('auto_confirmed', 'confirmed'))
				  AND e.classification = 'expense'
			), 0)::bigint AS total_expense_minor,
			COUNT(DISTINCT COALESCE(e.bank_transaction_id, e.id)) FILTER (
				WHERE (bt.booking_status IS NULL OR bt.booking_status = 'posted')
				  AND (tm.id IS NULL OR tm.status NOT IN ('auto_confirmed', 'confirmed'))
				  AND e.classification IN ('income', 'expense')
			)::bigint AS transaction_count,
			COUNT(*) FILTER (
				WHERE (bt.booking_status IS NULL OR bt.booking_status = 'posted')
				  AND (tm.id IS NULL OR tm.status NOT IN ('auto_confirmed', 'confirmed'))
				  AND e.classification IN ('income', 'expense')
			)::bigint AS entry_count,
			COALESCE(SUM(ABS(e.amount_minor)) FILTER (
				WHERE (bt.booking_status IS NULL OR bt.booking_status = 'posted')
				  AND tm.id IS NOT NULL
				  AND tm.status IN ('auto_confirmed', 'confirmed')
				  AND tm.source_bank_transaction_id = e.bank_transaction_id
			), 0)::bigint AS confirmed_transfer_out_minor,
			COUNT(DISTINCT tm.id) FILTER (
				WHERE (bt.booking_status IS NULL OR bt.booking_status = 'posted')
				  AND tm.id IS NOT NULL
				  AND tm.status IN ('auto_confirmed', 'confirmed')
			)::bigint AS confirmed_transfer_count,
			COUNT(DISTINCT bt.id) FILTER (
				WHERE bt.booking_status = 'pending'
			)::bigint AS pending_excluded_count
		FROM public.accounting_entries e
		JOIN public.accounts a ON a.family_id = e.family_id AND a.id = e.account_id
		LEFT JOIN public.bank_transactions bt ON bt.family_id = e.family_id AND bt.id = e.bank_transaction_id
		LEFT JOIN public.transfer_matches tm ON tm.family_id = e.family_id AND tm.id = e.transfer_match_id
		WHERE e.family_id = $1
		  AND e.entry_time >= $2
		  AND e.entry_time <= $3
		  AND ($4 = '' OR e.currency = $4)
		  AND ($5::uuid IS NULL OR e.account_id = $5)
		  AND ($6::boolean OR a.is_archived = FALSE)
		GROUP BY e.currency
		ORDER BY e.currency ASC
	`, familyID, from.UTC(), to.UTC(), currency, accountID, includeArchived)
	if err != nil {
		return nil, fmt.Errorf("query summary analytics: %w", err)
	}
	defer rows.Close()

	res := make(map[string]*SummaryCurrencyTotals)
	for rows.Next() {
		var row SummaryCurrencyTotals
		if err := rows.Scan(
			&row.Currency,
			&row.TotalIncomeMinor,
			&row.TotalExpenseMinor,
			&row.TransactionCount,
			&row.EntryCount,
			&row.ConfirmedTransferOutMinor,
			&row.ConfirmedTransferCount,
			&row.PendingExcludedCount,
		); err != nil {
			return nil, fmt.Errorf("scan summary analytics: %w", err)
		}
		cp := row
		res[row.Currency] = &cp
	}
	return res, rows.Err()
}

// GetCashflow returns deterministic UTC time-series cashflow buckets grouped per currency.
func (s *Service) GetCashflow(ctx context.Context, familyID uuid.UUID, filter AnalyticsFilter) ([]CashflowCurrencySeries, error) {
	if s.pool == nil {
		return nil, ErrServiceUnavailable
	}
	gran := filter.Granularity
	if !gran.IsValid() {
		gran = GranularityMonth
	}

	byCurrency := make(map[string]*CashflowCurrencySeries)
	err := database.WithFamilyTx(ctx, s.pool, familyID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT
				e.currency,
				(date_trunc($7, e.entry_time AT TIME ZONE 'UTC') AT TIME ZONE 'UTC') AS bucket_start,
				COALESCE(SUM(e.amount_minor) FILTER (WHERE e.classification = 'income'), 0)::bigint AS income_minor,
				COALESCE(SUM(e.amount_minor) FILTER (WHERE e.classification = 'expense'), 0)::bigint AS expense_minor,
				COUNT(DISTINCT COALESCE(e.bank_transaction_id, e.id))::bigint AS transaction_count,
				COUNT(*)::bigint AS entry_count
			FROM public.accounting_entries e
			JOIN public.accounts a ON a.family_id = e.family_id AND a.id = e.account_id
			LEFT JOIN public.bank_transactions bt ON bt.family_id = e.family_id AND bt.id = e.bank_transaction_id
			LEFT JOIN public.transfer_matches tm ON tm.family_id = e.family_id AND tm.id = e.transfer_match_id
			WHERE e.family_id = $1
			  AND e.entry_time >= $2
			  AND e.entry_time <= $3
			  AND ($4 = '' OR e.currency = $4)
			  AND ($5::uuid IS NULL OR e.account_id = $5)
			  AND ($6::boolean OR a.is_archived = FALSE)
			  AND (bt.booking_status IS NULL OR bt.booking_status = 'posted')
			  AND (tm.id IS NULL OR tm.status NOT IN ('auto_confirmed', 'confirmed'))
			  AND e.classification IN ('income', 'expense')
			GROUP BY e.currency, bucket_start
			ORDER BY e.currency ASC, bucket_start ASC
		`, familyID, filter.From.UTC(), filter.To.UTC(), filter.Currency, filter.AccountID, filter.IncludeArchived, string(gran))
		if err != nil {
			return fmt.Errorf("query cashflow analytics: %w", err)
		}
		defer rows.Close()

		for rows.Next() {
			var curr string
			var b CashflowBucketPoint
			if err := rows.Scan(&curr, &b.BucketStart, &b.IncomeMinor, &b.ExpenseMinor, &b.TransactionCount, &b.EntryCount); err != nil {
				return fmt.Errorf("scan cashflow bucket: %w", err)
			}
			b.BucketStart = b.BucketStart.UTC()
			b.BucketEnd = nextBucketBoundary(b.BucketStart, gran)
			net, err := SafeAddInt64(b.IncomeMinor, b.ExpenseMinor)
			if err != nil {
				return err
			}
			b.NetCashflowMinor = net

			series, ok := byCurrency[curr]
			if !ok {
				series = &CashflowCurrencySeries{Currency: curr}
				byCurrency[curr] = series
			}
			series.TotalIncomeMinor, err = SafeAddInt64(series.TotalIncomeMinor, b.IncomeMinor)
			if err != nil {
				return err
			}
			series.TotalExpenseMinor, err = SafeAddInt64(series.TotalExpenseMinor, b.ExpenseMinor)
			if err != nil {
				return err
			}
			series.NetCashflowMinor, err = SafeAddInt64(series.TotalIncomeMinor, series.TotalExpenseMinor)
			if err != nil {
				return err
			}
			series.Buckets = append(series.Buckets, b)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}

	currencies := make([]string, 0, len(byCurrency))
	for c := range byCurrency {
		currencies = append(currencies, c)
	}
	sort.Strings(currencies)

	out := make([]CashflowCurrencySeries, 0, len(currencies))
	for _, c := range currencies {
		out = append(out, *byCurrency[c])
	}
	return out, nil
}

func nextBucketBoundary(start time.Time, gran Granularity) time.Time {
	utc := start.UTC()
	switch gran {
	case GranularityDay:
		return utc.AddDate(0, 0, 1)
	case GranularityWeek:
		return utc.AddDate(0, 0, 7)
	default:
		return utc.AddDate(0, 1, 0)
	}
}

// GetCategoryBreakdown returns leaf-category (plus explicit Uncategorized) totals grouped by currency
// and classification ('expense' / 'income'), preventing parent/child double-counting and calculating
// deterministic zero-float percentage shares.
func (s *Service) GetCategoryBreakdown(ctx context.Context, familyID uuid.UUID, filter AnalyticsFilter) ([]CategoryBreakdownCurrencyGroup, error) {
	if s.pool == nil {
		return nil, ErrServiceUnavailable
	}

	byCurrency := make(map[string]*CategoryBreakdownCurrencyGroup)
	err := database.WithFamilyTx(ctx, s.pool, familyID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT
				e.currency,
				e.classification,
				e.category_id,
				c.parent_id,
				c.name,
				c.icon,
				c.color,
				COALESCE(SUM(e.amount_minor), 0)::bigint AS total_amount_minor,
				COUNT(DISTINCT COALESCE(e.bank_transaction_id, e.id))::bigint AS transaction_count,
				COUNT(*)::bigint AS entry_count
			FROM public.accounting_entries e
			JOIN public.accounts a ON a.family_id = e.family_id AND a.id = e.account_id
			LEFT JOIN public.bank_transactions bt ON bt.family_id = e.family_id AND bt.id = e.bank_transaction_id
			LEFT JOIN public.transfer_matches tm ON tm.family_id = e.family_id AND tm.id = e.transfer_match_id
			LEFT JOIN public.categories c ON c.family_id = e.family_id AND c.id = e.category_id
			WHERE e.family_id = $1
			  AND e.entry_time >= $2
			  AND e.entry_time <= $3
			  AND ($4 = '' OR e.currency = $4)
			  AND ($5::uuid IS NULL OR e.account_id = $5)
			  AND ($6::boolean OR a.is_archived = FALSE)
			  AND (bt.booking_status IS NULL OR bt.booking_status = 'posted')
			  AND (tm.id IS NULL OR tm.status NOT IN ('auto_confirmed', 'confirmed'))
			  AND (
			      ($7 = '' AND e.classification IN ('expense', 'income'))
			      OR ($7 <> '' AND e.classification = $7)
			  )
			GROUP BY e.currency, e.classification, e.category_id, c.parent_id, c.name, c.icon, c.color
			ORDER BY e.currency ASC, e.classification ASC, ABS(COALESCE(SUM(e.amount_minor), 0)) DESC, COALESCE(c.name, 'Uncategorized') ASC
		`, familyID, filter.From.UTC(), filter.To.UTC(), filter.Currency, filter.AccountID, filter.IncludeArchived, filter.Classification)
		if err != nil {
			return fmt.Errorf("query category breakdown: %w", err)
		}
		defer rows.Close()

		for rows.Next() {
			var (
				curr    string
				catName *string
				item    CategoryBreakdownItem
			)
			if err := rows.Scan(
				&curr,
				&item.Classification,
				&item.CategoryID,
				&item.ParentCategoryID,
				&catName,
				&item.CategoryIcon,
				&item.CategoryColor,
				&item.TotalAmountMinor,
				&item.TransactionCount,
				&item.EntryCount,
			); err != nil {
				return fmt.Errorf("scan category breakdown: %w", err)
			}
			if item.CategoryID == nil || catName == nil {
				item.IsUncategorized = true
				item.CategoryName = "Uncategorized"
			} else {
				item.CategoryName = *catName
			}

			grp, ok := byCurrency[curr]
			if !ok {
				grp = &CategoryBreakdownCurrencyGroup{
					Currency: curr,
					Expenses: make([]CategoryBreakdownItem, 0),
					Income:   make([]CategoryBreakdownItem, 0),
				}
				byCurrency[curr] = grp
			}

			if item.Classification == "expense" {
				grp.TotalExpenseMinor, err = SafeAddInt64(grp.TotalExpenseMinor, item.TotalAmountMinor)
				if err != nil {
					return err
				}
				grp.Expenses = append(grp.Expenses, item)
			} else {
				grp.TotalIncomeMinor, err = SafeAddInt64(grp.TotalIncomeMinor, item.TotalAmountMinor)
				if err != nil {
					return err
				}
				grp.Income = append(grp.Income, item)
			}
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}

	currencies := make([]string, 0, len(byCurrency))
	for c := range byCurrency {
		currencies = append(currencies, c)
	}
	sort.Strings(currencies)

	out := make([]CategoryBreakdownCurrencyGroup, 0, len(currencies))
	for _, c := range currencies {
		grp := byCurrency[c]
		for i := range grp.Expenses {
			bps, pct := ComputeShareBps(grp.Expenses[i].TotalAmountMinor, grp.TotalExpenseMinor)
			grp.Expenses[i].ShareBps = bps
			grp.Expenses[i].SharePercent = pct
		}
		for i := range grp.Income {
			bps, pct := ComputeShareBps(grp.Income[i].TotalAmountMinor, grp.TotalIncomeMinor)
			grp.Income[i].ShareBps = bps
			grp.Income[i].SharePercent = pct
		}
		out = append(out, *grp)
	}
	return out, nil
}

// GetAccountAggregates returns per-account period cashflow movement strictly separated from
// current epistemic account balances, plus per-currency totals (zero cross-currency summing).
func (s *Service) GetAccountAggregates(ctx context.Context, familyID uuid.UUID, filter AnalyticsFilter) ([]AccountAggregateRecord, []AccountCurrencySummary, error) {
	if s.pool == nil {
		return nil, nil, ErrServiceUnavailable
	}

	var accounts []AccountAggregateRecord
	currSummaryMap := make(map[string]*AccountCurrencySummary)

	err := database.WithFamilyTx(ctx, s.pool, familyID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT
				a.id,
				a.name,
				a.type,
				a.currency,
				a.is_archived,
				a.current_balance_minor,
				a.debt_balance_minor,
				a.balance_updated_at,
				a.balance_source,
				COALESCE(SUM(e.amount_minor) FILTER (
					WHERE e.id IS NOT NULL
					  AND (bt.booking_status IS NULL OR bt.booking_status = 'posted')
					  AND (tm.id IS NULL OR tm.status NOT IN ('auto_confirmed', 'confirmed'))
					  AND e.classification = 'income'
				), 0)::bigint AS period_income_minor,
				COALESCE(SUM(e.amount_minor) FILTER (
					WHERE e.id IS NOT NULL
					  AND (bt.booking_status IS NULL OR bt.booking_status = 'posted')
					  AND (tm.id IS NULL OR tm.status NOT IN ('auto_confirmed', 'confirmed'))
					  AND e.classification = 'expense'
				), 0)::bigint AS period_expense_minor,
				COALESCE(SUM(e.amount_minor) FILTER (
					WHERE e.id IS NOT NULL
					  AND (bt.booking_status IS NULL OR bt.booking_status = 'posted')
					  AND ((tm.id IS NOT NULL AND tm.status IN ('auto_confirmed', 'confirmed')) OR e.classification IN ('transfer', 'debt_repayment'))
					  AND e.amount_minor > 0
				), 0)::bigint AS period_transfer_in_minor,
				COALESCE(SUM(e.amount_minor) FILTER (
					WHERE e.id IS NOT NULL
					  AND (bt.booking_status IS NULL OR bt.booking_status = 'posted')
					  AND ((tm.id IS NOT NULL AND tm.status IN ('auto_confirmed', 'confirmed')) OR e.classification IN ('transfer', 'debt_repayment'))
					  AND e.amount_minor < 0
				), 0)::bigint AS period_transfer_out_minor,
				COUNT(DISTINCT COALESCE(e.bank_transaction_id, e.id)) FILTER (
					WHERE e.id IS NOT NULL
					  AND (bt.booking_status IS NULL OR bt.booking_status = 'posted')
					  AND (tm.id IS NULL OR tm.status NOT IN ('auto_confirmed', 'confirmed'))
					  AND e.classification IN ('income', 'expense')
				)::bigint AS transaction_count,
				COUNT(e.id) FILTER (
					WHERE e.id IS NOT NULL
					  AND (bt.booking_status IS NULL OR bt.booking_status = 'posted')
					  AND (tm.id IS NULL OR tm.status NOT IN ('auto_confirmed', 'confirmed'))
					  AND e.classification IN ('income', 'expense')
				)::bigint AS entry_count
			FROM public.accounts a
			LEFT JOIN public.accounting_entries e
				ON e.family_id = a.family_id
				AND e.account_id = a.id
				AND e.entry_time >= $2
				AND e.entry_time <= $3
			LEFT JOIN public.bank_transactions bt
				ON bt.family_id = e.family_id
				AND bt.id = e.bank_transaction_id
			LEFT JOIN public.transfer_matches tm
				ON tm.family_id = e.family_id
				AND tm.id = e.transfer_match_id
			WHERE a.family_id = $1
			  AND ($4 = '' OR a.currency = $4)
			  AND ($5::uuid IS NULL OR a.id = $5)
			  AND ($6::boolean OR a.is_archived = FALSE)
			GROUP BY a.id, a.name, a.type, a.currency, a.is_archived,
			         a.current_balance_minor, a.debt_balance_minor, a.balance_updated_at, a.balance_source
			ORDER BY a.currency ASC, a.name ASC, a.id ASC
		`, familyID, filter.From.UTC(), filter.To.UTC(), filter.Currency, filter.AccountID, filter.IncludeArchived)
		if err != nil {
			return fmt.Errorf("query account aggregates: %w", err)
		}
		defer rows.Close()

		for rows.Next() {
			var rec AccountAggregateRecord
			if err := rows.Scan(
				&rec.Account.ID,
				&rec.Account.Name,
				&rec.Account.Type,
				&rec.Account.Currency,
				&rec.Account.IsArchived,
				&rec.CurrentBalanceMinor,
				&rec.DebtBalanceMinor,
				&rec.BalanceUpdatedAt,
				&rec.BalanceSource,
				&rec.PeriodIncomeMinor,
				&rec.PeriodExpenseMinor,
				&rec.PeriodTransferIn,
				&rec.PeriodTransferOut,
				&rec.TransactionCount,
				&rec.EntryCount,
			); err != nil {
				return fmt.Errorf("scan account aggregate: %w", err)
			}
			if rec.BalanceUpdatedAt != nil {
				utc := rec.BalanceUpdatedAt.UTC()
				rec.BalanceUpdatedAt = &utc
			}
			net, err := SafeAddInt64(rec.PeriodIncomeMinor, rec.PeriodExpenseMinor)
			if err != nil {
				return err
			}
			rec.PeriodNetMovement = net

			if rec.CurrentBalanceMinor != nil {
				rec.CurrentBalanceState = "known"
			} else {
				rec.CurrentBalanceState = "unknown"
			}
			if rec.DebtBalanceMinor != nil {
				rec.DebtBalanceState = "known"
			} else {
				rec.DebtBalanceState = "unknown"
			}

			cs, ok := currSummaryMap[rec.Account.Currency]
			if !ok {
				cs = &AccountCurrencySummary{Currency: rec.Account.Currency}
				currSummaryMap[rec.Account.Currency] = cs
			}
			cs.AccountCount++
			cs.PeriodIncomeMinor, err = SafeAddInt64(cs.PeriodIncomeMinor, rec.PeriodIncomeMinor)
			if err != nil {
				return err
			}
			cs.PeriodExpenseMinor, err = SafeAddInt64(cs.PeriodExpenseMinor, rec.PeriodExpenseMinor)
			if err != nil {
				return err
			}
			cs.PeriodNetMovement, err = SafeAddInt64(cs.PeriodIncomeMinor, cs.PeriodExpenseMinor)
			if err != nil {
				return err
			}

			// Reconciles with public.v_family_balance_summary asset/debt formula
			if rec.Account.Type == "credit_card" {
				if rec.DebtBalanceMinor != nil {
					cs.KnownDebtMinor, err = SafeAddInt64(cs.KnownDebtMinor, *rec.DebtBalanceMinor)
					if err != nil {
						return err
					}
					cs.KnownNetWorthMinor, err = SafeAddInt64(cs.KnownNetWorthMinor, -(*rec.DebtBalanceMinor))
					if err != nil {
						return err
					}
				} else {
					cs.UnknownBalanceCount++
				}
			} else {
				if rec.CurrentBalanceMinor != nil {
					cs.KnownAssetsMinor, err = SafeAddInt64(cs.KnownAssetsMinor, *rec.CurrentBalanceMinor)
					if err != nil {
						return err
					}
					cs.KnownNetWorthMinor, err = SafeAddInt64(cs.KnownNetWorthMinor, *rec.CurrentBalanceMinor)
					if err != nil {
						return err
					}
				} else {
					cs.UnknownBalanceCount++
				}
			}

			accounts = append(accounts, rec)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, nil, err
	}

	currencies := make([]string, 0, len(currSummaryMap))
	for c := range currSummaryMap {
		currencies = append(currencies, c)
	}
	sort.Strings(currencies)
	summaries := make([]AccountCurrencySummary, 0, len(currencies))
	for _, c := range currencies {
		summaries = append(summaries, *currSummaryMap[c])
	}
	return accounts, summaries, nil
}

func derefStr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func derefBool(p *bool) bool {
	if p == nil {
		return false
	}
	return *p
}

func derefInt64(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

func derefTimeUTC(p *time.Time) time.Time {
	if p == nil {
		return time.Time{}
	}
	return p.UTC()
}
