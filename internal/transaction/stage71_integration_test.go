package transaction

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/khaliullov/family-finance/internal/connector"
	"github.com/khaliullov/family-finance/internal/connector/tbank"
	"github.com/khaliullov/family-finance/internal/connector/tbank/personal"
	"github.com/khaliullov/family-finance/internal/crypto"
	"github.com/khaliullov/family-finance/internal/database"
	"github.com/khaliullov/family-finance/internal/domain"
)

func amtRUB(minor int64) connector.CurrencyAmount {
	return connector.CurrencyAmount{MinorUnits: minor, Currency: "RUB"}
}

func TestStage71_ProviderResolution_TBankPersonalAndLegacyTBank_EndToEnd(t *testing.T) {
	appPool := getAppPool(t)
	defer appPool.Close()
	workerPool := getWorkerPool(t)
	defer workerPool.Close()

	ctx := context.Background()

	accountsFixture, err := os.ReadFile(filepath.Join("..", "connector", "tbank", "personal", "testdata", "accounts_light_ib.json"))
	if err != nil {
		t.Fatal(err)
	}
	opsFixture, err := os.ReadFile(filepath.Join("..", "connector", "tbank", "personal", "testdata", "operations_timeline.json"))
	if err != nil {
		t.Fatal(err)
	}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/common/v1/accounts_light_ib":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(accountsFixture)
		case "/mybank/api/operations/timeline/public/legacy/v1/operations":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(opsFixture)
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	cryptoKey, err := crypto.GenerateRandomKey()
	if err != nil {
		t.Fatal(err)
	}
	tbankConn, err := tbank.NewPersonalConnector(
		tbank.WithCryptoKey(cryptoKey),
		tbank.WithBaseURL(ts.URL),
	)
	if err != nil {
		t.Fatal(err)
	}
	if tbankConn.ProviderCode() != tbank.ProviderCodePersonal {
		t.Fatalf("expected canonical ProviderCode %q, got %q", tbank.ProviderCodePersonal, tbankConn.ProviderCode())
	}

	registry := connector.NewRegistry()
	registry.Register(tbankConn)

	svc := NewService(workerPool, registry)
	validator := NewValidator(workerPool, registry, cryptoKey)

	for _, persistedProvider := range []string{"tbank_personal", "tbank"} {
		t.Run("provider_"+persistedProvider, func(t *testing.T) {
			familyID, _, connID := setupTenantFixture(t, persistedProvider)

			session := personal.NewSession(familyID, connID, []*http.Cookie{
				{Name: "sessionid", Value: "valid_personal_session_" + persistedProvider},
			}, 24*time.Hour)
			ciphertext, err := session.Encrypt(cryptoKey)
			if err != nil {
				t.Fatal(err)
			}

			// First set connected to test Validator as family_worker
			err = database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
				_, err := tx.Exec(ctx, `
					UPDATE public.bank_connections
					SET encrypted_credentials = $1,
					    status = 'connected',
					    last_validated_at = NULL,
					    last_validation_status = NULL,
					    last_validation_report_id = NULL,
					    updated_at = NOW()
					WHERE family_id = $2 AND id = $3
				`, ciphertext, familyID, connID)
				return err
			})
			if err != nil {
				t.Fatalf("prepare connected state: %v", err)
			}

			report, err := validator.ValidateConnection(ctx, familyID, connID)
			if err != nil {
				t.Fatalf("ValidateConnection as family_worker failed for %q: %v", persistedProvider, err)
			}
			if report.OverallResult != ValidationResultPassed {
				t.Fatalf("expected passed validation report for %q, got %s (errors: %+v)", persistedProvider, report.OverallResult, report.Errors)
			}

			// Verify Validator persisted summary columns on bank_connections and did NOT mutate provider column
			err = database.WithFamilyTx(ctx, workerPool, familyID, func(tx pgx.Tx) error {
				var dbProvider, dbStatus string
				var valStatus *string
				var valAt *time.Time
				var valReportID *uuid.UUID
				if err := tx.QueryRow(ctx, `
					SELECT provider, status, last_validation_status, last_validated_at, last_validation_report_id
					FROM public.bank_connections
					WHERE family_id = $1 AND id = $2
				`, familyID, connID).Scan(&dbProvider, &dbStatus, &valStatus, &valAt, &valReportID); err != nil {
					return err
				}
				if dbProvider != persistedProvider {
					t.Errorf("persisted provider mutated: got %q, want %q", dbProvider, persistedProvider)
				}
				if dbStatus != ConnectionStateValidationPassed {
					t.Errorf("status = %q, want %q", dbStatus, ConnectionStateValidationPassed)
				}
				if valStatus == nil || *valStatus != "passed" {
					t.Errorf("last_validation_status = %v, want passed", valStatus)
				}
				if valAt == nil || valReportID == nil || *valReportID != report.ID {
					t.Errorf("missing validation timestamp/report link: valAt=%v valReportID=%v report.ID=%s", valAt, valReportID, report.ID)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}

			// Restore active state and execute Service.SyncConnection as family_worker
			err = database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
				_, err := tx.Exec(ctx, `
					UPDATE public.bank_connections
					SET status = 'active',
					    updated_at = NOW()
					WHERE family_id = $1 AND id = $2
				`, familyID, connID)
				return err
			})
			if err != nil {
				t.Fatal(err)
			}

			stats, err := svc.SyncConnection(ctx, familyID, connID, SyncOptions{LookbackDays: 30})
			if err != nil {
				t.Fatalf("SyncConnection failed for %q: %v", persistedProvider, err)
			}
			if stats.TransactionsIngested != 4 {
				t.Fatalf("TransactionsIngested = %d, want 4", stats.TransactionsIngested)
			}

			// Confirm DB provider column stays intact after sync
			var postSyncProvider string
			_ = database.WithFamilyTx(ctx, workerPool, familyID, func(tx pgx.Tx) error {
				return tx.QueryRow(ctx, `SELECT provider FROM public.bank_connections WHERE family_id = $1 AND id = $2`, familyID, connID).Scan(&postSyncProvider)
			})
			if postSyncProvider != persistedProvider {
				t.Fatalf("post-sync provider = %q, want %q", postSyncProvider, persistedProvider)
			}
		})
	}
}

func TestStage71_IngestBatch_CancelledAndOperationTypeClassification_PG16(t *testing.T) {
	appPool := getAppPool(t)
	defer appPool.Close()
	workerPool := getWorkerPool(t)
	defer workerPool.Close()

	ctx := context.Background()
	familyID, ownerUserID, connID := setupTenantFixture(t, "tbank_personal")

	accountID := uuid.New()
	err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO public.accounts (id, family_id, owner_user_id, external_id, name, type, currency)
			VALUES ($1, $2, $3, 'acc_optype_01', 'OpType Checking', 'checking', 'RUB')
		`, accountID, familyID, ownerUserID)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}

	baseTime := time.Date(2026, 4, 10, 12, 0, 0, 0, time.UTC)
	accountMap := map[string]uuid.UUID{"acc_optype_01": accountID}
	cardMap := map[string]uuid.UUID{}

	batch := []connector.CanonicalBankTransaction{
		{
			ExternalID:        "op_cancelled_unmatched",
			AccountExternalID: "acc_optype_01",
			Amount:            amtRUB(-50000),
			AccountAmount:     amtRUB(-50000),
			OperationType:     "purchase",
			BookingStatus:     "cancelled",
			TransactionTime:   baseTime,
			RawDescription:    "Cancelled Order",
		},
		{
			ExternalID:        "op_transfer_out",
			AccountExternalID: "acc_optype_01",
			Amount:            amtRUB(-100000),
			AccountAmount:     amtRUB(-100000),
			OperationType:     "transfer_out",
			BookingStatus:     "posted",
			TransactionTime:   baseTime.Add(1 * time.Minute),
			RawDescription:    "SBP Transfer Out",
		},
		{
			ExternalID:        "op_transfer_in",
			AccountExternalID: "acc_optype_01",
			Amount:            amtRUB(100000),
			AccountAmount:     amtRUB(100000),
			OperationType:     "transfer_in",
			BookingStatus:     "posted",
			TransactionTime:   baseTime.Add(2 * time.Minute),
			RawDescription:    "Salary Transfer In",
		},
		{
			ExternalID:        "op_card_check",
			AccountExternalID: "acc_optype_01",
			Amount:            amtRUB(0),
			AccountAmount:     amtRUB(0),
			OperationType:     "card_check",
			BookingStatus:     "posted",
			TransactionTime:   baseTime.Add(3 * time.Minute),
			RawDescription:    "Apple Pay Card Verify",
		},
		{
			ExternalID:        "op_purchase",
			AccountExternalID: "acc_optype_01",
			Amount:            amtRUB(-25000),
			AccountAmount:     amtRUB(-25000),
			OperationType:     "purchase",
			BookingStatus:     "posted",
			TransactionTime:   baseTime.Add(4 * time.Minute),
			RawDescription:    "Grocery Store",
		},
		{
			ExternalID:        "op_refund",
			AccountExternalID: "acc_optype_01",
			Amount:            amtRUB(15000),
			AccountAmount:     amtRUB(15000),
			OperationType:     "refund",
			BookingStatus:     "posted",
			TransactionTime:   baseTime.Add(5 * time.Minute),
			RawDescription:    "Store Refund",
		},
	}

	err = database.WithFamilyTx(ctx, workerPool, familyID, func(tx pgx.Tx) error {
		stats, err := IngestBatch(ctx, tx, familyID, &connID, nil, batch, accountMap, cardMap, ownerUserID)
		if err != nil {
			return err
		}
		if stats.TransactionsIngested != len(batch) {
			t.Fatalf("expected %d ingested, got %+v", len(batch), stats)
		}

		// Re-run identical batch -> zero duplicates, cancelled never reappears
		stats2, err := IngestBatch(ctx, tx, familyID, &connID, nil, batch, accountMap, cardMap, ownerUserID)
		if err != nil {
			return err
		}
		if stats2.TransactionsIngested != 0 || stats2.TransactionsSkipped != len(batch) {
			t.Fatalf("re-sync expected 0 ingested / %d skipped, got %+v", len(batch), stats2)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("IngestBatch test failed: %v", err)
	}

	// Verify DB classifications & ledger exclusion invariants
	expected := map[string]struct {
		status string
		class  string
	}{
		"op_cancelled_unmatched": {"cancelled", "excluded"},
		"op_transfer_out":        {"posted", "transfer"},
		"op_transfer_in":         {"posted", "transfer"},
		"op_card_check":          {"posted", "excluded"},
		"op_purchase":            {"posted", "expense"},
		"op_refund":              {"posted", "income"},
	}

	err = database.WithFamilyTx(ctx, workerPool, familyID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT bt.external_id, bt.booking_status, ae.classification
			FROM public.bank_transactions bt
			JOIN public.accounting_entries ae ON ae.bank_transaction_id = bt.id AND ae.family_id = bt.family_id
			WHERE bt.family_id = $1 AND bt.account_id = $2
		`, familyID, accountID)
		if err != nil {
			return err
		}
		defer rows.Close()

		seen := 0
		for rows.Next() {
			var extID, status, class string
			if err := rows.Scan(&extID, &status, &class); err != nil {
				return err
			}
			exp, ok := expected[extID]
			if !ok {
				t.Fatalf("unexpected external_id %q", extID)
			}
			if status != exp.status || class != exp.class {
				t.Errorf("%s: got (status=%q, class=%q), want (%q, %q)", extID, status, class, exp.status, exp.class)
			}
			seen++
		}
		if seen != len(expected) {
			t.Fatalf("seen %d rows, want %d", seen, len(expected))
		}

		// Verify active expense & income sums exclude cancelled, transfer, and card_check
		var expenseTotal, incomeTotal int64
		if err := tx.QueryRow(ctx, `
			SELECT
			  COALESCE(SUM(ae.amount_minor) FILTER (WHERE ae.classification = 'expense' AND bt.booking_status != 'cancelled'), 0),
			  COALESCE(SUM(ae.amount_minor) FILTER (WHERE ae.classification = 'income' AND bt.booking_status != 'cancelled'), 0)
			FROM public.accounting_entries ae
			JOIN public.bank_transactions bt ON bt.id = ae.bank_transaction_id AND bt.family_id = ae.family_id
			WHERE ae.family_id = $1
		`, familyID).Scan(&expenseTotal, &incomeTotal); err != nil {
			return err
		}
		if expenseTotal != -25000 {
			t.Errorf("active expenseTotal = %d, want -25000 (cancelled and transfer_out excluded)", expenseTotal)
		}
		if incomeTotal != 15000 {
			t.Errorf("active incomeTotal = %d, want 15000 (transfer_in excluded)", incomeTotal)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestStage71_IngestBatch_CrossSourceDedup_EdgeCases_PG16(t *testing.T) {
	appPool := getAppPool(t)
	defer appPool.Close()
	workerPool := getWorkerPool(t)
	defer workerPool.Close()

	ctx := context.Background()
	familyID, ownerUserID, connID := setupTenantFixture(t, "tbank_personal")

	accA, accB := uuid.New(), uuid.New()
	err := database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO public.accounts (id, family_id, owner_user_id, external_id, name, type, currency)
			VALUES
			  ($1, $3, $4, 'acc_csv_a', 'Checking A', 'checking', 'RUB'),
			  ($2, $3, $4, 'acc_csv_b', 'Checking B', 'checking', 'RUB')
		`, accA, accB, familyID, ownerUserID)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}

	accountMap := map[string]uuid.UUID{"acc_csv_a": accA, "acc_csv_b": accB}
	cardMap := map[string]uuid.UUID{}

	msk := time.FixedZone("MSK", 3*3600)
	tCoffeeMSK := time.Date(2026, 4, 15, 10, 20, 30, 0, msk) // 07:20:30 UTC
	tCoffeeUTCms := time.Date(2026, 4, 15, 7, 20, 30, 456000000, time.UTC)
	tCoffeeSettled := time.Date(2026, 4, 16, 8, 0, 0, 0, time.UTC)

	tHold1 := time.Date(2026, 4, 14, 12, 0, 0, 0, time.UTC)
	tHoldAmb1 := time.Date(2026, 4, 13, 10, 0, 0, 0, time.UTC)
	tHoldAmb2 := time.Date(2026, 4, 13, 14, 0, 0, 0, time.UTC)

	// Seed CSV-originated rows (external_id = NULL) directly using canonical domain fingerprints
	insertCSVRow := func(tx pgx.Tx, acc uuid.UUID, status string, txTime time.Time, amt int64, desc string) uuid.UUID {
		btID := uuid.New()
		var posted *time.Time
		if status == "posted" {
			tt := txTime.UTC()
			posted = &tt
		}
		fp := domain.ComputeCrossSourceFingerprint(acc, status, posted, txTime, amt, "RUB", desc)
		var maxSeq int
		_ = tx.QueryRow(ctx, `SELECT COALESCE(MAX(fingerprint_sequence), 0) FROM public.bank_transactions WHERE family_id=$1 AND account_id=$2 AND fingerprint_hash=$3`, familyID, acc, fp).Scan(&maxSeq)
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.bank_transactions (
				id, family_id, account_id, external_id, fingerprint_hash, fingerprint_sequence,
				amount_minor, currency, account_amount_minor, account_currency,
				booking_status, operation_type, transaction_time, posted_time, raw_description
			) VALUES ($1,$2,$3,NULL,$4,$5,$6,'RUB',$6,'RUB',$7,'purchase',$8,$9,$10)
		`, btID, familyID, acc, fp, maxSeq+1, amt, status, txTime.UTC(), posted, desc); err != nil {
			t.Fatalf("insert CSV seed row: %v", err)
		}
		class := domain.ClassifyBankEntryAccounting(status, "purchase", amt)
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.accounting_entries (
				id, family_id, bank_transaction_id, account_id, amount_minor, currency, classification,
				payer_user_id, beneficiary_type, entry_time, is_split, is_manual
			) VALUES (gen_random_uuid(),$1,$2,$3,$4,'RUB',$5,$6,'household',$7,FALSE,FALSE)
		`, familyID, btID, acc, amt, class, ownerUserID, txTime.UTC()); err != nil {
			t.Fatalf("insert CSV accounting entry: %v", err)
		}
		aliasType := "initial_posted"
		if status == "pending" {
			aliasType = "initial_pending"
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.bank_transaction_fingerprint_aliases (family_id, account_id, bank_transaction_id, fingerprint_hash, alias_type)
			VALUES ($1,$2,$3,$4,$5)
		`, familyID, acc, btID, fp, aliasType); err != nil {
			t.Fatalf("insert CSV alias: %v", err)
		}
		return btID
	}

	var holdPendingID uuid.UUID
	err = database.WithFamilyTx(ctx, appPool, familyID, func(tx pgx.Tx) error {
		// 2 identical CSV purchases on accA with CSV " - Сообщение"
		insertCSVRow(tx, accA, "posted", tCoffeeMSK, -35000, "Coffee Spot - Bonus")
		insertCSVRow(tx, accA, "posted", tCoffeeMSK, -35000, "Coffee Spot - Bonus")
		// 1 pending hold on accA expecting online settlement
		holdPendingID = insertCSVRow(tx, accA, "pending", tHold1, -45000, "Hotel Deposit")
		// 2 distinct-timestamp holds expecting ambiguous fail-closed detection
		insertCSVRow(tx, accA, "pending", tHoldAmb1, -60000, "Taxi Co")
		insertCSVRow(tx, accA, "pending", tHoldAmb2, -60000, "Taxi Co")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	// Online batch sends:
	// - 3 identical Coffee Spot purchases on accA -> 2 skip against CSV rows, 1 inserts!
	// - 1 refund +35000 Coffee Spot on accA -> opposite sign, MUST insert!
	// - 1 Coffee Spot purchase on accB -> cross-account isolation, MUST insert!
	// - 1 posted settlement for Hotel Deposit (+1 day settledTime, clean desc) -> updates holdPendingID!
	// - 1 posted settlement for ambiguous Taxi Co (-60000) -> must fail closed into reconciliation_discrepancies!
	onlineBatch := []connector.CanonicalBankTransaction{
		{
			ExternalID: "op_coffee_1", AccountExternalID: "acc_csv_a",
			Amount: amtRUB(-35000), AccountAmount: amtRUB(-35000),
			OperationType: "purchase", BookingStatus: "posted",
			TransactionTime: tCoffeeUTCms, SettledTime: &tCoffeeSettled, RawDescription: "Coffee Spot",
		},
		{
			ExternalID: "op_coffee_2", AccountExternalID: "acc_csv_a",
			Amount: amtRUB(-35000), AccountAmount: amtRUB(-35000),
			OperationType: "purchase", BookingStatus: "posted",
			TransactionTime: tCoffeeUTCms, SettledTime: &tCoffeeSettled, RawDescription: "Coffee Spot",
		},
		{
			ExternalID: "op_coffee_3", AccountExternalID: "acc_csv_a",
			Amount: amtRUB(-35000), AccountAmount: amtRUB(-35000),
			OperationType: "purchase", BookingStatus: "posted",
			TransactionTime: tCoffeeUTCms, SettledTime: &tCoffeeSettled, RawDescription: "Coffee Spot",
		},
		{
			ExternalID: "op_coffee_refund", AccountExternalID: "acc_csv_a",
			Amount: amtRUB(35000), AccountAmount: amtRUB(35000),
			OperationType: "refund", BookingStatus: "posted",
			TransactionTime: tCoffeeUTCms, SettledTime: &tCoffeeSettled, RawDescription: "Coffee Spot",
		},
		{
			ExternalID: "op_coffee_acc_b", AccountExternalID: "acc_csv_b",
			Amount: amtRUB(-35000), AccountAmount: amtRUB(-35000),
			OperationType: "purchase", BookingStatus: "posted",
			TransactionTime: tCoffeeUTCms, SettledTime: &tCoffeeSettled, RawDescription: "Coffee Spot",
		},
		{
			ExternalID: "op_hotel_settled", AccountExternalID: "acc_csv_a",
			Amount: amtRUB(-45000), AccountAmount: amtRUB(-45000),
			OperationType: "purchase", BookingStatus: "posted",
			TransactionTime: tHold1, SettledTime: func() *time.Time { t := tHold1.Add(24 * time.Hour); return &t }(),
			RawDescription: "Hotel Deposit",
		},
		{
			ExternalID: "op_taxi_ambiguous", AccountExternalID: "acc_csv_a",
			Amount: amtRUB(-60000), AccountAmount: amtRUB(-60000),
			OperationType: "purchase", BookingStatus: "posted",
			TransactionTime: tHoldAmb2.Add(6 * time.Hour),
			RawDescription:  "Taxi Co",
		},
	}

	err = database.WithFamilyTx(ctx, workerPool, familyID, func(tx pgx.Tx) error {
		stats, err := IngestBatch(ctx, tx, familyID, &connID, nil, onlineBatch, accountMap, cardMap, ownerUserID)
		if err != nil {
			return err
		}
		if stats.TransactionsIngested != 3 {
			t.Errorf("TransactionsIngested = %d, want 3 (op_coffee_3, op_coffee_refund, op_coffee_acc_b)", stats.TransactionsIngested)
		}
		if stats.TransactionsUpdated != 1 {
			t.Errorf("TransactionsUpdated = %d, want 1 (Hotel Deposit settled)", stats.TransactionsUpdated)
		}
		if stats.TransactionsSkipped != 3 {
			t.Errorf("TransactionsSkipped = %d, want 3 (2 Coffee dedup + 1 ambiguous fail-closed)", stats.TransactionsSkipped)
		}
		if stats.DiscrepanciesDetected != 1 {
			t.Errorf("DiscrepanciesDetected = %d, want 1 (ambiguous Taxi Co holds)", stats.DiscrepanciesDetected)
		}

		// Re-run the exact same online batch -> must be completely idempotent (0 new inserts/updates!)
		stats2, err := IngestBatch(ctx, tx, familyID, &connID, nil, onlineBatch, accountMap, cardMap, ownerUserID)
		if err != nil {
			return err
		}
		if stats2.TransactionsIngested != 0 || stats2.TransactionsUpdated != 0 {
			t.Errorf("2nd online sync must be idempotent, got ingested=%d updated=%d", stats2.TransactionsIngested, stats2.TransactionsUpdated)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	// Verify final DB state for settled hold & ambiguous holds
	err = database.WithFamilyTx(ctx, workerPool, familyID, func(tx pgx.Tx) error {
		var status string
		var extID *string
		if err := tx.QueryRow(ctx, `SELECT booking_status, external_id FROM public.bank_transactions WHERE family_id=$1 AND id=$2`, familyID, holdPendingID).Scan(&status, &extID); err != nil {
			return err
		}
		if status != "posted" || extID == nil || *extID != "op_hotel_settled" {
			t.Fatalf("expected holdPendingID settled with extID op_hotel_settled, got status=%q extID=%v", status, extID)
		}

		var taxiPostedCount int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM public.bank_transactions WHERE family_id=$1 AND account_id=$2 AND raw_description='Taxi Co' AND booking_status='posted'`, familyID, accA).Scan(&taxiPostedCount); err != nil {
			return err
		}
		if taxiPostedCount != 0 {
			t.Fatalf("ambiguous pending holds must remain pending and not create posted duplicates, got %d", taxiPostedCount)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
