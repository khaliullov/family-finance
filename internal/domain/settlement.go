package domain

import (
	"math/bits"
	"strings"
	"time"
)

const (
	// Lifecycle window bounds for pending authorization -> posted settlement / cancellation matching.
	LifecycleMinDeltaFromAuth = -48 * time.Hour
	LifecycleMaxDeltaFromAuth = 14 * 24 * time.Hour

	// Integer-only relative settlement variance limits (basis points: 100 bps = 1%, 10000 bps = 100%).
	SettlementGeneralBothChangedMaxBps uint64 = 200  // 2% max relative delta for non-tipping retail
	SettlementGeneralBillingOnlyMaxBps uint64 = 600  // 6% max billing-only clearing adjustment (exact op amount)
	SettlementTipSameCurMaxBps         uint64 = 1500 // 15% max relative delta for trusted tipping MCCs
	SettlementFXOnlyMaxBps             uint64 = 1000 // 10% max pure FX rate move (exact op amount)
	SettlementFXPlusTipOpMaxBps        uint64 = 1500 // 15% max op-currency delta on tipping MCC cross-currency
	SettlementFXPlusTipAccMaxBps       uint64 = 2000 // 20% max account-currency delta on tipping MCC cross-currency
)

// CurrencySettlementPolicy defines deterministic, integer-only, currency-calibrated minor-unit
// thresholds for automatic pending->posted settlement matching.
type CurrencySettlementPolicy struct {
	Decimals                 uint8  // ISO 4217 minor-unit exponent (e.g. 2 for RUB/USD/EUR/GBP/KZT, 0 for JPY)
	MinVarianceBaseMinor     uint64 // Holds strictly below this minor-unit amount require exact match
	GeneralBothChangedMaxAbs uint64 // Tier 1b: non-tipping/unknown MCC, both amounts changed (<= 2%)
	GeneralBillingOnlyMaxAbs uint64 // Tier 1a: non-tipping/unknown MCC, exact opAmount (<= 6%)
	TipSameCurMaxAbs         uint64 // Tier 2: trusted tipping MCC same-currency (<= 15%)
	FXOnlyMaxAbs             uint64 // Tier 3: pure FX account-currency hard cap (<= 10%, exact opAmount)
	FXPlusTipOpMaxAbs        uint64 // Tier 4: combined FX+tip operation-currency hard cap (<= 15%)
	FXPlusTipAccMaxAbs       uint64 // Tier 4: combined FX+tip account-currency hard cap (<= 20%)
	FXRoundingFloorMinor     uint64 // Rounding floor for tiny FX conversions (never bypasses FXOnlyMaxAbs)
}

var currencySettlementPolicies = map[string]CurrencySettlementPolicy{
	"RUB": {
		Decimals:                 2,
		MinVarianceBaseMinor:     100,     // 1.00 RUB
		GeneralBothChangedMaxAbs: 5_000,   // 50.00 RUB
		GeneralBillingOnlyMaxAbs: 10_000,  // 100.00 RUB
		TipSameCurMaxAbs:         150_000, // 1,500.00 RUB
		FXOnlyMaxAbs:             250_000, // 2,500.00 RUB
		FXPlusTipOpMaxAbs:        50_000,  // 500.00 RUB
		FXPlusTipAccMaxAbs:       250_000, // 2,500.00 RUB
		FXRoundingFloorMinor:     2,       // 0.02 RUB
	},
	"USD": {
		Decimals:                 2,
		MinVarianceBaseMinor:     100,   // $1.00
		GeneralBothChangedMaxAbs: 100,   // $1.00
		GeneralBillingOnlyMaxAbs: 200,   // $2.00
		TipSameCurMaxAbs:         2_500, // $25.00
		FXOnlyMaxAbs:             5_000, // $50.00
		FXPlusTipOpMaxAbs:        2_500, // $25.00
		FXPlusTipAccMaxAbs:       5_000, // $50.00
		FXRoundingFloorMinor:     2,     // $0.02
	},
	"EUR": {
		Decimals:                 2,
		MinVarianceBaseMinor:     100,   // €1.00
		GeneralBothChangedMaxAbs: 100,   // €1.00
		GeneralBillingOnlyMaxAbs: 200,   // €2.00
		TipSameCurMaxAbs:         2_500, // €25.00
		FXOnlyMaxAbs:             5_000, // €50.00
		FXPlusTipOpMaxAbs:        2_500, // €25.00
		FXPlusTipAccMaxAbs:       5_000, // €50.00
		FXRoundingFloorMinor:     2,     // €0.02
	},
	"GBP": {
		Decimals:                 2,
		MinVarianceBaseMinor:     100,   // £1.00
		GeneralBothChangedMaxAbs: 100,   // £1.00
		GeneralBillingOnlyMaxAbs: 200,   // £2.00
		TipSameCurMaxAbs:         2_000, // £20.00
		FXOnlyMaxAbs:             4_000, // £40.00
		FXPlusTipOpMaxAbs:        2_000, // £20.00
		FXPlusTipAccMaxAbs:       4_000, // £40.00
		FXRoundingFloorMinor:     2,     // £0.02
	},
	"KZT": {
		Decimals:                 2,
		MinVarianceBaseMinor:     100,       // 1.00 KZT
		GeneralBothChangedMaxAbs: 25_000,    // 250.00 KZT
		GeneralBillingOnlyMaxAbs: 50_000,    // 500.00 KZT
		TipSameCurMaxAbs:         750_000,   // 7,500.00 KZT
		FXOnlyMaxAbs:             1_250_000, // 12,500.00 KZT
		FXPlusTipOpMaxAbs:        250_000,   // 2,500.00 KZT
		FXPlusTipAccMaxAbs:       1_250_000, // 12,500.00 KZT
		FXRoundingFloorMinor:     2,         // 0.02 KZT
	},
	"JPY": {
		Decimals:                 0,
		MinVarianceBaseMinor:     100,   // ¥100 (0-decimal currency: 1 minor unit = ¥1)
		GeneralBothChangedMaxAbs: 150,   // ¥150
		GeneralBillingOnlyMaxAbs: 300,   // ¥300
		TipSameCurMaxAbs:         3_500, // ¥3,500
		FXOnlyMaxAbs:             7_500, // ¥7,500
		FXPlusTipOpMaxAbs:        3_500, // ¥3,500
		FXPlusTipAccMaxAbs:       7_500, // ¥7,500
		FXRoundingFloorMinor:     2,     // ¥2
	},
}

// LookupCurrencySettlementPolicy returns the calibrated minor-unit policy for an ISO currency.
func LookupCurrencySettlementPolicy(currency string) (CurrencySettlementPolicy, bool) {
	pol, ok := currencySettlementPolicies[strings.ToUpper(strings.TrimSpace(currency))]
	return pol, ok
}

var tippingEligibleMCCs = map[int]struct{}{
	4121: {}, // Taxicabs and Limousines
	5811: {}, // Caterers
	5812: {}, // Eating Places, Restaurants
	5813: {}, // Drinking Places (Alcoholic Beverages) - Bars, Taverns
	5814: {}, // Fast Food Restaurants / Coffee Shops
}

// IsValidISO18245MCC validates that an optional MCC pointer lies within ISO 18245 range 1..9999.
func IsValidISO18245MCC(mcc *int) bool {
	return mcc != nil && *mcc >= 1 && *mcc <= 9999
}

// IsTippingEligibleMCCPair enforces strict MCC provenance and compatibility:
//  1. Existing bank_transactions.mcc (exMCC) MUST be present, valid (1..9999), and in tippingEligibleMCCs.
//  2. If incoming stMCC is present, it MUST be valid and equal to *exMCC.
//  3. If exMCC is a trusted tipping MCC and stMCC is NULL, trusted exMCC applies.
func IsTippingEligibleMCCPair(exMCC, stMCC *int) bool {
	if !IsValidISO18245MCC(exMCC) {
		return false
	}
	if _, ok := tippingEligibleMCCs[*exMCC]; !ok {
		return false
	}
	if stMCC != nil {
		if !IsValidISO18245MCC(stMCC) {
			return false
		}
		if *stMCC != *exMCC {
			return false
		}
	}
	return true
}

// AbsUint64 returns |v| as uint64 without signed overflow even for math.MinInt64.
func AbsUint64(v int64) uint64 {
	if v < 0 {
		return uint64(-(v + 1)) + 1
	}
	return uint64(v)
}

// AbsDiffUint64 returns |a - b| without underflow or overflow.
func AbsDiffUint64(a, b uint64) uint64 {
	if a >= b {
		return a - b
	}
	return b - a
}

// WithinBasisPoints128 evaluates diff/base <= maxBps/10000 using exact 128-bit integer arithmetic
// with zero floating-point arithmetic and zero overflow risk.
func WithinBasisPoints128(diff, base, maxBps uint64) bool {
	if diff == 0 {
		return true
	}
	if base == 0 {
		return false
	}
	lHi, lLo := bits.Mul64(diff, 10000)
	rHi, rLo := bits.Mul64(base, maxBps)
	if lHi != rHi {
		return lHi < rHi
	}
	return lLo <= rLo
}

// AbsDuration returns |a - b| as a non-negative time.Duration in UTC.
func AbsDuration(a, b time.Time) time.Duration {
	d := a.UTC().Sub(b.UTC())
	if d < 0 {
		return -d
	}
	return d
}

// IsSaneLifecycleTimestamp rejects zero/missing and out-of-range timestamps.
func IsSaneLifecycleTimestamp(t time.Time) bool {
	if t.IsZero() {
		return false
	}
	y := t.UTC().Year()
	return y >= 1970 && y <= 2100
}

// IsWithinLifecycleTimeWindow verifies that both authorization and clearing/cancellation timestamps
// are present, well-formed, internally consistent, and within [-48h, +14d] relative to authTime.
func IsWithinLifecycleTimeWindow(authTime, incomingTxTime time.Time, incomingSettledTime *time.Time, isSettlement bool) bool {
	if !IsSaneLifecycleTimestamp(authTime) || !IsSaneLifecycleTimestamp(incomingTxTime) {
		return false
	}
	authUTC := authTime.UTC()
	txUTC := incomingTxTime.UTC()

	deltaTx := txUTC.Sub(authUTC)
	if deltaTx < LifecycleMinDeltaFromAuth || deltaTx > LifecycleMaxDeltaFromAuth {
		return false
	}

	if incomingSettledTime != nil {
		if !IsSaneLifecycleTimestamp(*incomingSettledTime) {
			return false
		}
		settledUTC := incomingSettledTime.UTC()
		if settledUTC.Sub(txUTC) < LifecycleMinDeltaFromAuth {
			return false
		}
		if isSettlement {
			deltaSettle := settledUTC.Sub(authUTC)
			if deltaSettle < LifecycleMinDeltaFromAuth || deltaSettle > LifecycleMaxDeltaFromAuth {
				return false
			}
		}
	}
	return true
}

// IsSettlementAmountWithinBounds implements the integer-only, overflow-safe, MCC-aware
// settlement amount variance policy distinguishing justified clearing adjustments (rounding,
// documented tipping MCC adjustments, bounded FX clearing) from distinct purchases or reuse.
func IsSettlementAmountWithinBounds(
	exAccountAmount, stAccountAmount int64, exAccountCur, stAccountCur string,
	exOpAmount, stOpAmount int64, exOpCur, stOpCur string,
	exMCC, stMCC *int,
) bool {
	exAccC := strings.TrimSpace(exAccountCur)
	stAccC := strings.TrimSpace(stAccountCur)
	exOpC := strings.TrimSpace(exOpCur)
	stOpC := strings.TrimSpace(stOpCur)
	if exAccC == "" || stAccC == "" || !strings.EqualFold(exAccC, stAccC) {
		return false
	}
	if exOpC == "" || stOpC == "" || !strings.EqualFold(exOpC, stOpC) {
		return false
	}
	// Direction (sign) preservation on both account and operation amounts; zero only matches zero.
	if (exAccountAmount < 0 && stAccountAmount > 0) || (exAccountAmount > 0 && stAccountAmount < 0) {
		return false
	}
	if (exOpAmount < 0 && stOpAmount > 0) || (exOpAmount > 0 && stOpAmount < 0) {
		return false
	}
	if (exAccountAmount == 0) != (stAccountAmount == 0) || (exOpAmount == 0) != (stOpAmount == 0) {
		return false
	}
	// Exact settlement is always valid regardless of magnitude or currency policy.
	if exAccountAmount == stAccountAmount && exOpAmount == stOpAmount {
		return true
	}

	// Non-zero variance requires an explicitly calibrated currency policy for the account currency.
	accPolicy, accSupported := LookupCurrencySettlementPolicy(exAccC)
	if !accSupported {
		return false
	}

	baseAcc := AbsUint64(exAccountAmount)
	diffAcc := AbsDiffUint64(baseAcc, AbsUint64(stAccountAmount))
	baseOp := AbsUint64(exOpAmount)
	diffOp := AbsDiffUint64(baseOp, AbsUint64(stOpAmount))
	tippingEligible := IsTippingEligibleMCCPair(exMCC, stMCC)

	// Cross-currency FX settlement (original operation currency != account billing currency)
	if !strings.EqualFold(exOpC, exAccC) {
		if exOpAmount == stOpAmount {
			if baseAcc < accPolicy.MinVarianceBaseMinor {
				return diffAcc <= accPolicy.FXRoundingFloorMinor && diffAcc <= baseAcc
			}
			if diffAcc > accPolicy.FXOnlyMaxAbs {
				return false
			}
			return WithinBasisPoints128(diffAcc, baseAcc, SettlementFXOnlyMaxBps) || diffAcc <= accPolicy.FXRoundingFloorMinor
		}
		if !tippingEligible {
			return false
		}
		opPolicy, opSupported := LookupCurrencySettlementPolicy(exOpC)
		if !opSupported {
			return false
		}
		if baseOp < opPolicy.MinVarianceBaseMinor || baseAcc < accPolicy.MinVarianceBaseMinor {
			return false
		}
		if diffOp > opPolicy.FXPlusTipOpMaxAbs || !WithinBasisPoints128(diffOp, baseOp, SettlementFXPlusTipOpMaxBps) {
			return false
		}
		if diffAcc > accPolicy.FXPlusTipAccMaxAbs {
			return false
		}
		return WithinBasisPoints128(diffAcc, baseAcc, SettlementFXPlusTipAccMaxBps)
	}

	// Same-currency settlement: micro-holds below currency floor require exact amount match.
	if baseAcc < accPolicy.MinVarianceBaseMinor || baseOp < accPolicy.MinVarianceBaseMinor {
		return false
	}

	// Tier 2: Trusted tipping MCCs only (15% relative, currency-calibrated absolute cap).
	if tippingEligible {
		if diffAcc > accPolicy.TipSameCurMaxAbs || !WithinBasisPoints128(diffAcc, baseAcc, SettlementTipSameCurMaxBps) {
			return false
		}
		if diffOp > accPolicy.TipSameCurMaxAbs || !WithinBasisPoints128(diffOp, baseOp, SettlementTipSameCurMaxBps) {
			return false
		}
		return true
	}

	// Tier 1a: Non-tipping/unknown MCC where original operation amount is exact and only billing amount shifted.
	if exOpAmount == stOpAmount {
		if diffAcc > accPolicy.GeneralBillingOnlyMaxAbs {
			return false
		}
		return WithinBasisPoints128(diffAcc, baseAcc, SettlementGeneralBillingOnlyMaxBps)
	}

	// Tier 1b: Non-tipping/unknown MCC where both amounts changed (strict 2% / currency-calibrated cap).
	if diffAcc > accPolicy.GeneralBothChangedMaxAbs || !WithinBasisPoints128(diffAcc, baseAcc, SettlementGeneralBothChangedMaxBps) {
		return false
	}
	if diffOp > accPolicy.GeneralBothChangedMaxAbs || !WithinBasisPoints128(diffOp, baseOp, SettlementGeneralBothChangedMaxBps) {
		return false
	}
	return true
}
