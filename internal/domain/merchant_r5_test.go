package domain

import "testing"

func TestADV71R4001_NumericIdentityPolicy(t *testing.T) {
	sptr := func(s string) *string { return &s }

	t.Run("NumericOnlyAndSuffixMatrices", func(t *testing.T) {
		cases := []struct {
			name           string
			aMerch         *string
			aDesc          string
			bMerch         *string
			bDesc          string
			wantClass      MerchantMatchClassification
			wantAutoSettle bool
			wantSameCompat bool
			wantSameConfl  bool
			wantPrefixSig  bool
		}{
			// Blocked numeric-only prefixes & suffix bypasses (ADV-71R4-001)
			{"12345_vs_12345Hotel_Nil", nil, "12345", nil, "12345 - Hotel", MerchantAmbiguous, false, false, false, false},
			{"12345_vs_12345Hotel_Merch", nil, "12345", sptr("Hotel"), "12345 - Hotel", MerchantAmbiguous, false, false, false, false},
			{"366_vs_366Card_Nil", nil, "36.6", nil, "36.6 - Card", MerchantAmbiguous, false, false, false, false},
			{"366_vs_366Card_SameMerch", sptr("36.6"), "36.6", sptr("36.6"), "36.6 - Card", MerchantAmbiguous, false, false, false, false},
			{"366_vs_366Hotel_Merch", nil, "36.6", sptr("Hotel"), "36.6 - Hotel", MerchantAmbiguous, false, false, false, false},
			{"Pharmacy366_vs_Card_SameMerch", sptr("Pharmacy 36.6"), "Pharmacy 36.6", sptr("Pharmacy 36.6"), "Pharmacy 36.6 - Card", MerchantAmbiguous, false, false, false, false},
			{"Pharmacy366_vs_Receipt42", sptr("Pharmacy 36.6"), "Pharmacy 36.6", sptr("Pharmacy 36.6"), "Pharmacy 36.6 - Receipt 42", MerchantAmbiguous, false, false, false, false},
			{"366_vs_Star1234", nil, "36.6", nil, "36.6 - *1234", MerchantAmbiguous, false, false, false, false},
			{"12345_vs_1234567890", nil, "12345", nil, "12345 67890", MerchantAmbiguous, false, false, false, false},
			{"MixedNumericGeneric_OplataVsPokupka", nil, "Оплата 12345", nil, "Покупка 12345", MerchantAmbiguous, false, false, false, false},
			{"MixedNumericGeneric_TranslitMismatch", nil, "Оплата 12345", nil, "Oplata 12345", MerchantAmbiguous, false, false, false, false},
			{"MixedNumericCategory_Shop247", nil, "Shop 24/7", nil, "24/7", MerchantAmbiguous, false, false, false, false},
			{"DecimalAmount_Payment500_vs_Card", nil, "Payment 500.00", nil, "Payment 500.00 - Card", MerchantAmbiguous, false, false, false, false},
			{"DecimalAmount_15000_vs_150", nil, "150.00", nil, "150", MerchantAmbiguous, false, false, false, false},
			{"DifferentNumericIDs_12345_vs_67890", nil, "12345", nil, "67890", MerchantContradictory, false, false, true, false},
			{"DifferentOrderNumericIDs", nil, "Order 12345", nil, "Order 67890", MerchantAmbiguous, false, false, true, false},
			{"NumericSameDesc_ConflictingMerchName", nil, "12345", sptr("Hotel"), "12345", MerchantAmbiguous, false, false, false, false},

			// Preserved safe exact numeric & meaningful-text + numeric combinations
			{"SameExactNumeric_585", sptr("585"), "585", sptr("585"), "585", MerchantExactMatch, true, true, false, false},
			{"PrefixTextPlusNumeric_Rigla366", nil, "Rigla 36.6", nil, "Rigla 36.6 - Receipt 42", MerchantProbableMatch, true, true, false, true},
			{"PrefixTextPlusNumeric_RiglaPharmacy366", sptr("Rigla Pharmacy 36.6"), "Rigla Pharmacy 36.6", sptr("Rigla Pharmacy 36.6"), "Rigla Pharmacy 36.6 - Card", MerchantExactMatch, true, true, false, true},
			{"AlphanumericBrand_A585", sptr("A585"), "A585", sptr("A585"), "A585 - Card", MerchantExactMatch, true, true, false, true},
			{"NumericSuffixOnly_Starbucks42", nil, "Starbucks", nil, "Starbucks - 42", MerchantProbableMatch, true, true, false, true},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				ev := EvaluateMerchantMatch(tc.aMerch, tc.aDesc, tc.bMerch, tc.bDesc)
				if ev.Classification != tc.wantClass || ev.AutoSettleEligible != tc.wantAutoSettle {
					t.Fatalf("EvaluateMerchantMatch(%q vs %q) = %+v, want class=%v auto=%v",
						tc.aDesc, tc.bDesc, ev, tc.wantClass, tc.wantAutoSettle)
				}
				compat, conf := EvaluateSameStatusDuplicateMerchant(tc.aMerch, tc.aDesc, tc.bMerch, tc.bDesc, true)
				if compat != tc.wantSameCompat || conf != tc.wantSameConfl {
					t.Fatalf("EvaluateSameStatusDuplicateMerchant = (compat=%v, conf=%v), want (%v, %v)",
						compat, conf, tc.wantSameCompat, tc.wantSameConfl)
				}
				if gotSig := sharedCSVPrefixHasSignificantIdentity(tc.aDesc, tc.bDesc); gotSig != tc.wantPrefixSig {
					t.Fatalf("sharedCSVPrefixHasSignificantIdentity(%q, %q) = %v, want %v",
						tc.aDesc, tc.bDesc, gotSig, tc.wantPrefixSig)
				}
			})
		}
	})
}

func TestADV71R4002_RussianGenericVocabulary(t *testing.T) {
	sptr := func(s string) *string { return &s }

	t.Run("GenericRussianDescriptionsProduceZeroSignificantTokens", func(t *testing.T) {
		genericInputs := []struct {
			name        string
			text        string
			wantMinAll  int
			wantZeroSig bool
		}{
			{"OplataUslug", "Оплата услуг", 2, true},
			{"Perevod", "Перевод", 1, true},
			{"PerevodPoSBP", "Перевод по СБП", 3, true},
			{"PerevodNaKartu", "Перевод на карту", 3, true},
			{"Popolnenie", "Пополнение", 1, true},
			{"PopolnenieSKarty", "Пополнение с карты", 2, true},
			{"Platezh_e", "Платеж", 1, true},
			{"Platezh_yo_NFC", "Платёж", 1, true},
			{"Platezh_yo_NFD", "Плате\u0308ж", 1, true},
			{"Vozvrat", "Возврат", 1, true},
			{"OperatsiyaPoKarte", "Операция по карте", 3, true},
			{"GenuineOzon", "Ozon", 1, false},
			{"MixedCyrLat_OplataOzon", "Оплата Ozon", 2, false},
		}

		for _, tc := range genericInputs {
			t.Run(tc.name, func(t *testing.T) {
				sig := TokenizeSignificantMerchant(tc.text)
				all := AllTokensExtract(tc.text)
				if len(all) < tc.wantMinAll {
					t.Fatalf("AllTokensExtract(%q) = %v (len=%d), want >= %d", tc.text, all, len(all), tc.wantMinAll)
				}
				if tc.wantZeroSig && len(sig) != 0 {
					t.Fatalf("expected 0 significant tokens for %q, got %v", tc.text, sig)
				}
				if !tc.wantZeroSig && len(sig) == 0 {
					t.Fatalf("expected non-empty significant tokens for %q, got empty", tc.text)
				}
			})
		}
	})

	t.Run("RussianGenericVsBrandedNeverMatchesOrAutoSettles", func(t *testing.T) {
		cases := []struct {
			name         string
			aMerch       *string
			aDesc        string
			bMerch       *string
			bDesc        string
			wantClass    MerchantMatchClassification
			wantConflict bool
			wantAuto     bool
		}{
			{"OplataUslug_vs_MTS", nil, "Оплата услуг", sptr("МТС"), "Оплата услуг - МТС", MerchantContradictory, false, false},
			{"OplataUslug_Identical", nil, "Оплата услуг", nil, "Оплата услуг", MerchantAmbiguous, false, false},
			{"Perevod_vs_Ivan", nil, "Перевод", nil, "Перевод - Иван", MerchantContradictory, false, false},
			{"PerevodSBP_vs_Ivan", nil, "Перевод по СБП", nil, "Перевод по СБП - Иван", MerchantContradictory, false, false},
			{"PerevodNaKartu_vs_Petr", nil, "Перевод на карту", nil, "Перевод на карту - Петр", MerchantContradictory, false, false},
			{"Popolnenie_vs_Tinkoff", nil, "Пополнение", nil, "Пополнение - Тинькофф", MerchantContradictory, false, false},
			{"Platezh_yo_vs_ZhKU", nil, "Платёж", nil, "Платёж - ЖКУ", MerchantContradictory, false, false},
			{"Vozvrat_vs_Ozon", nil, "Возврат", sptr("Ozon"), "Возврат - Ozon", MerchantContradictory, false, false},
			{"Translit_OplataUslug_vs_RuMTS", nil, "Oplata uslug", sptr("MTS"), "Оплата услуг - МТС", MerchantContradictory, false, false},
			{"Translit_Perevod_vs_Ivan", nil, "Perevod", nil, "Perevod - Ivan", MerchantContradictory, false, false},
			{"Mixed_Oplata_vs_OplataOzon", nil, "Oplata", sptr("Ozon"), "Оплата Ozon", MerchantContradictory, false, false},
			{"Genuine_OzonMoscow_vs_Ozon", sptr("Ozon"), "Оплата Ozon Москва", sptr("Ozon"), "Ozon", MerchantExactMatch, false, true},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				ev := EvaluateMerchantMatch(tc.aMerch, tc.aDesc, tc.bMerch, tc.bDesc)
				if ev.Classification != tc.wantClass || ev.HasConflictingTokens != tc.wantConflict || ev.AutoSettleEligible != tc.wantAuto {
					t.Fatalf("EvaluateMerchantMatch = %+v, want class=%v conflict=%v auto=%v",
						ev, tc.wantClass, tc.wantConflict, tc.wantAuto)
				}
				if !tc.wantAuto {
					if compat, _ := EvaluateSameStatusDuplicateMerchant(tc.aMerch, tc.aDesc, tc.bMerch, tc.bDesc, true); compat {
						if CanonicalizeDescription(tc.aDesc) != CanonicalizeDescription(tc.bDesc) ||
							CleanMerchantName(tc.aMerch) != CleanMerchantName(tc.bMerch) {
							t.Fatalf("expected EvaluateSameStatusDuplicateMerchant to fail closed for %q vs %q", tc.aDesc, tc.bDesc)
						}
					}
				}
			})
		}
	})
}
