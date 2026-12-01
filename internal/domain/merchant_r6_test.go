package domain

import (
	"reflect"
	"testing"
)

func TestADV71R5001_RussianBankingBoilerplateMatrix(t *testing.T) {
	sptr := func(s string) *string { return &s }

	t.Run("AllGenericRussianDescriptionsHaveZeroSignificantTokensAndNonEmptyAllTokens", func(t *testing.T) {
		cases := []struct {
			name    string
			text    string
			wantAll []string
		}{
			// Exact reported R5 gaps
			{"Reported_OplataZhKU", "Оплата ЖКУ", []string{"oplata", "zhku"}},
			{"Reported_SpisanieSredstv", "Списание средств", []string{"spisanie", "sredstv"}},
			{"Reported_SnyatieNalichnykh", "Снятие наличных", []string{"snyatie", "nalichnykh"}},
			{"Reported_VkhodyashchiyPerevod", "Входящий перевод", []string{"vkhodyashchiy", "perevod"}},
			{"Reported_IskhodyashchiyPerevod", "Исходящий перевод", []string{"iskhodyashchiy", "perevod"}},
			{"Reported_VozvratPokupki", "Возврат покупки", []string{"vozvrat", "pokupki"}},
			{"Reported_KomissiyaBanka", "Комиссия банка", []string{"komissiya", "banka"}},
			// Previously fixed cases
			{"Prev_OplataUslug", "Оплата услуг", []string{"oplata", "uslug"}},
			{"Prev_Perevod", "Перевод", []string{"perevod"}},
			{"Prev_PerevodPoSBP", "Перевод по СБП", []string{"perevod", "po", "sbp"}},
			{"Prev_PerevodNaKartu", "Перевод на карту", []string{"perevod", "na", "kartu"}},
			{"Prev_Popolnenie", "Пополнение", []string{"popolnenie"}},
			{"Prev_Platezh_Yo", "Платёж", []string{"platezh"}},
			{"Prev_Platezh_E", "Платеж", []string{"platezh"}},
			{"Prev_Vozvrat", "Возврат", []string{"vozvrat"}},
			{"Prev_Komissiya", "Комиссия", []string{"komissiya"}},
			// Additional §3.4 generic cases
			{"Add_VnesenieSredstv", "Внесение средств", []string{"vnesenie", "sredstv"}},
			{"Add_VydachaNalichnykh", "Выдача наличных", []string{"vydacha", "nalichnykh"}},
			{"Add_OplataTovarov", "Оплата товаров", []string{"oplata", "tovarov"}},
			{"Add_PerevodMezhduSchetami", "Перевод между счетами", []string{"perevod", "mezhdu", "schetami"}},
			{"Add_NachislenieProtsentov", "Начисление процентов", []string{"nachislenie", "protsentov"}},
			{"Add_VkhodyashchiyPerevodSredstv", "Входящий перевод средств", []string{"vkhodyashchiy", "perevod", "sredstv"}},
			{"Add_IskhodyashchiyPerevodNaKartu", "Исходящий перевод на карту", []string{"iskhodyashchiy", "perevod", "na", "kartu"}},
			{"Add_PokupkaTovarov", "Покупка товаров", []string{"pokupka", "tovarov"}},
			{"Add_SpisanieZaUslugi", "Списание за услуги", []string{"spisanie", "za", "uslugi"}},
			{"Add_OperatsiyaPoSchetu", "Операция по счёту", []string{"operatsiya", "po", "schetu"}},
			{"Add_OperatsiyaPoKarte", "Операция по карте", []string{"operatsiya", "po", "karte"}},
			{"Add_PerevodSoScheta", "Перевод со счета", []string{"perevod", "so", "scheta"}},
			{"Add_PerevodSKarty", "Перевод с карты", []string{"perevod", "karty"}},
			{"Add_PlatezhZaZhKU", "Платеж за ЖКУ", []string{"platezh", "za", "zhku"}},
			{"Add_KomissiyaZaPerevod", "Комиссия за перевод", []string{"komissiya", "za", "perevod"}},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				gotAll := AllTokensExtract(tc.text)
				wantSet := make(map[string]struct{}, len(tc.wantAll))
				for _, w := range tc.wantAll {
					wantSet[w] = struct{}{}
				}
				if !reflect.DeepEqual(gotAll, wantSet) {
					t.Fatalf("AllTokensExtract(%q) = %v, want %v", tc.text, gotAll, wantSet)
				}
				gotSig := TokenizeSignificantMerchant(tc.text)
				if len(gotSig) != 0 {
					t.Fatalf("TokenizeSignificantMerchant(%q) = %v, want empty (all noise/category)", tc.text, gotSig)
				}
				// Even identical generic description fails settlement identity (MerchantAmbiguous, AutoSettleEligible=false)
				ev := EvaluateMerchantMatch(nil, tc.text, nil, tc.text)
				if ev.Classification != MerchantAmbiguous || ev.HasConflictingTokens || ev.AutoSettleEligible {
					t.Fatalf("EvaluateMerchantMatch(self %q) = %+v, want MerchantAmbiguous/no-conflict/AutoSettle=false", tc.text, ev)
				}
			})
		}
	})

	t.Run("GenericRussianAndTrailingNumbersFailClosedAgainstBranded", func(t *testing.T) {
		cases := []struct {
			name        string
			aMerch      *string
			aDesc       string
			bMerch      *string
			bDesc       string
			wantClass   MerchantMatchClassification
			wantAuto    bool
			wantSame    bool
			wantSigPref bool
		}{
			{"OplataZhKU_vs_Mosenergosbyt", nil, "Оплата ЖКУ", nil, "Оплата ЖКУ - Мосэнергосбыт", MerchantContradictory, false, false, false},
			{"SpisanieSredstv_vs_MTS", nil, "Списание средств", sptr("МТС"), "Списание средств - МТС", MerchantContradictory, false, false, false},
			{"SnyatieNalichnykh_vs_VTB", nil, "Снятие наличных", nil, "Снятие наличных - ВТБ", MerchantContradictory, false, false, false},
			{"VkhodyashchiyPerevod_vs_Ivan", nil, "Входящий перевод", nil, "Входящий перевод - Иван", MerchantContradictory, false, false, false},
			{"IskhodyashchiyPerevod_vs_Petr", nil, "Исходящий перевод", nil, "Исходящий перевод - Петр", MerchantContradictory, false, false, false},
			{"VozvratPokupki_vs_Ozon", nil, "Возврат покупки", sptr("Ozon"), "Возврат покупки - Ozon", MerchantContradictory, false, false, false},
			{"KomissiyaBanka_vs_VTB", nil, "Комиссия банка", nil, "Комиссия банка - ВТБ", MerchantContradictory, false, false, false},
			{"VnesenieSredstv_vs_Alfa", nil, "Внесение средств", nil, "Внесение средств - Альфа", MerchantContradictory, false, false, false},
			{"VydachaNalichnykh_vs_Gazprom", nil, "Выдача наличных", nil, "Выдача наличных - Газпром", MerchantContradictory, false, false, false},
			{"OplataTovarov_vs_Pyaterochka", nil, "Оплата товаров", sptr("Пятёрочка"), "Оплата товаров - Пятёрочка", MerchantContradictory, false, false, false},
			{"PerevodMezhduSchetami_vs_Ivan", nil, "Перевод между счетами", nil, "Перевод между счетами - Иван", MerchantContradictory, false, false, false},
			{"NachislenieProtsentov_vs_Tinkoff", nil, "Начисление процентов", nil, "Начисление процентов - Тинькофф", MerchantContradictory, false, false, false},
			{"OperatsiyaPoSchetu_vs_MTS", nil, "Операция по счёту", nil, "Операция по счёту - МТС", MerchantContradictory, false, false, false},
			{"PerevodSoScheta_vs_Sber", nil, "Перевод со счета", nil, "Перевод со счета - Сбер", MerchantContradictory, false, false, false},
			{"PlatezhZaZhKU_vs_GKU", nil, "Платеж за ЖКУ", nil, "Платеж за ЖКУ - МосОблЕИРЦ", MerchantContradictory, false, false, false},
			{"KomissiyaZaPerevod_vs_Ozon", nil, "Комиссия за перевод", nil, "Комиссия за перевод - Ozon", MerchantContradictory, false, false, false},
			{"Translit_OplataZhKU_vs_Mosenergosbyt", nil, "Oplata ZhKU", nil, "Оплата ЖКУ - Мосэнергосбыт", MerchantContradictory, false, false, false},
			{"Translit_SpisanieSredstv_vs_MTS", nil, "Spisanie sredstv", sptr("MTS"), "Списание средств - МТС", MerchantContradictory, false, false, false},
			{"MixedCyrLat_Oplata_vs_MTS", nil, "Оплата", sptr("MTS"), "Oplata - MTS", MerchantContradictory, false, false, false},
			{"GenericWithTrailingDigits_OplataZhKU_12345", nil, "Оплата ЖКУ 12345", nil, "Оплата ЖКУ 12345 - Мосэнергосбыт", MerchantAmbiguous, false, false, false},
			{"GenericWithTrailingDigits_PerevodSBP_999", nil, "Перевод по СБП 999", nil, "Перевод по СБП 999 - Иван", MerchantAmbiguous, false, false, false},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				ev := EvaluateMerchantMatch(tc.aMerch, tc.aDesc, tc.bMerch, tc.bDesc)
				if ev.Classification != tc.wantClass || ev.AutoSettleEligible != tc.wantAuto {
					t.Fatalf("EvaluateMerchantMatch(%q vs %q) = %+v, want class=%v auto=%v",
						tc.aDesc, tc.bDesc, ev, tc.wantClass, tc.wantAuto)
				}
				compat, _ := EvaluateSameStatusDuplicateMerchant(tc.aMerch, tc.aDesc, tc.bMerch, tc.bDesc, true)
				if compat != tc.wantSame {
					t.Fatalf("EvaluateSameStatusDuplicateMerchant(%q vs %q) = %v, want %v", tc.aDesc, tc.bDesc, compat, tc.wantSame)
				}
				if gotSig := sharedCSVPrefixHasSignificantIdentity(tc.aDesc, tc.bDesc); gotSig != tc.wantSigPref {
					t.Fatalf("sharedCSVPrefixHasSignificantIdentity(%q, %q) = %v, want %v", tc.aDesc, tc.bDesc, gotSig, tc.wantSigPref)
				}
			})
		}
	})

	t.Run("PositiveControls_GenuineRussianMerchantsPreserved", func(t *testing.T) {
		posCases := []struct {
			name          string
			aMerch        *string
			aDesc         string
			bMerch        *string
			bDesc         string
			wantSigTokens []string
			wantClass     MerchantMatchClassification
			wantConflict  bool
			wantAuto      bool
		}{
			{"MTS", sptr("МТС"), "Оплата услуг МТС", sptr("МТС"), "Оплата услуг МТС - СБП", []string{"mts"}, MerchantExactMatch, false, true},
			{"VkusVill", sptr("ВкусВилл"), "Покупка ВкусВилл", sptr("VkusVill"), "VkusVill - Картой", []string{"vkusvill"}, MerchantNormalizedMatch, false, true},
			{"Pushkin", nil, "Оплата Пушкин", nil, "Пушкин - Москва", []string{"pushkin"}, MerchantNormalizedMatch, false, true},
			{"YandexMarket_Same", sptr("Яндекс.Маркет"), "Яндекс Маркет", sptr("Яндекс.Маркет"), "Яндекс.Маркет - Заказ", []string{"yandeks"}, MerchantProbableMatch, false, true},
			{"YandexTaxi_Same", sptr("Яндекс.Такси"), "Яндекс Такси", sptr("Яндекс.Такси"), "Яндекс.Такси - Поездка", []string{"yandeks"}, MerchantProbableMatch, false, true},
			{"Rigla366", nil, "Ригла 36.6", nil, "Ригла 36.6 - Чек", []string{"rigla", "36"}, MerchantProbableMatch, false, true},
			{"TinkoffBank_SharesGenericBankWordWithBrand", sptr("Тинькофф Банк"), "Пополнение Тинькофф Банк", sptr("Тинькофф Банк"), "Пополнение Тинькофф Банк - Карта", []string{"tinkoff"}, MerchantExactMatch, false, true},
			// Negative control ensuring Sber Bank vs Sber Market retains qualifier conflict
			{"YandexMarket_vs_YandexTaxi_ConflictPreserved", sptr("Яндекс"), "Яндекс Маркет", sptr("Яндекс"), "Яндекс Такси", []string{"yandeks"}, MerchantAmbiguous, true, false},
		}

		for _, tc := range posCases {
			t.Run(tc.name, func(t *testing.T) {
				sigA := TokenizeSignificantMerchant(CleanMerchantName(tc.aMerch) + " " + CanonicalizeDescription(tc.aDesc))
				wantSig := make(map[string]struct{}, len(tc.wantSigTokens))
				for _, tok := range tc.wantSigTokens {
					wantSig[tok] = struct{}{}
				}
				if !reflect.DeepEqual(sigA, wantSig) {
					t.Fatalf("sigTokens = %v, want %v", sigA, wantSig)
				}
				ev := EvaluateMerchantMatch(tc.aMerch, tc.aDesc, tc.bMerch, tc.bDesc)
				if ev.Classification != tc.wantClass || ev.HasConflictingTokens != tc.wantConflict || ev.AutoSettleEligible != tc.wantAuto {
					t.Fatalf("EvaluateMerchantMatch = %+v, want class=%v conflict=%v auto=%v",
						ev, tc.wantClass, tc.wantConflict, tc.wantAuto)
				}
			})
		}
	})
}
