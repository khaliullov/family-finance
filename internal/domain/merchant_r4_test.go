package domain

import "testing"

func TestADV71R3003_GenericTransactionNoiseVocabulary(t *testing.T) {
	sptr := func(s string) *string { return &s }

	t.Run("GenericDescriptionsProduceZeroSignificantTokensAndNeverAutoSettle", func(t *testing.T) {
		cases := []struct {
			name            string
			aMerch          *string
			aDesc           string
			bMerch          *string
			bDesc           string
			wantClass       MerchantMatchClassification
			wantAutoSettle  bool
			wantMinSigA     int
			wantMinSigB     int
			wantConflicting bool
		}{
			{"Transaction_Identical", nil, "Transaction", nil, "Transaction", MerchantAmbiguous, false, 0, 0, false},
			{"POS_Transaction_Identical", nil, "POS transaction", nil, "POS transaction", MerchantAmbiguous, false, 0, 0, false},
			{"Transaction_vs_POSTransaction", nil, "Transaction", nil, "POS transaction", MerchantContradictory, false, 0, 0, false},
			{"Transaction_vs_TransactionVkusVill", nil, "Transaction", sptr("VkusVill"), "Transaction - VkusVill", MerchantContradictory, false, 0, 1, false},
			{"POSTransaction_vs_POSPushkin", nil, "POS transaction", sptr("Pushkin"), "POS transaction - Pushkin", MerchantContradictory, false, 0, 1, false},
			{"Purchase_vs_PurchaseHotel", nil, "Purchase", sptr("Hotel"), "Purchase - Hotel", MerchantContradictory, false, 0, 0, false},
			{"Payment_Identical", nil, "Payment", nil, "Payment", MerchantAmbiguous, false, 0, 0, false},
			{"Russian_Operatsiya_vs_OperatsiyaOzon", nil, "Операция картой", sptr("Ozon"), "Операция Ozon", MerchantContradictory, false, 0, 1, false},
			{"Russian_Tranzaktsiya_vs_TranzaktsiyaMagnit", nil, "Транзакция", nil, "Транзакция Магнит", MerchantContradictory, false, 0, 1, false},
			{"Unspecified_vs_UnspecifiedOzon", nil, "UNSPECIFIED", nil, "UNSPECIFIED - Ozon", MerchantContradictory, false, 0, 1, false},
			{"GenuineBrand_CoffeeSpot_vs_CoffeeSpotCSV", nil, "Coffee Spot", nil, "Coffee Spot - CSV", MerchantProbableMatch, true, 1, 2, false},
			{"GenuineBrand_VkusVill_Exact", sptr("ВкусВилл"), "ВкусВилл Москва", sptr("Vkusvill"), "Vkusvill", MerchantNormalizedMatch, true, 1, 1, false},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				sigA := TokenizeSignificantMerchant(CleanMerchantName(tc.aMerch) + " " + CanonicalizeDescription(tc.aDesc))
				sigB := TokenizeSignificantMerchant(CleanMerchantName(tc.bMerch) + " " + CanonicalizeDescription(tc.bDesc))
				if len(sigA) != tc.wantMinSigA {
					t.Fatalf("sigA=%v (len=%d), want len=%d", sigA, len(sigA), tc.wantMinSigA)
				}
				if len(sigB) != tc.wantMinSigB {
					t.Fatalf("sigB=%v (len=%d), want len=%d", sigB, len(sigB), tc.wantMinSigB)
				}
				ev := EvaluateMerchantMatch(tc.aMerch, tc.aDesc, tc.bMerch, tc.bDesc)
				if ev.Classification != tc.wantClass || ev.AutoSettleEligible != tc.wantAutoSettle || ev.HasConflictingTokens != tc.wantConflicting {
					t.Fatalf("EvaluateMerchantMatch = %+v, want class=%v auto=%v conflict=%v", ev, tc.wantClass, tc.wantAutoSettle, tc.wantConflicting)
				}
			})
		}
	})

	t.Run("EvaluateSameStatusDuplicateMerchant_StrictMatrix", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			inMerch     *string
			inDesc      string
			exMerch     *string
			exDesc      string
			allowBridge bool
			wantOK      bool
			wantConf    bool
		}{
			{"PurchaseNil_vs_PurchaseVkusVillEmpty", sptr(""), "Purchase - VkusVill", nil, "Purchase", true, false, true},
			{"PurchaseHotelNil_vs_PurchaseVkusVillEmpty", sptr(""), "Purchase - VkusVill", nil, "Purchase - Hotel", true, false, true},
			{"PurchaseShop_vs_PurchaseVkusVillShop", sptr("Shop"), "Purchase - VkusVill", sptr("Shop"), "Purchase", true, false, true},
			{"CoffeeShopHotel_vs_CoffeeShopVkusVill", nil, "Coffee Shop - VkusVill", nil, "Coffee Shop - Hotel", true, false, true},
			{"Transaction_vs_TransactionVkusVill", nil, "Transaction - VkusVill", nil, "Transaction", true, false, true},
			{"YandexMarket_vs_YandexTaxi", sptr("Yandex"), "Yandex.Taxi", sptr("Yandex"), "Yandex.Market", true, false, true},
			{"CoffeeSpot_vs_CoffeeSpotCSV_AllowedWithBridge", nil, "Coffee Spot", nil, "Coffee Spot - CSV", true, true, false},
			{"CoffeeSpot_vs_CoffeeSpotCSV_BlockedWithoutBridge", nil, "Coffee Spot", nil, "Coffee Spot - CSV", false, false, true},
			{"Purchase_ExactIdenticalDuplicate", nil, "Purchase", nil, "Purchase", true, true, false},
			{"NumericBrand_366_vs_366Rigla_AmbiguousFailsClosed", nil, "36.6", nil, "36.6 Rigla", true, false, false},
			{"BakeryCategoryOnly_vs_BakeryCard_NoBrand", nil, "Bakery", nil, "Bakery - Card", true, false, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ok, conf := EvaluateSameStatusDuplicateMerchant(tc.inMerch, tc.inDesc, tc.exMerch, tc.exDesc, tc.allowBridge)
				if ok != tc.wantOK || conf != tc.wantConf {
					t.Fatalf("got (ok=%v, conf=%v), want (ok=%v, conf=%v)", ok, conf, tc.wantOK, tc.wantConf)
				}
			})
		}
	})
}
