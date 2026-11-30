package domain

import (
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestCanonicalizeAndSplitCSVDescriptionCandidates(t *testing.T) {
	cands := SplitCSVDescriptionCandidates("  Coffee   Shop  -  Morning   latte  ")
	if len(cands) != 2 {
		t.Fatalf("expected 2 candidates, got %d: %v", len(cands), cands)
	}
	if cands[0] != "coffee shop - morning latte" || cands[1] != "coffee shop" {
		t.Fatalf("unexpected candidates: %v", cands)
	}

	if !DescriptionsMatchCrossSource("Coffee Shop - Morning latte", "COFFEE SHOP") {
		t.Fatal("expected CSV commented description to match API base description")
	}
	if !DescriptionsMatchCrossSource("Coffee Shop", "Coffee Shop - Paid by card") {
		t.Fatal("expected symmetry between API base description and CSV commented description")
	}
	if DescriptionsMatchCrossSource("Starbucks", "Coffee Shop") {
		t.Fatal("unrelated merchants must not match")
	}
	if DescriptionsMatchCrossSource("", "Coffee Shop") {
		t.Fatal("empty description must not match")
	}
}

func TestComputeCrossSourceCandidateFingerprints(t *testing.T) {
	accountID := uuid.New()
	txTimeExact := time.Date(2026, 3, 15, 7, 20, 30, 456000000, time.UTC)
	settled := time.Date(2026, 3, 16, 0, 0, 0, 0, time.UTC)
	csvTime := time.Date(2026, 3, 15, 10, 20, 30, 0, time.FixedZone("MSK", 3*3600))

	onlineCands := ComputeCrossSourceCandidateFingerprints(
		accountID, "posted", &settled, txTimeExact, -35000, "RUB", "Coffee Shop",
	)
	csvFP := ComputeCrossSourceFingerprint(
		accountID, "posted", &csvTime, csvTime, -35000, "RUB", "Coffee Shop",
	)

	found := false
	for _, fp := range onlineCands {
		if fp == csvFP {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected CSV second-truncated MSK fingerprint %s in online candidates %v", csvFP, onlineCands)
	}

	// Distinct operation timestamps sharing the same midnight clearing settledTime
	// must NOT share any candidate fingerprint (ADV-71-001).
	txMorning := time.Date(2026, 3, 15, 10, 0, 0, 0, time.UTC)
	txAfternoon := time.Date(2026, 3, 15, 14, 0, 0, 0, time.UTC)
	morningCands := ComputeCrossSourceCandidateFingerprints(accountID, "posted", &settled, txMorning, -35000, "RUB", "Coffee Shop")
	afternoonCands := ComputeCrossSourceCandidateFingerprints(accountID, "posted", &settled, txAfternoon, -35000, "RUB", "Coffee Shop")
	morningSet := make(map[string]struct{}, len(morningCands))
	for _, fp := range morningCands {
		morningSet[fp] = struct{}{}
	}
	for _, fp := range afternoonCands {
		if _, overlap := morningSet[fp]; overlap {
			t.Fatalf("distinct txTime purchases sharing midnight settledTime collided on candidate fingerprint %s", fp)
		}
	}
}

func TestClassifyBankEntryAccounting(t *testing.T) {
	tests := []struct {
		name          string
		bookingStatus string
		opType        string
		amountMinor   int64
		want          string
	}{
		{"cancelled outflow excluded", "cancelled", "purchase", -50000, "excluded"},
		{"cancelled inflow excluded", "cancelled", "refund", 50000, "excluded"},
		{"transfer out", "posted", "transfer_out", -100000, "transfer"},
		{"transfer in", "posted", "transfer_in", 100000, "transfer"},
		{"card check excluded", "posted", "card_check", 0, "excluded"},
		{"posted purchase expense", "posted", "purchase", -25000, "expense"},
		{"pending purchase expense", "pending", "purchase", -25000, "expense"},
		{"refund income", "posted", "refund", 15000, "income"},
		{"zero amount excluded", "posted", "purchase", 0, "excluded"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ClassifyBankEntryAccounting(tc.bookingStatus, tc.opType, tc.amountMinor)
			if got != tc.want {
				t.Errorf("ClassifyBankEntryAccounting(%q, %q, %d) = %q, want %q",
					tc.bookingStatus, tc.opType, tc.amountMinor, got, tc.want)
			}
		})
	}
}

func TestNormalizeCardLast4(t *testing.T) {
	valid := []struct {
		in   string
		want string
	}{
		{"*1234", "1234"},
		{"****1234", "1234"},
		{"220070******1234", "1234"},
		{" 4276********0099 ", "0099"},
	}
	for _, tc := range valid {
		got, ok := NormalizeCardLast4(tc.in)
		if !ok || got != tc.want {
			t.Errorf("NormalizeCardLast4(%q) = (%q, %v), want (%q, true)", tc.in, got, ok, tc.want)
		}
	}

	invalid := []string{"", "   ", "*123", "****", "12ab", "card_12a4"}
	for _, in := range invalid {
		if got, ok := NormalizeCardLast4(in); ok {
			t.Errorf("NormalizeCardLast4(%q) expected false, got (%q, true)", in, got)
		}
	}
}
