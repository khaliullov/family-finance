package statement

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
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
	"github.com/khaliullov/family-finance/internal/transaction"
)

func TestStage71_PromoteBatch_CardResolution_PG16(t *testing.T) {
	ctx := context.Background()
	appPool := getAppPool(t)
	defer appPool.Close()

	familyID, userID, accountA := setupStatementTenantFixture(t)

	accountB := uuid.New()
	cardUniqueA := uuid.New()
	cardAmbA1 := uuid.New()
	cardAmbA2 := uuid.New()
	cardOtherB := uuid.New()

	err := database.WithFamilyUserTx(ctx, appPool, familyID, userID, func(tx pgx.Tx) error {
		now := time.Now().UTC()
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.accounts (id, family_id, owner_user_id, name, type, currency, current_balance_minor, balance_source, balance_updated_at)
			VALUES ($1, $2, $3, 'Secondary Checking', 'checking', 'RUB', 0, 'manual_initial', $4)
		`, accountB, familyID, userID, now); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO public.cards (id, family_id, account_id, owner_user_id, external_id, masked_pan, display_name, payment_system, is_primary, status)
			VALUES
			  ($1, $5, $6, $8, 'ext_c_1234', '*1234', 'Main Card', 'MIR', TRUE, 'ACTIVE'),
			  ($2, $5, $6, $8, 'ext_c_amb1', '*4444', 'Dup Card 1', 'VISA', FALSE, 'ACTIVE'),
			  ($3, $5, $6, $8, 'ext_c_amb2', '****4444', 'Dup Card 2', 'MASTERCARD', FALSE, 'ACTIVE'),
			  ($4, $5, $7, $8, 'ext_c_other_7777', '*7777', 'Account B Card', 'MIR', TRUE, 'ACTIVE')
		`, cardUniqueA, cardAmbA1, cardAmbA2, cardOtherB, familyID, accountA, accountB, userID)
		return err
	})
	if err != nil {
		t.Fatalf("failed to seed accounts/cards: %v", err)
	}

	reg := NewParserRegistry()
	reg.Register(NewTBankCSVParser())
	svc := NewService(appPool, testCryptoKey, reg)

	csvContent := strings.Join([]string{
		`"Имя счёта";"Дата операции";"Дата платежа";"Номер карты";"Статус";"Сумма операции";"Валюта операции";"Сумма платежа";"Валюта платежа";"Кэшбэк";"Категория";"MCC";"Описание";"Бонусы (включая кэшбэк)";"Округление на инвесткопилку";"Сумма операции с округлением"`,
		`"Primary Checking";"15.04.2026 10:00:00";"15.04.2026";"*1234";"OK";"-100.00";"RUB";"-100.00";"RUB";"0";"Супермаркеты";"5411";"Shop Unique Card";"0";"0";"100.00"`,
		`"Primary Checking";"15.04.2026 10:05:00";"15.04.2026";"*9999";"OK";"-200.00";"RUB";"-200.00";"RUB";"0";"Супермаркеты";"5411";"Shop Unmatched Card";"0";"0";"200.00"`,
		`"Primary Checking";"15.04.2026 10:10:00";"15.04.2026";"*4444";"OK";"-300.00";"RUB";"-300.00";"RUB";"0";"Супермаркеты";"5411";"Shop Ambiguous Card";"0";"0";"300.00"`,
		`"Primary Checking";"15.04.2026 10:15:00";"15.04.2026";"*7777";"OK";"-400.00";"RUB";"-400.00";"RUB";"0";"Супермаркеты";"5411";"Shop Other Account Card";"0";"0";"400.00"`,
		`"Primary Checking";"15.04.2026 10:20:00";"15.04.2026";"";"OK";"-500.00";"RUB";"-500.00";"RUB";"0";"Супермаркеты";"5411";"Shop No Card Mask";"0";"0";"500.00"`,
	}, "\n")

	batch, err := svc.UploadAndStage(ctx, familyID, userID, accountA, "cards.csv", bytes.NewReader([]byte(csvContent)), int64(len(csvContent)), nil)
	if err != nil {
		t.Fatalf("UploadAndStage failed: %v", err)
	}
	if _, err := svc.ApproveBatch(ctx, familyID, userID, batch.ID, ApproveBatchRequest{}); err != nil {
		t.Fatalf("ApproveBatch failed: %v", err)
	}
	res, err := svc.PromoteBatch(ctx, familyID, userID, batch.ID)
	if err != nil || res.TransactionsCommitted != 5 {
		t.Fatalf("PromoteBatch failed: res=%+v err=%v", res, err)
	}

	err = database.WithFamilyUserTx(ctx, appPool, familyID, userID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT raw_description, card_id, card_mask
			FROM public.bank_transactions
			WHERE family_id = $1 AND account_id = $2
		`, familyID, accountA)
		if err != nil {
			return err
		}
		defer rows.Close()

		got := make(map[string]struct {
			cardID *uuid.UUID
			mask   *string
		})
		for rows.Next() {
			var desc string
			var cid *uuid.UUID
			var mask *string
			if err := rows.Scan(&desc, &cid, &mask); err != nil {
				return err
			}
			got[desc] = struct {
				cardID *uuid.UUID
				mask   *string
			}{cid, mask}
		}
		if g := got["Shop Unique Card"]; g.cardID == nil || *g.cardID != cardUniqueA || g.mask == nil || *g.mask != "*1234" {
			t.Errorf("Shop Unique Card: got card_id=%v mask=%v, want (%s, *1234)", g.cardID, g.mask, cardUniqueA)
		}
		if g := got["Shop Unmatched Card"]; g.cardID != nil || g.mask == nil || *g.mask != "*9999" {
			t.Errorf("Shop Unmatched Card: got card_id=%v mask=%v, want (nil, *9999)", g.cardID, g.mask)
		}
		if g := got["Shop Ambiguous Card"]; g.cardID != nil || g.mask == nil || *g.mask != "*4444" {
			t.Errorf("Shop Ambiguous Card (must stay nil when >1 cards share suffix): got card_id=%v mask=%v", g.cardID, g.mask)
		}
		if g := got["Shop Other Account Card"]; g.cardID != nil || g.mask == nil || *g.mask != "*7777" {
			t.Errorf("Shop Other Account Card (account isolation): got card_id=%v mask=%v", g.cardID, g.mask)
		}
		if g := got["Shop No Card Mask"]; g.cardID != nil || g.mask != nil {
			t.Errorf("Shop No Card Mask: got card_id=%v mask=%v, want (nil, nil)", g.cardID, g.mask)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestStage71_SizeLimit10MiB_Boundaries(t *testing.T) {
	gotParserCap := MaxTBankCSVInputSize
	gotDomainCap := domain.MaxStatementUploadBytes
	if gotParserCap != gotDomainCap || gotParserCap != 10*1024*1024 {
		t.Fatalf("size limit mismatch: MaxTBankCSVInputSize=%d domain.MaxStatementUploadBytes=%d", gotParserCap, gotDomainCap)
	}

	mux, _, jwtMgr := setupTestRouter(t)
	familyID, userID, accountID := setupStatementTenantFixture(t)
	token, _, err := jwtMgr.GenerateToken(userID, familyID, "size@example.com", "owner")
	if err != nil {
		t.Fatal(err)
	}

	header := `"Имя счёта";"Дата операции";"Дата платежа";"Номер карты";"Статус";"Сумма операции";"Валюта операции";"Сумма платежа";"Валюта платежа";"Кэшбэк";"Категория";"MCC";"Описание";"Сообщение"` + "\n"
	msgPad := strings.Repeat("S", 2000)
	line := `"Primary Checking";"15.04.2026 10:00:00";"15.04.2026";"*1234";"OK";"-100.00";"RUB";"-100.00";"RUB";"0";"Супермаркеты";"5411";"Shop";"` + msgPad + `"` + "\n"
	extraRowPrefix := `"Primary Checking";"15.04.2026 10:01:00";"15.04.2026";"*1234";"OK";"-10.00";"RUB";"-10.00";"RUB";"0";"Супермаркеты";"5411";"Item";"`
	tailSuffix := `"`

	buildCSVOfExactBytes := func(targetSize int) []byte {
		var buf bytes.Buffer
		buf.WriteString(header)
		for buf.Len()+len(line)+len(extraRowPrefix)+10 < targetSize {
			buf.WriteString(line)
		}
		rem := targetSize - buf.Len()
		padLen := rem - len(extraRowPrefix) - len(tailSuffix)
		buf.WriteString(extraRowPrefix)
		buf.WriteString(strings.Repeat("x", padLen))
		buf.WriteString(tailSuffix)
		return buf.Bytes()
	}

	csvMinus1 := buildCSVOfExactBytes(domain.MaxStatementUploadBytes - 1)
	csvExact := buildCSVOfExactBytes(domain.MaxStatementUploadBytes)
	csvPlus1 := buildCSVOfExactBytes(domain.MaxStatementUploadBytes + 1)
	if len(csvMinus1) != domain.MaxStatementUploadBytes-1 || len(csvExact) != domain.MaxStatementUploadBytes || len(csvPlus1) != domain.MaxStatementUploadBytes+1 {
		t.Fatalf("unexpected generated sizes: %d, %d, %d", len(csvMinus1), len(csvExact), len(csvPlus1))
	}

	t.Run("10MiB_minus_1_accepted", func(t *testing.T) {
		req, err := createMultipartRequest("/api/v1/imports", map[string]string{"account_id": accountID.String()}, "m1.csv", csvMinus1)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("expected 201 for 10MiB-1 CSV, got %d: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("10MiB_exact_accepted", func(t *testing.T) {
		req, err := createMultipartRequest("/api/v1/imports", map[string]string{"account_id": accountID.String()}, "exact.csv", csvExact)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("expected 201 for exact 10MiB CSV, got %d: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("10MiB_plus_1_rejected_413_and_parser", func(t *testing.T) {
		req, err := createMultipartRequest("/api/v1/imports", map[string]string{"account_id": accountID.String()}, "over.csv", csvPlus1)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("expected 413 Request Entity Too Large for 10MiB+1 CSV, got %d: %s", rec.Code, rec.Body.String())
		}

		p := NewTBankCSVParser()
		if _, err := p.Parse(context.Background(), bytes.NewReader(csvPlus1), "RUB"); err == nil {
			t.Fatal("expected TBankCSVParser.Parse to reject 10MiB+1 input")
		}

		// Verify PostgreSQL statement_documents CHECK constraint matches 10 MiB = 10485760 bytes
		appPool := getAppPool(t)
		defer appPool.Close()
		err = database.WithFamilyUserTx(context.Background(), appPool, familyID, userID, func(tx pgx.Tx) error {
			_, err := tx.Exec(context.Background(), `
				INSERT INTO public.statement_documents (
					id, family_id, uploaded_by_user_id, original_filename, file_size_bytes, content_hash, mime_type, encrypted_content
				) VALUES (
					gen_random_uuid(), $1, $2, 'db_over.csv', $3, repeat('a', 64), 'text/csv', E'\\x01'
				)
			`, familyID, userID, int64(domain.MaxStatementUploadBytes+1))
			return err
		})
		if err == nil {
			t.Fatal("expected PostgreSQL CHECK constraint violation for file_size_bytes = 10MiB+1")
		}
	})
}

func TestStage71_EndToEnd_OnlineAndCSV_BidirectionalInteroperability_PG16(t *testing.T) {
	ctx := context.Background()
	appPool := getAppPool(t)
	defer appPool.Close()
	workerPool := getWorkerPool(t)
	defer workerPool.Close()

	cryptoKey, err := crypto.GenerateRandomKey()
	if err != nil {
		t.Fatal(err)
	}

	csvReg := NewParserRegistry()
	csvReg.Register(NewTBankCSVParser())
	stmtSvc := NewService(appPool, testCryptoKey, csvReg)

	// Direction 1: Online -> CSV
	// Online API returns ms UTC operationTime + different debitingTime + "Coffee House"
	// CSV has MSK whole-second time + "Coffee House - Cashback 5%" + no external ID
	t.Run("Online_then_CSV", func(t *testing.T) {
		familyID, userID, connID := uuid.New(), uuid.New(), uuid.New()
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/api/common/v1/accounts_light_ib":
				_, _ = w.Write([]byte(`{
					"resultCode": "OK",
					"payload": [{
						"id": "acc_bidir_1",
						"name": "T-Bank Black",
						"accountType": "Current",
						"status": "ACTIVE",
						"moneyAmount": {"value": "50000.00", "currency": {"code": 643, "name": "RUB", "strCode": "RUB"}}
					}]
				}`))
			case "/mybank/api/operations/timeline/public/legacy/v1/operations":
				// 2026-04-20T10:15:30.456+03:00 = 1776669330456 ms; debitingTime = 2026-04-21T08:00:00Z = 1776758400000 ms
				_, _ = w.Write([]byte(`{
					"resultCode": "OK",
					"payload": [{
						"id": "op_bidir_online_1",
						"account": "acc_bidir_1",
						"amount": {"value": "-350.00", "currency": {"code": 643, "name": "RUB", "strCode": "RUB"}},
						"accountAmount": {"value": "-350.00", "currency": {"code": 643, "name": "RUB", "strCode": "RUB"}},
						"operationTime": {"milliseconds": 1776669330456},
						"debitingTime": {"milliseconds": 1776758400000},
						"status": "OK",
						"type": "Debit",
						"description": "Coffee House"
					}]
				}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer ts.Close()

		tbankConn, err := tbank.NewPersonalConnector(tbank.WithCryptoKey(cryptoKey), tbank.WithBaseURL(ts.URL))
		if err != nil {
			t.Fatal(err)
		}
		reg := connector.NewRegistry()
		reg.Register(tbankConn)
		txSvc := transaction.NewService(workerPool, reg)

		// Seed family & tbank_personal connection
		err = database.WithFamilyUserTx(ctx, appPool, familyID, userID, func(tx pgx.Tx) error {
			email := fmt.Sprintf("bidir1-%s@example.com", uuid.New().String()[:8])
			if _, err := tx.Exec(ctx, `INSERT INTO public.users (id, email, password_hash, first_name, last_name, is_active) VALUES ($1,$2,'hash','A','B',TRUE)`, userID, email); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO public.families (id, name, default_currency) VALUES ($1,'Bidir1','RUB')`, familyID); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO public.family_members (id, family_id, user_id, role) VALUES (gen_random_uuid(),$1,$2,'owner')`, familyID, userID); err != nil {
				return err
			}
			sess := personal.NewSession(familyID, connID, []*http.Cookie{{Name: "sessionid", Value: "sess_1"}}, 24*time.Hour)
			ct, err := sess.Encrypt(cryptoKey)
			if err != nil {
				return err
			}
			repID := uuid.New()
			hash := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
			if _, err := tx.Exec(ctx, `
				INSERT INTO public.bank_connections (
					id, family_id, authorized_by_user_id, provider, name, status,
					encrypted_credentials, last_authenticated_at, last_validated_at, last_validation_status,
					last_validation_report_id, session_version, credential_hash, initial_import_completed_at
				) VALUES ($1,$2,$3,'tbank_personal','TB','active',$4,NOW(),NOW(),'passed',$5,1,$6,NOW())
			`, connID, familyID, userID, ct, repID, hash); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO public.bank_validation_reports (
					id, family_id, bank_connection_id, session_version, credential_hash, overall_result, started_at, finished_at, duration_ms, report_payload
				) VALUES ($1,$2,$3,1,$4,'passed',NOW(),NOW(),10,'{}'::jsonb)
			`, repID, familyID, connID, hash); err != nil {
				return err
			}
			_, err = tx.Exec(ctx, `
				INSERT INTO public.bank_initial_import_approvals (
					id, family_id, bank_connection_id, approved_by_user_id, validation_report_id, session_version, credential_hash, approved_at, consumed_at
				) VALUES (gen_random_uuid(),$1,$2,$3,$4,1,$5,NOW(),NOW())
			`, familyID, connID, userID, repID, hash)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}

		syncStats, err := txSvc.SyncConnection(ctx, familyID, connID, transaction.SyncOptions{LookbackDays: 30})
		if err != nil || syncStats.TransactionsIngested != 1 {
			t.Fatalf("Online SyncConnection failed: stats=%+v err=%v", syncStats, err)
		}

		var accountID uuid.UUID
		_ = database.WithFamilyUserTx(ctx, appPool, familyID, userID, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT id FROM public.accounts WHERE family_id=$1 AND external_id='acc_bidir_1'`, familyID).Scan(&accountID)
		})

		// Now upload overlapping T-Bank CSV with MSK timestamp & appended " - Сообщение"
		csvOverlap := strings.Join([]string{
			`"Имя счёта";"Дата операции";"Дата платежа";"Номер карты";"Статус";"Сумма операции";"Валюта операции";"Сумма платежа";"Валюта платежа";"Кэшбэк";"Категория";"MCC";"Описание";"Сообщение"`,
			`"T-Bank Black";"20.04.2026 10:15:30";"21.04.2026";"*1234";"OK";"-350.00";"RUB";"-350.00";"RUB";"0";"Рестораны";"5814";"Coffee House";"Cashback 5%"`,
		}, "\n")

		batch, err := stmtSvc.UploadAndStage(ctx, familyID, userID, accountID, "overlap.csv", bytes.NewReader([]byte(csvOverlap)), int64(len(csvOverlap)), nil)
		if err != nil {
			t.Fatalf("UploadAndStage overlap failed: %v", err)
		}
		prev, err := stmtSvc.GetImportPreview(ctx, familyID, batch.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(prev.Rows) != 1 || prev.Rows[0].DuplicateStatus != DuplicateStatusConfirmed || prev.Rows[0].ResolutionAction != ResolutionActionSkipDuplicate {
			t.Fatalf("expected Online->CSV overlap row to be confirmed_duplicate/skip_duplicate, got %+v", prev.Rows)
		}
		if _, err := stmtSvc.ApproveBatch(ctx, familyID, userID, batch.ID, ApproveBatchRequest{}); err != nil {
			t.Fatal(err)
		}
		promRes, err := stmtSvc.PromoteBatch(ctx, familyID, userID, batch.ID)
		if err != nil || promRes.TransactionsCommitted != 0 || promRes.TransactionsSkipped != 1 {
			t.Fatalf("expected 0 committed and 1 skipped on Online->CSV overlap, got res=%+v err=%v", promRes, err)
		}
	})

	// Direction 2: CSV -> Online
	// Upload & promote T-Bank CSV FIRST, then SyncConnection with overlapping Online operations
	t.Run("CSV_then_Online", func(t *testing.T) {
		familyID, userID, connID := uuid.New(), uuid.New(), uuid.New()
		accountID := uuid.New()

		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/api/common/v1/accounts_light_ib":
				_, _ = w.Write([]byte(`{
					"resultCode": "OK",
					"payload": [{
						"id": "acc_bidir_2",
						"name": "T-Bank Black",
						"accountType": "Current",
						"status": "ACTIVE",
						"moneyAmount": {"value": "50000.00", "currency": {"code": 643, "name": "RUB", "strCode": "RUB"}}
					}]
				}`))
			case "/mybank/api/operations/timeline/public/legacy/v1/operations":
				// Same instant 2026-04-20T10:15:30.456+03:00 as CSV 20.04.2026 10:15:30 MSK + new op
				_, _ = w.Write([]byte(`{
					"resultCode": "OK",
					"payload": [
						{
							"id": "op_bidir_2_overlap",
							"account": "acc_bidir_2",
							"amount": {"value": "-720.00", "currency": {"code": 643, "name": "RUB", "strCode": "RUB"}},
							"accountAmount": {"value": "-720.00", "currency": {"code": 643, "name": "RUB", "strCode": "RUB"}},
							"operationTime": {"milliseconds": 1776669330456},
							"debitingTime": {"milliseconds": 1776758400000},
							"status": "OK",
							"type": "Debit",
							"description": "Rigla Pharmacy"
						},
						{
							"id": "op_bidir_2_new",
							"account": "acc_bidir_2",
							"amount": {"value": "-150.00", "currency": {"code": 643, "name": "RUB", "strCode": "RUB"}},
							"accountAmount": {"value": "-150.00", "currency": {"code": 643, "name": "RUB", "strCode": "RUB"}},
							"operationTime": {"milliseconds": 1776670000000},
							"debitingTime": {"milliseconds": 1776758400000},
							"status": "OK",
							"type": "Debit",
							"description": "Bakery Fresh"
						}
					]
				}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer ts.Close()

		tbankConn, err := tbank.NewPersonalConnector(tbank.WithCryptoKey(cryptoKey), tbank.WithBaseURL(ts.URL))
		if err != nil {
			t.Fatal(err)
		}
		reg := connector.NewRegistry()
		reg.Register(tbankConn)
		txSvc := transaction.NewService(workerPool, reg)

		err = database.WithFamilyUserTx(ctx, appPool, familyID, userID, func(tx pgx.Tx) error {
			email := fmt.Sprintf("bidir2-%s@example.com", uuid.New().String()[:8])
			if _, err := tx.Exec(ctx, `INSERT INTO public.users (id, email, password_hash, first_name, last_name, is_active) VALUES ($1,$2,'hash','A','B',TRUE)`, userID, email); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO public.families (id, name, default_currency) VALUES ($1,'Bidir2','RUB')`, familyID); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO public.family_members (id, family_id, user_id, role) VALUES (gen_random_uuid(),$1,$2,'owner')`, familyID, userID); err != nil {
				return err
			}
			sess := personal.NewSession(familyID, connID, []*http.Cookie{{Name: "sessionid", Value: "sess_2"}}, 24*time.Hour)
			ct, err := sess.Encrypt(cryptoKey)
			if err != nil {
				return err
			}
			repID := uuid.New()
			hash := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
			if _, err := tx.Exec(ctx, `
				INSERT INTO public.bank_connections (
					id, family_id, authorized_by_user_id, provider, name, status,
					encrypted_credentials, last_authenticated_at, last_validated_at, last_validation_status,
					last_validation_report_id, session_version, credential_hash, initial_import_completed_at
				) VALUES ($1,$2,$3,'tbank_personal','TB','active',$4,NOW(),NOW(),'passed',$5,1,$6,NOW())
			`, connID, familyID, userID, ct, repID, hash); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO public.bank_validation_reports (
					id, family_id, bank_connection_id, session_version, credential_hash, overall_result, started_at, finished_at, duration_ms, report_payload
				) VALUES ($1,$2,$3,1,$4,'passed',NOW(),NOW(),10,'{}'::jsonb)
			`, repID, familyID, connID, hash); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO public.bank_initial_import_approvals (
					id, family_id, bank_connection_id, approved_by_user_id, validation_report_id, session_version, credential_hash, approved_at, consumed_at
				) VALUES (gen_random_uuid(),$1,$2,$3,$4,1,$5,NOW(),NOW())
			`, familyID, connID, userID, repID, hash); err != nil {
				return err
			}
			_, err = tx.Exec(ctx, `
				INSERT INTO public.accounts (id, family_id, owner_user_id, bank_connection_id, external_id, name, type, currency, current_balance_minor, balance_source, balance_updated_at)
				VALUES ($1,$2,$3,$4,'acc_bidir_2','T-Bank Black','checking','RUB',5000000,'manual_initial',NOW())
			`, accountID, familyID, userID, connID)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}

		// Step 1: CSV imports "-720.00 Rigla Pharmacy - Receipt 42"
		csvFirst := strings.Join([]string{
			`"Имя счёта";"Дата операции";"Дата платежа";"Номер карты";"Статус";"Сумма операции";"Валюта операции";"Сумма платежа";"Валюта платежа";"Кэшбэк";"Категория";"MCC";"Описание";"Сообщение"`,
			`"T-Bank Black";"20.04.2026 10:15:30";"21.04.2026";"*1234";"OK";"-720.00";"RUB";"-720.00";"RUB";"0";"Аптеки";"5912";"Rigla Pharmacy";"Receipt 42"`,
		}, "\n")
		batch, err := stmtSvc.UploadAndStage(ctx, familyID, userID, accountID, "first.csv", bytes.NewReader([]byte(csvFirst)), int64(len(csvFirst)), nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := stmtSvc.ApproveBatch(ctx, familyID, userID, batch.ID, ApproveBatchRequest{}); err != nil {
			t.Fatal(err)
		}
		promRes, err := stmtSvc.PromoteBatch(ctx, familyID, userID, batch.ID)
		if err != nil || promRes.TransactionsCommitted != 1 {
			t.Fatalf("PromoteBatch CSV failed: res=%+v err=%v", promRes, err)
		}

		// Step 2: Online Sync overlaps Rigla Pharmacy and brings 1 genuinely new op (Bakery Fresh)
		syncStats, err := txSvc.SyncConnection(ctx, familyID, connID, transaction.SyncOptions{LookbackDays: 30})
		if err != nil {
			t.Fatalf("Online SyncConnection after CSV failed: %v", err)
		}
		if syncStats.TransactionsIngested != 1 || syncStats.TransactionsSkipped != 1 {
			t.Fatalf("CSV->Online expected 1 ingested + 1 skipped, got %+v", syncStats)
		}

		// Step 3: Re-running Online Sync again must skip both
		syncStats2, err := txSvc.SyncConnection(ctx, familyID, connID, transaction.SyncOptions{LookbackDays: 30})
		if err != nil {
			t.Fatalf("2nd Online SyncConnection failed: %v", err)
		}
		if syncStats2.TransactionsIngested != 0 || syncStats2.TransactionsSkipped != 2 {
			t.Fatalf("2nd CSV->Online sync expected 0 ingested + 2 skipped, got %+v", syncStats2)
		}
	})
}
