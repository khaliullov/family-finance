package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
)

// MaxStatementUploadBytes enforces the uniform 10 MiB statement upload cap across
// HTTP transport, service validation, CSV parsers, and database schema constraints.
const MaxStatementUploadBytes = 10 * 1024 * 1024

// CanonicalizeDescription normalizes a raw bank transaction description by trimming,
// lowercasing, and collapsing repeated internal whitespace into single spaces.
func CanonicalizeDescription(rawDesc string) string {
	return strings.ToLower(strings.Join(strings.Fields(rawDesc), " "))
}

// SplitCSVDescriptionCandidates returns deduplicated canonical description variants,
// beginning with the full canonicalized string and including non-empty prefixes before
// CSV `" - "` comment suffixes (`base - message` vs API `description`).
func SplitCSVDescriptionCandidates(rawDesc string) []string {
	canon := CanonicalizeDescription(rawDesc)
	if canon == "" {
		return nil
	}

	seen := map[string]struct{}{canon: {}}
	out := []string{canon}

	offset := 0
	for {
		idx := strings.Index(canon[offset:], " - ")
		if idx < 0 {
			break
		}
		splitAt := offset + idx
		prefix := strings.TrimSpace(canon[:splitAt])
		suffix := strings.TrimSpace(canon[splitAt+3:])
		if prefix != "" && suffix != "" {
			if _, exists := seen[prefix]; !exists {
				seen[prefix] = struct{}{}
				out = append(out, prefix)
			}
		}
		offset = splitAt + 3
	}

	return out
}

// DescriptionsMatchCrossSource reports whether two descriptions refer to the same
// bank operation across CSV ("Base - Message") and Online API ("Base") sources.
func DescriptionsMatchCrossSource(descA, descB string) bool {
	candsA := SplitCSVDescriptionCandidates(descA)
	candsB := SplitCSVDescriptionCandidates(descB)
	if len(candsA) == 0 || len(candsB) == 0 {
		return false
	}

	setB := make(map[string]struct{}, len(candsB))
	for _, c := range candsB {
		setB[c] = struct{}{}
	}
	for _, a := range candsA {
		if _, ok := setB[a]; ok {
			return true
		}
	}
	return false
}

// ComputeCrossSourceFingerprint computes the canonical cross-source SHA-256
// transaction fingerprint shared between CSV statement ingestion and online sync.
func ComputeCrossSourceFingerprint(
	accountID uuid.UUID,
	bookingStatus string,
	settledTime *time.Time,
	txTime time.Time,
	accountAmountMinor int64,
	accountCurrency string,
	rawDesc string,
) string {
	clearingTime := txTime.UTC()
	if settledTime != nil && !settledTime.IsZero() {
		clearingTime = settledTime.UTC()
	}

	normStatus := strings.ToLower(strings.TrimSpace(bookingStatus))
	normCur := strings.ToUpper(strings.TrimSpace(accountCurrency))
	normDesc := CanonicalizeDescription(rawDesc)

	payload := fmt.Sprintf("%s|%s|%s|%d|%s|%s",
		accountID.String(),
		normStatus,
		clearingTime.Format(time.RFC3339Nano),
		accountAmountMinor,
		normCur,
		normDesc,
	)

	hash := sha256.Sum256([]byte(payload))
	return hex.EncodeToString(hash[:])
}

// ComputeCrossSourceCandidateFingerprints returns the deduplicated set of
// cross-source SHA-256 fingerprints across second-truncated and exact operation
// timestamps plus CSV `" - "` comment-stripped descriptions.
//
// SettledTime is intentionally NOT used as an independent alias key (ADV-71-001):
// bank batch clearing timestamps frequently normalize multiple distinct same-day
// purchases onto midnight (00:00:00Z), which would falsely collapse independent
// transactions under settledTime-keyed hashes.
func ComputeCrossSourceCandidateFingerprints(
	accountID uuid.UUID,
	bookingStatus string,
	_ *time.Time,
	txTime time.Time,
	accountAmountMinor int64,
	accountCurrency string,
	rawDesc string,
) []string {
	descCandidates := SplitCSVDescriptionCandidates(rawDesc)
	if len(descCandidates) == 0 {
		descCandidates = []string{""}
	}

	txExact := txTime.UTC()
	txTrunc := txExact.Truncate(time.Second)

	times := []time.Time{txExact}
	if !txTrunc.Equal(txExact) {
		times = append(times, txTrunc)
	}

	seen := make(map[string]struct{}, len(times)*len(descCandidates))
	out := make([]string, 0, len(times)*len(descCandidates))
	for _, t := range times {
		for _, desc := range descCandidates {
			fp := ComputeCrossSourceFingerprint(accountID, bookingStatus, nil, t, accountAmountMinor, accountCurrency, desc)
			if _, exists := seen[fp]; !exists {
				seen[fp] = struct{}{}
				out = append(out, fp)
			}
		}
	}
	return out
}

// ClassifyBankEntryAccounting maps canonical bank booking status, operation type,
// and signed account amount into accounting_entries.classification consistently
// across CSV statement promotion and online connector ingestion.
// Note (ADV-71-006): schema migration 000001 constrains bank_transactions.operation_type to
// ('purchase', 'refund', 'transfer_out', 'transfer_in', 'atm_cash', 'fee', 'card_check') with
// no separate 'income'/'salary' value, so non-refund bank credits classified as transfer_in
// map conservatively to accounting_entries.classification = 'transfer' across both CSV and Online.
func ClassifyBankEntryAccounting(bookingStatus, operationType string, accountAmountMinor int64) string {
	if strings.ToLower(strings.TrimSpace(bookingStatus)) == string(StatusCancelled) {
		return "excluded"
	}

	normOp := strings.ToLower(strings.TrimSpace(operationType))
	switch normOp {
	case "transfer_out", "transfer_in":
		return "transfer"
	case "card_check":
		return "excluded"
	}

	switch {
	case accountAmountMinor < 0:
		return "expense"
	case accountAmountMinor > 0:
		return "income"
	default:
		return "excluded"
	}
}

// NormalizeCardLast4 extracts the trailing 4 ASCII digits from a masked card number
// (e.g. "*1234", "****1234", "220070******1234"). Fails closed unless the trimmed
// string has at least 4 characters and its final 4 runes are ASCII digits.
func NormalizeCardLast4(mask string) (string, bool) {
	trimmed := strings.TrimSpace(mask)
	if len(trimmed) < 4 {
		return "", false
	}
	tail := trimmed[len(trimmed)-4:]
	for _, r := range tail {
		if r > unicode.MaxASCII || r < '0' || r > '9' {
			return "", false
		}
	}
	return tail, true
}
