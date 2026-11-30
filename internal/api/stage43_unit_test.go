package api

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

func TestValidateIdempotencyKey_BoundariesAndASCII(t *testing.T) {
	validCases := []struct {
		name string
		raw  string
		want string
	}{
		{"min_len_1", "a", "a"},
		{"trimmed_ows", "  key-123_XYZ.~!  ", "key-123_XYZ.~!"},
		{"max_len_128", strings.Repeat("k", 128), strings.Repeat("k", 128)},
		{"all_printable_boundaries", "!~09AZaz-_.", "!~09AZaz-_."},
	}
	for _, tc := range validCases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ValidateIdempotencyKey(tc.raw)
			if err != nil {
				t.Fatalf("expected valid key, got error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}

	sentinel := "SECRET_SENTINEL_KEY_999"
	invalidCases := []struct {
		name string
		raw  string
	}{
		{"empty", ""},
		{"spaces_only", "    "},
		{"over_128", strings.Repeat("x", 129)},
		{"internal_space", sentinel + " bad"},
		{"internal_tab", sentinel + "\tbad"},
		{"crlf", sentinel + "\r\nbad"},
		{"nul_byte", sentinel + "\x00"},
		{"del_char", sentinel + "\x7f"},
		{"non_ascii_utf8", sentinel + "€"},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ValidateIdempotencyKey(tc.raw)
			if err == nil {
				t.Fatalf("expected error for invalid key %q", tc.raw)
			}
			prob := MapDomainError(err)
			if prob.Status != http.StatusBadRequest || prob.Code != CodeInvalidIdempotencyKey {
				t.Fatalf("expected 400 %s, got %d %s", CodeInvalidIdempotencyKey, prob.Status, prob.Code)
			}
			if strings.Contains(prob.Detail, sentinel) {
				t.Fatalf("error detail leaked raw idempotency key: %q", prob.Detail)
			}
		})
	}
}

func TestParseIdempotencyKeyHeader_MissingAndDuplicate(t *testing.T) {
	reqMissing := httptest.NewRequest(http.MethodPost, "/api/v1/manual-transactions", nil)
	if _, err := ParseIdempotencyKeyHeader(reqMissing); err == nil {
		t.Fatalf("expected error for missing Idempotency-Key header")
	}

	reqDup := httptest.NewRequest(http.MethodPost, "/api/v1/manual-transactions", nil)
	reqDup.Header.Add(HeaderIdempotencyKey, "key-1")
	reqDup.Header.Add(HeaderIdempotencyKey, "key-2")
	if _, err := ParseIdempotencyKeyHeader(reqDup); err == nil {
		t.Fatalf("expected error for duplicate Idempotency-Key headers")
	}

	reqOK := httptest.NewRequest(http.MethodPost, "/api/v1/manual-transactions", nil)
	reqOK.Header.Set(HeaderIdempotencyKey, "valid-key-01")
	h, err := ParseIdempotencyKeyHeader(reqOK)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(h) != 64 {
		t.Fatalf("expected 64-char sha256 hex, got len=%d (%q)", len(h), h)
	}
}

func TestComputeRequestFingerprint_CanonicalAndCollisionResistant(t *testing.T) {
	// Key order & whitespace independence
	rawA := []byte(`{ "b" : 2 , "a" : [ 1 , { "y" : true , "x" : -9007199254740993 } ] }`)
	rawB := []byte(`{"a":[1,{"x":-9007199254740993,"y":true}],"b":2}`)

	fpA, err := ComputeRequestFingerprint("POST", "/api/v1/manual-transactions", rawA)
	if err != nil {
		t.Fatalf("fpA error: %v", err)
	}
	fpB, err := ComputeRequestFingerprint("post", "/api/v1/manual-transactions", rawB)
	if err != nil {
		t.Fatalf("fpB error: %v", err)
	}
	if fpA != fpB {
		t.Fatalf("semantically identical JSON produced different fingerprints: %s vs %s", fpA, fpB)
	}

	// Exact int64 precision preserved (9007199254740993 vs 9007199254740992 differ in float64)
	rawC := []byte(`{"a":[1,{"x":-9007199254740992,"y":true}],"b":2}`)
	fpC, err := ComputeRequestFingerprint("POST", "/api/v1/manual-transactions", rawC)
	if err != nil {
		t.Fatalf("fpC error: %v", err)
	}
	if fpA == fpC {
		t.Fatalf("64-bit integer precision lost in canonical JSON fingerprint")
	}

	// Length-prefix concatenation anti-collision
	fp1, _ := ComputeRequestFingerprint("POST", "/ab", nil)
	fp2, _ := ComputeRequestFingerprint("POST/", "ab", nil)
	if fp1 == fp2 {
		t.Fatalf("delimiter collision between method and path")
	}

	// Advisory lock key collision resistance
	fID := uuid.New()
	uID := uuid.New()
	lk1 := buildIdempotencyAdvisoryLockKey(fID, uID, "POST /a|b", "h1")
	lk2 := buildIdempotencyAdvisoryLockKey(fID, uID, "POST /a", "b|h1")
	if lk1 == lk2 {
		t.Fatalf("advisory lock key collision")
	}
}

func TestValidateSplitInputs_ReconciliationAndOverflow(t *testing.T) {
	// Valid negative expense splits
	err := ValidateSplitInputs([]SplitItemInput{
		{AmountMinor: -40000, Classification: "expense"},
		{AmountMinor: -60000, Classification: "expense"},
	}, -100000)
	if err != nil {
		t.Fatalf("expected valid negative splits, got: %v", err)
	}

	// Valid positive refund splits
	err = ValidateSplitInputs([]SplitItemInput{
		{AmountMinor: 15000, Classification: "income"},
		{AmountMinor: 35000, Classification: "income"},
	}, 50000)
	if err != nil {
		t.Fatalf("expected valid positive refund splits, got: %v", err)
	}

	// Mismatched total -> 422 SPLIT_SUM_MISMATCH
	err = ValidateSplitInputs([]SplitItemInput{
		{AmountMinor: -40000},
		{AmountMinor: -59999},
	}, -100000)
	if err == nil {
		t.Fatalf("expected mismatch error")
	}
	prob := MapDomainError(err)
	if prob.Status != http.StatusUnprocessableEntity || prob.Code != CodeSplitSumMismatch {
		t.Fatalf("expected 422 %s, got %d %s", CodeSplitSumMismatch, prob.Status, prob.Code)
	}

	// Sign mismatch (trying to hide fake income inside negative expense)
	err = ValidateSplitInputs([]SplitItemInput{
		{AmountMinor: -200000},
		{AmountMinor: 100000},
	}, -100000)
	if err == nil {
		t.Fatalf("expected sign mismatch error")
	}

	// Zero split item
	err = ValidateSplitInputs([]SplitItemInput{
		{AmountMinor: -100000},
		{AmountMinor: 0},
	}, -100000)
	if err == nil {
		t.Fatalf("expected zero split error")
	}

	// Integer overflow
	err = ValidateSplitInputs([]SplitItemInput{
		{AmountMinor: math.MinInt64 / 2},
		{AmountMinor: math.MinInt64 / 2},
		{AmountMinor: -10},
	}, math.MinInt64)
	if err == nil {
		t.Fatalf("expected integer overflow error")
	}

	// Fewer than 2 splits
	if err := ValidateSplitInputs([]SplitItemInput{{AmountMinor: -100}}, -100); err == nil {
		t.Fatalf("expected error for < 2 splits")
	}

	// Nil category UUID
	nilID := uuid.Nil
	if err := ValidateSplitInputs([]SplitItemInput{
		{AmountMinor: -50, CategoryID: &nilID},
		{AmountMinor: -50},
	}, -100); err == nil {
		t.Fatalf("expected error for nil category_id")
	}
}

func TestCategoryHierarchy_CycleAndDepthValidation(t *testing.T) {
	root := uuid.New()
	child := uuid.New()
	grand := uuid.New()
	other := uuid.New()

	nodes := map[uuid.UUID]lockedCategoryNode{
		root:  {ID: root, ParentID: nil, Type: "expense"},
		child: {ID: child, ParentID: &root, Type: "expense"},
		grand: {ID: grand, ParentID: &child, Type: "expense"},
		other: {ID: other, ParentID: nil, Type: "expense"},
	}

	// Self-parent -> CATEGORY_CYCLE
	err := computeCategoryDepthAndCheckCycle(nodes, root, &root)
	if err == nil || MapDomainError(err).Code != CodeCategoryCycle {
		t.Fatalf("expected CATEGORY_CYCLE on self-parent, got %v", err)
	}

	// Reparent root under its own grandchild -> CATEGORY_CYCLE
	err = computeCategoryDepthAndCheckCycle(nodes, root, &grand)
	if err == nil || MapDomainError(err).Code != CodeCategoryCycle {
		t.Fatalf("expected CATEGORY_CYCLE on ancestor cycle, got %v", err)
	}

	// Adding a 4th level under grandchild -> CATEGORY_DEPTH_EXCEEDED
	newLeaf := uuid.New()
	err = computeCategoryDepthAndCheckCycle(nodes, newLeaf, &grand)
	if err == nil || MapDomainError(err).Code != CodeCategoryDepthExceeded {
		t.Fatalf("expected CATEGORY_DEPTH_EXCEEDED on depth 4, got %v", err)
	}

	// Reparenting root (which has subtree height 2) under other -> total depth 4 -> CATEGORY_DEPTH_EXCEEDED
	err = computeCategoryDepthAndCheckCycle(nodes, root, &other)
	if err == nil || MapDomainError(err).Code != CodeCategoryDepthExceeded {
		t.Fatalf("expected CATEGORY_DEPTH_EXCEEDED when subtree pushes depth > 3, got %v", err)
	}

	// Valid depth-2 assignment under root
	err = computeCategoryDepthAndCheckCycle(nodes, other, &root)
	if err != nil {
		t.Fatalf("expected valid depth-2 reparenting, got %v", err)
	}

	// Valid depth-3 assignment under child
	err = computeCategoryDepthAndCheckCycle(nodes, other, &child)
	if err != nil {
		t.Fatalf("expected valid depth-3 reparenting, got %v", err)
	}
}

func TestManualTransactionValidators(t *testing.T) {
	if _, err := validateManualClassification("expense", 100); err == nil {
		t.Fatalf("expected positive expense to fail")
	}
	if _, err := validateManualClassification("income", -100); err == nil {
		t.Fatalf("expected negative income to fail")
	}
	if _, err := validateManualClassification("transfer", -100); err == nil {
		t.Fatalf("expected manual transfer classification to fail")
	}
	if _, err := validateManualClassification("expense", -100); err != nil {
		t.Fatalf("expected valid expense, got %v", err)
	}
	if _, err := validateManualClassification("income", 100); err != nil {
		t.Fatalf("expected valid income, got %v", err)
	}
	if err := validateEntryTime(time.Time{}); err == nil {
		t.Fatalf("expected zero time to fail")
	}
	if err := validateEntryTime(time.Now().UTC().Add(48 * time.Hour)); err == nil {
		t.Fatalf("expected far-future time to fail")
	}
	if err := validateEntryTime(time.Now().UTC().Add(-time.Hour)); err != nil {
		t.Fatalf("expected valid recent time, got %v", err)
	}
	badColor := "123456"
	if _, _, _, _, err := validateCategoryFields("Test", "expense", nil, &badColor); err == nil {
		t.Fatalf("expected invalid hex color to fail")
	}
	okColor := "#2ecc71"
	_, _, _, normColor, err := validateCategoryFields("Test", "expense", nil, &okColor)
	if err != nil || normColor == nil || *normColor != "#2ECC71" {
		t.Fatalf("expected normalized #2ECC71, got %v (err=%v)", normColor, err)
	}
}

func TestStage43P2RemediationUnit(t *testing.T) {
	// ADV-002: SQLSTATE 22001 maps deterministically to 422 UnprocessableEntity
	mapped22001 := MapDomainError(&pgconn.PgError{Code: "22001", Message: "value too long for type character varying(255)"})
	if mapped22001.Status != http.StatusUnprocessableEntity || mapped22001.Code != CodeUnprocessableEntity {
		t.Fatalf("expected 422 UNPROCESSABLE_ENTITY for SQLSTATE 22001, got %d %s", mapped22001.Status, mapped22001.Code)
	}

	// ADV-003: ForbiddenWithCode & AllProblemCodes include SYSTEM_CATEGORY_IMMUTABLE and SPLIT_BASELINE_MISSING
	sysErr := ForbiddenWithCode(CodeSystemCategoryImmutable, "system categories cannot be modified")
	if sysErr.Problem.Status != http.StatusForbidden || sysErr.Problem.Code != CodeSystemCategoryImmutable {
		t.Fatalf("unexpected ForbiddenWithCode result: %+v", sysErr.Problem)
	}
	codeSet := make(map[string]bool)
	for _, c := range AllProblemCodes() {
		codeSet[c] = true
	}
	for _, required := range []string{CodeSystemCategoryImmutable, CodeSplitBaselineMissing, CodeInvalidIdempotencyKey, CodeIdempotencyConflict} {
		if !codeSet[required] {
			t.Fatalf("AllProblemCodes missing %q", required)
		}
	}

	// ADV-001: Cleanup scheduler clamping & nil-pool safe lifecycle
	sched := NewIdempotencyCleanupScheduler(nil, -1, 5000, nil)
	if sched.interval != DefaultIdempotencyCleanupInterval || sched.batchSize != MaxIdempotencyCleanupBatch {
		t.Fatalf("unexpected clamped scheduler settings: interval=%v batch=%d", sched.interval, sched.batchSize)
	}
	schedZero := NewIdempotencyCleanupScheduler(nil, 0, 0, nil)
	if schedZero.batchSize != DefaultIdempotencyCleanupBatch {
		t.Fatalf("expected default batch %d for 0, got %d", DefaultIdempotencyCleanupBatch, schedZero.batchSize)
	}
	sched.Start(context.Background())
	sched.Stop()
	if _, err := sched.RunOnce(context.Background()); err == nil {
		t.Fatalf("expected RunOnce on nil workerPool to fail cleanly")
	}

	// ADV-004: IdempotencyStore requires non-nil ReplayAuthorizer
	store := NewIdempotencyStore(nil, 0)
	_, err := store.Execute(context.Background(), Principal{UserID: uuid.New(), FamilyID: uuid.New()}, "POST /api/v1/rules", strings.Repeat("a", 64), strings.Repeat("b", 64), nil, func(tx pgx.Tx) (int, any, error) {
		return http.StatusOK, json.RawMessage(`{}`), nil
	})
	if err == nil {
		t.Fatalf("expected nil pool / nil authorizer to fail cleanly")
	}
}

func TestStage44NullableJSONUnmarshaling(t *testing.T) {
	// ADV-006: omitted vs explicit null vs string/uuid for nullable PATCH fields
	var omitted struct {
		Icon nullableString `json:"icon"`
		Cat  nullableUUID   `json:"category_id"`
	}
	if err := json.Unmarshal([]byte(`{}`), &omitted); err != nil {
		t.Fatalf("unmarshal omitted failed: %v", err)
	}
	if omitted.Icon.Set || omitted.Cat.Set {
		t.Fatalf("expected omitted fields to have Set=false, got icon=%v cat=%v", omitted.Icon.Set, omitted.Cat.Set)
	}

	var explicitNull struct {
		Icon nullableString `json:"icon"`
		Cat  nullableUUID   `json:"category_id"`
	}
	if err := json.Unmarshal([]byte(`{"icon":null,"category_id":null}`), &explicitNull); err != nil {
		t.Fatalf("unmarshal null failed: %v", err)
	}
	if !explicitNull.Icon.Set || explicitNull.Icon.Value != nil {
		t.Fatalf("expected explicit icon null: Set=true Value=nil, got %+v", explicitNull.Icon)
	}
	if !explicitNull.Cat.Set || explicitNull.Cat.Value != nil {
		t.Fatalf("expected explicit category_id null: Set=true Value=nil, got %+v", explicitNull.Cat)
	}

	uid := uuid.New()
	var withValues struct {
		Icon nullableString `json:"icon"`
		Cat  nullableUUID   `json:"category_id"`
	}
	if err := json.Unmarshal([]byte(`{"icon":"coffee","category_id":"`+uid.String()+`"}`), &withValues); err != nil {
		t.Fatalf("unmarshal values failed: %v", err)
	}
	if !withValues.Icon.Set || withValues.Icon.Value == nil || *withValues.Icon.Value != "coffee" {
		t.Fatalf("unexpected icon value: %+v", withValues.Icon)
	}
	if !withValues.Cat.Set || withValues.Cat.Value == nil || *withValues.Cat.Value != uid {
		t.Fatalf("unexpected category_id value: %+v", withValues.Cat)
	}

	if err := json.Unmarshal([]byte(`{"icon":123}`), &omitted); err == nil {
		t.Fatalf("expected type error on integer icon")
	}
	if err := json.Unmarshal([]byte(`{"category_id":"not-a-uuid"}`), &omitted); err == nil {
		t.Fatalf("expected error on invalid UUID")
	}
}
