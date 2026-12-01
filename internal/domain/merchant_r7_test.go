package domain

import (
	"reflect"
	"testing"
)

func TestADV71R6001_RussianNarrativeMorphologyAndClassification(t *testing.T) {
	sptr := func(s string) *string { return &s }

	t.Run("ReportedR6Phrases_ZeroSignificantTokensAndFailClosed", func(t *testing.T) {
		phrases := []string{
			// Exact R6 report list & core inflected banking narratives
			"Оплата за интернет",
			"Оплата мобильной связи",
			"Зачисление зарплаты",
			"Перевод по номеру телефона",
			"Плата за обслуживание",
			"Оплата кредита",
			"Погашение кредита",
			"Перевод себе",
			"Оплата заказа",
			"Возврат денежных средств",
			"Оплата по QR",
			"Оплата штрафа",
			"Оплата налогов",
			"Оплата госпошлины",
			"Начисление кэшбэка",
			"Выплата процентов",
			"Отмена покупки",
			"Безналичная оплата",
			"Внутренняя операция",
			"Входящей операции",
			"Списанием средств",
			"Комиссией банка",
			"Оплата телефона",
			"Пополнение баланса",
			"Перевод физлицу",
			"Перевод физическому лицу",
			"Перевод между своими счетами",
			"Возврат товара",
			"Оплата за связь",
			"Выплата",
			// Extended banking boilerplate matrix
			"Оплата интернета",
			"Оплата связи",
			"Перевод на баланс телефона",
			"Пополнение счёта",
			"Списание комиссии",
			"Удержание комиссии",
			"Погашение задолженности",
			"Оплата ипотеки",
			"Оплата тарифа",
			"Оплата подписки",
			"Оплата проезда",
			"Оплата квитанции",
			"Оплата аренды",
			"Оплата страховки",
			"Оплата обучения",
			"Перечисление средств",
			"Поступление средств",
			"Списание пени",
			"Компенсация",
			"Конвертация",
			"Авторизация по карте",
			"Выплата зарплаты",
			"Перевод по QR СБП",
			"Оплата мобильного телефона",
			"Перевод собственных средств",
			"Возврат средств по операции",
			"Списание платы за обслуживание",
			"Комиссия за смс",
			"Оплата коммунальных услуг",
		}

		for _, phrase := range phrases {
			t.Run(phrase, func(t *testing.T) {
				an := AnalyzeNarrative(phrase)
				if len(an.SignificantTokens) != 0 {
					t.Fatalf("AnalyzeNarrative(%q).SignificantTokens = %+v, want empty", phrase, an.SignificantTokens)
				}
				if an.HasSufficientIdentity {
					t.Fatalf("AnalyzeNarrative(%q).HasSufficientIdentity = true, want false", phrase)
				}
				if an.PhraseClass != NarrativeGenericPhrase && an.PhraseClass != NarrativeGenericOnly {
					t.Fatalf("AnalyzeNarrative(%q).PhraseClass = %q, want generic_phrase or generic_only", phrase, an.PhraseClass)
				}
				if len(an.ReasonCodes) == 0 {
					t.Fatalf("AnalyzeNarrative(%q).ReasonCodes empty", phrase)
				}
				if sig := TokenizeSignificantMerchant(phrase); len(sig) != 0 {
					t.Fatalf("TokenizeSignificantMerchant(%q) = %v, want empty", phrase, sig)
				}
				if all := AllTokensExtract(phrase); len(all) == 0 {
					t.Fatalf("AllTokensExtract(%q) = empty, want preserved tokens", phrase)
				}

				// Identical self-match must fail closed (never auto-settle)
				evSelf := EvaluateMerchantMatch(nil, phrase, nil, phrase)
				if evSelf.Classification != MerchantAmbiguous || evSelf.AutoSettleEligible {
					t.Fatalf("EvaluateMerchantMatch(self %q) = %+v, want MerchantAmbiguous/AutoSettle=false", phrase, evSelf)
				}

				// Match against branded CSV suffix must fail closed (MerchantContradictory)
				branded := phrase + " - Ростелеком"
				evBranded := EvaluateMerchantMatch(nil, phrase, sptr("Ростелеком"), branded)
				if evBranded.Classification != MerchantContradictory || evBranded.AutoSettleEligible {
					t.Fatalf("EvaluateMerchantMatch(%q vs %q) = %+v, want MerchantContradictory/AutoSettle=false", phrase, branded, evBranded)
				}

				// CSV fallback MerchantName = Описание must also fail closed against distinct merchant
				evFallback := EvaluateMerchantMatch(sptr(phrase), phrase, sptr("Ростелеком"), branded)
				if evFallback.Classification != MerchantContradictory || evFallback.AutoSettleEligible {
					t.Fatalf("EvaluateMerchantMatch(fallback %q vs %q) = %+v, want MerchantContradictory/AutoSettle=false", phrase, branded, evFallback)
				}

				// Same-status suppression must reject cross-merchant CSV comment bridge
				if compat, conf := EvaluateSameStatusDuplicateMerchant(nil, phrase, sptr("Ростелеком"), branded, true); compat || !conf {
					t.Fatalf("EvaluateSameStatusDuplicateMerchant(%q vs %q) = (%v, %v), want (false, true)", phrase, branded, compat, conf)
				}
			})
		}
	})
}

func TestADV71R6001_RussianMorphologyInflectionParadigms(t *testing.T) {
	cases := []struct {
		name      string
		forms     []string
		wantCanon string
	}{
		{"Oplata", []string{"Оплата", "Оплаты", "Оплате", "Оплату", "Оплатой", "Оплат"}, "oplata"},
		{"Vyplata", []string{"Выплата", "Выплаты", "Выплате", "Выплату", "Выплатой"}, "vyplata"},
		{"Spisanie", []string{"Списание", "Списания", "Списанию", "Списанием", "Списании"}, "spisanie"},
		{"Zachislenie", []string{"Зачисление", "Зачисления", "Зачислению", "Зачислением", "Зачислении"}, "zachislenie"},
		{"Komissiya", []string{"Комиссия", "Комиссии", "Комиссию", "Комиссией"}, "komissiya"},
		{"Operatsiya", []string{"Операция", "Операции", "Операцию", "Операцией", "Операций"}, "operatsiya"},
		{"Tranzaktsiya", []string{"Транзакция", "Транзакции", "Транзакцию", "Транзакцией", "Транзакций"}, "tranzaktsiya"},
		{"Vkhodyashchiy", []string{"Входящий", "Входящая", "Входящее", "Входящей", "Входящего", "Входящему"}, "vkhodyashchiy"},
		{"Beznalichnyy", []string{"Безналичный", "Безналичная", "Безналичное", "Безналичной", "Безналичных"}, "beznalichnyy"},
		{"Vnutrenniy", []string{"Внутренний", "Внутренняя", "Внутреннее", "Внутренней", "Внутреннего"}, "vnutrenniy"},
		{"Bank_Qualifier", []string{"Банк", "Банка", "Банку", "Банком", "Банки", "Банков"}, "bank"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, form := range tc.forms {
				an := AnalyzeNarrative(form)
				if len(an.SignificantTokens) != 0 {
					t.Fatalf("AnalyzeNarrative(%q).SignificantTokens = %+v, want empty", form, an.SignificantTokens)
				}
				if !reflect.DeepEqual(an.CanonicalTokens, []string{tc.wantCanon}) {
					t.Fatalf("AnalyzeNarrative(%q).CanonicalTokens = %v, want [%q]", form, an.CanonicalTokens, tc.wantCanon)
				}
			}
		})
	}
}

func TestADV71R6001_TransliterationAndMixedScriptMatrix(t *testing.T) {
	sptr := func(s string) *string { return &s }

	translitCases := []struct {
		name     string
		phrase   string
		branded  string
		wantZero bool
	}{
		{"OplataZaInternet", "oplata za internet", "oplata za internet - Ozon", true},
		{"ViplataProtsentov", "viplata protsentov", "Выплата процентов - Сбер", true},
		{"VyplataProcentov", "vyplata procentov", "Выплата процентов - ВТБ", true},
		{"OplataMobilnoySvyazi", "oplata mobilnoy svyazi", "Оплата мобильной связи - МТС", true},
		{"ZachislenieZarplaty", "zachislenie zarplaty", "Зачисление зарплаты - ООО Альфа", true},
		{"PerevodPoNomeruTelefona", "perevod po nomeru telefona", "Перевод по номеру телефона - Иван", true},
		{"PlataZaObsluzhivanie", "plata za obsluzhivanie", "Плата за обслуживание - ТБанк", true},
		{"PogashenieKredita", "pogashenie kredita", "Погашение кредита - Сбер", true},
		{"VkhodyashcheyOperatsii", "vkhodyashchey operatsii", "Входящей операции - Петр", true},
		{"SpisaniemSredstv", "spisaniem sredstv", "Списанием средств - Альфа", true},
		{"KomissieyBanka", "komissiey banka", "Комиссией банка - ВТБ", true},
		{"NachislenieKeshbeka", "nachislenie keshbeka", "Начисление кэшбэка - ЯПэй", true},
		{"OplataShtrafa", "oplata shtrafa", "Оплата штрафа - ГИБДД", true},
		{"OplataNalogov", "oplata nalogov", "Оплата налогов - ФНС", true},
		{"OplataGosposhliny", "oplata gosposhliny", "Оплата госпошлины - МВД", true},
	}

	for _, tc := range translitCases {
		t.Run(tc.name, func(t *testing.T) {
			an := AnalyzeNarrative(tc.phrase)
			if tc.wantZero && len(an.SignificantTokens) != 0 {
				t.Fatalf("AnalyzeNarrative(%q).SignificantTokens = %+v, want empty", tc.phrase, an.SignificantTokens)
			}
			ev := EvaluateMerchantMatch(nil, tc.phrase, nil, tc.branded)
			if ev.Classification != MerchantContradictory || ev.AutoSettleEligible {
				t.Fatalf("EvaluateMerchantMatch(%q vs %q) = %+v, want MerchantContradictory/no auto-settle", tc.phrase, tc.branded, ev)
			}
		})
	}

	t.Run("MixedScriptHomoglyphs_NeverAutoSettle", func(t *testing.T) {
		ev := EvaluateMerchantMatch(sptr("ОZОN"), "ОZОN", sptr("OZON"), "OZON")
		if ev.AutoSettleEligible || ev.Classification != MerchantAmbiguous {
			t.Fatalf("mixed Cyrillic/Latin homoglyph must route to MerchantAmbiguous, got %+v", ev)
		}
	})
}

func TestADV71R7_MerchantCollisionAndPreservationMatrix(t *testing.T) {
	sptr := func(s string) *string { return &s }

	t.Run("MerchantsContainingBankingVocabulary_PreservedOutsideOperationContext", func(t *testing.T) {
		cases := []struct {
			name       string
			aMerch     *string
			aDesc      string
			bMerch     *string
			bDesc      string
			wantSigA   []string
			wantClass  MerchantMatchClassification
			wantAuto   bool
			wantCompat bool
		}{
			{
				"InternetPlus_StandaloneVsCSV",
				sptr("Интернет Плюс"), "Интернет Плюс",
				sptr("Интернет Плюс"), "Оплата за интернет - Интернет Плюс",
				[]string{"internet", "plyus"}, MerchantExactMatch, true, true,
			},
			{
				"SvyazBank_StandaloneVsPokupka",
				sptr("Связь Банк"), "Покупка Связь Банк",
				sptr("Связь Банк"), "Связь Банк - Москва",
				[]string{"svyaz"}, MerchantExactMatch, true, true,
			},
			{
				"BystrayaOplata_StandaloneVsMoscow",
				sptr("Быстрая Оплата"), "Быстрая Оплата",
				sptr("Быстрая Оплата"), "Быстрая Оплата - Москва",
				[]string{"bystraya"}, MerchantExactMatch, true, true,
			},
			{
				"TelefonRu_PreservedWithoutOpHead",
				sptr("Телефон.ру"), "Телефон.ру",
				sptr("Telefon.ru"), "Telefon.ru - Card",
				[]string{"telefon"}, MerchantNormalizedMatch, true, true,
			},
			{
				"KreditPlus_PreservedWithoutOpHead",
				sptr("Кредит Плюс"), "Кредит Плюс",
				sptr("Кредит Плюс"), "Кредит Плюс - Оплата",
				[]string{"kredit", "plyus"}, MerchantExactMatch, true, true,
			},
			{
				"VkusVill_PositiveControl",
				sptr("ВкусВилл"), "Покупка ВкусВилл",
				sptr("VkusVill"), "VkusVill - Картой",
				[]string{"vkusvill"}, MerchantNormalizedMatch, true, true,
			},
			{
				"MTS_PositiveControl",
				sptr("МТС"), "Оплата услуг МТС",
				sptr("МТС"), "Оплата услуг МТС - СБП",
				[]string{"mts"}, MerchantExactMatch, true, true,
			},
			{
				"Pushkin_PositiveControl",
				nil, "Оплата Пушкин",
				nil, "Пушкин - Москва",
				[]string{"pushkin"}, MerchantNormalizedMatch, true, true,
			},
			{
				"YandexMarket_WithZakazSuffix",
				sptr("Яндекс.Маркет"), "Яндекс Маркет",
				sptr("Яндекс.Маркет"), "Яндекс.Маркет - Заказ",
				[]string{"yandeks"}, MerchantProbableMatch, true, true,
			},
			{
				"HotelDeposit_DepositPreserved",
				sptr("Hotel Deposit"), "Hotel Deposit",
				sptr("Hotel Deposit"), "Hotel Deposit - Card",
				[]string{"deposit"}, MerchantExactMatch, true, true,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				anA := AnalyzeMerchantInputs(tc.aMerch, tc.aDesc)
				sigMap := make(map[string]struct{}, len(anA.SignificantTokens))
				for _, info := range anA.SignificantTokens {
					sigMap[info.Norm] = struct{}{}
				}
				wantSet := make(map[string]struct{}, len(tc.wantSigA))
				for _, w := range tc.wantSigA {
					wantSet[w] = struct{}{}
				}
				if !reflect.DeepEqual(sigMap, wantSet) {
					t.Fatalf("AnalyzeMerchantInputs(%v, %q) sig=%v, want %v", tc.aMerch, tc.aDesc, sigMap, wantSet)
				}
				ev := EvaluateMerchantMatch(tc.aMerch, tc.aDesc, tc.bMerch, tc.bDesc)
				if ev.Classification != tc.wantClass || ev.AutoSettleEligible != tc.wantAuto {
					t.Fatalf("EvaluateMerchantMatch = %+v, want class=%v auto=%v", ev, tc.wantClass, tc.wantAuto)
				}
				compat, _ := EvaluateSameStatusDuplicateMerchant(tc.aMerch, tc.aDesc, tc.bMerch, tc.bDesc, true)
				if compat != tc.wantCompat {
					t.Fatalf("EvaluateSameStatusDuplicateMerchant = %v, want %v", compat, tc.wantCompat)
				}
			})
		}
	})

	t.Run("MerchantsNeverConfusedWithGenericNarrativesOrDifferentBrands", func(t *testing.T) {
		negCases := []struct {
			name   string
			aMerch *string
			aDesc  string
			bMerch *string
			bDesc  string
		}{
			{"InternetPlus_vs_GenericOplataZaInternet", sptr("Интернет Плюс"), "Интернет Плюс", nil, "Оплата за интернет"},
			{"SvyazBank_vs_OplataMobilnoySvyazi", sptr("Связь Банк"), "Связь Банк", nil, "Оплата мобильной связи"},
			{"SvyazBank_vs_SvyazCity", sptr("Связь Банк"), "Связь Банк", sptr("Связь Сити"), "Связь Сити"},
			{"BystrayaOplata_vs_GenericOplata", sptr("Быстрая Оплата"), "Быстрая Оплата", nil, "Оплата"},
			{"BystrayaOplata_vs_Alfa", sptr("Быстрая Оплата"), "Быстрая Оплата", sptr("Альфа"), "ООО Альфа"},
			{"OplataRu_vs_GenericOplata", sptr("Оплата.ру"), "Оплата.ру", nil, "Оплата"},
			{"OplataRu_vs_OplataPlus", sptr("Оплата.ру"), "Оплата.ру", sptr("Оплата Плюс"), "Оплата Плюс"},
			{"OplataRu_vs_Self", sptr("Оплата.ру"), "Оплата.ру", sptr("Оплата.ру"), "Оплата.ру"},
			{"SberBank_vs_SberMarket", sptr("Sber"), "Sber Bank", sptr("Sber"), "Sber Market"},
		}
		for _, tc := range negCases {
			t.Run(tc.name, func(t *testing.T) {
				ev := EvaluateMerchantMatch(tc.aMerch, tc.aDesc, tc.bMerch, tc.bDesc)
				if ev.AutoSettleEligible {
					t.Fatalf("%s: unexpectedly AutoSettleEligible=true (%+v)", tc.name, ev)
				}
			})
		}
	})
}

func TestADV71R7_UnseenGenericOperationNarrativesFailClosed(t *testing.T) {
	sptr := func(s string) *string { return &s }

	cases := []struct {
		name   string
		aMerch *string
		aDesc  string
		bMerch *string
		bDesc  string
	}{
		{"OplataNeznakomogoSbora_vs_Lukoil_Nil", nil, "Оплата незнакомого сбора", nil, "Оплата незнакомого сбора - Лукойл"},
		{"OplataNeznakomogoSbora_vs_Lukoil_CSVFallback", sptr("Оплата незнакомого сбора"), "Оплата незнакомого сбора", sptr("Лукойл"), "Оплата незнакомого сбора - Лукойл"},
		{"OplataNeznakomogoSbora_ReversedOrder", nil, "Оплата незнакомого сбора - Лукойл", nil, "Оплата незнакомого сбора"},
		{"SpisanieNeponyatnogoVznosa_vs_Sber", nil, "Списание непонятного взноса", sptr("Сбер"), "Списание непонятного взноса - Сбер"},
		{"PerevodKakogotoNachisleniya_vs_Pyaterochka", nil, "Перевод какогото начисления", nil, "Перевод какогото начисления - Пятёрочка"},
		{"OplataNeznakomogoDokumenta_vs_Lukoil", nil, "Оплата незнакомого документа", nil, "Оплата незнакомого документа - Лукойл"},
		{"AvtorizatsiyaNeizvSummy_vs_Ozon", nil, "Авторизация неизвестной суммы", nil, "Авторизация неизвестной суммы - Ozon"},
		{"HoldNeizvSummy_vs_Ozon", nil, "Hold неизвестной суммы", nil, "Hold неизвестной суммы - Ozon"},
		{"AuthNeizvSummy_vs_Ozon", nil, "Auth неизвестной суммы", nil, "Auth неизвестной суммы - Ozon"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ev := EvaluateMerchantMatch(tc.aMerch, tc.aDesc, tc.bMerch, tc.bDesc)
			if ev.AutoSettleEligible {
				t.Fatalf("%s: EvaluateMerchantMatch allowed auto-settle on unseen op narrative prefix: %+v", tc.name, ev)
			}
			if ev.Classification >= MerchantProbableMatch {
				t.Fatalf("%s: EvaluateMerchantMatch classification = %v, want < MerchantProbableMatch", tc.name, ev.Classification)
			}
			compat, _ := EvaluateSameStatusDuplicateMerchant(tc.aMerch, tc.aDesc, tc.bMerch, tc.bDesc, true)
			if compat {
				t.Fatalf("%s: EvaluateSameStatusDuplicateMerchant suppressed unseen op narrative CSV suffix", tc.name)
			}
			if sharedCSVPrefixHasSignificantIdentity(tc.aDesc, tc.bDesc) {
				t.Fatalf("%s: sharedCSVPrefixHasSignificantIdentity returned true for op-headed prefix", tc.name)
			}
		})
	}
}

func TestADV71R7_NumericAndQualifierContradictions(t *testing.T) {
	sptr := func(s string) *string { return &s }

	if ev := EvaluateMerchantMatch(sptr("585"), "585", sptr("585"), "585"); !ev.AutoSettleEligible || ev.Classification != MerchantExactMatch {
		t.Fatalf("585 exact numeric should settle, got %+v", ev)
	}
	if ev := EvaluateMerchantMatch(nil, "36.6", nil, "36.6 - Card"); ev.AutoSettleEligible || ev.Classification != MerchantAmbiguous {
		t.Fatalf("36.6 vs Card must fail closed, got %+v", ev)
	}
	if ev := EvaluateMerchantMatch(sptr("Sber Bank"), "Sber Bank", sptr("Sber"), "Sber Банка"); !ev.AutoSettleEligible {
		t.Fatalf("canonicalized Russian inflection of Bank qualifier should match English Bank: %+v", ev)
	}
	if ev := EvaluateMerchantMatch(sptr("Sber"), "Sber Банка", sptr("Sber"), "Sber Market"); ev.AutoSettleEligible || !ev.HasConflictingTokens {
		t.Fatalf("Sber Банка vs Sber Market must retain qualifier conflict: %+v", ev)
	}
}

func TestADV71R7_AuditorRegressionProbes_001To004(t *testing.T) {
	sptr := func(s string) *string { return &s }

	t.Run("ADV71R7_001_002_003_004_GenericPhrasesFailClosed", func(t *testing.T) {
		phrases := []string{
			// ADV-71R7-001: verbal noun plural obliques, velar -skiy/-oe/-oy/-om, neuter -o, uslugoy/dostavok/aptek
			"Списаниями со счёта",
			"Зачислениям на карту",
			"Начислениями процентов",
			"Поступлениями средств",
			"Удержаниями налогов",
			"Погашениями задолженности",
			"Физическое лицо",
			"Юридическое лицо",
			"Физической карте",
			"Юридической услуги",
			"Физическом лице",
			"Юридическом лице",
			"Перевод на физлицо",
			"Перевод на юрлицо",
			"Оплата услугой",
			"Оплата доставок",
			"Сеть аптек", // note "set" stays significant; let's check "Аптек" separately below
			// ADV-71R7-002: authorization & hold phrases
			"Авторизация заказа",
			"Авторизация подписки",
			"Авторизация по номеру телефона",
			"Hold заказа",
			"Auth подписки",
			// ADV-71R7-003: alternative Latin transliterations
			"oplati za svyaz",
			"komissia banka",
			"operacia po schetu",
			"tranzakcia po karte",
			"vyplata procentnyh nachisleniy",
			"perevod fizlicu",
			"perevod fizicheskomu licu",
			"vhodyaschih operaciy",
			"ishodyaschiy perevod",
			"oplata strahovki",
			"oplata strahovaniya",
			"spisanie s karti",
			"zachislenie zarplati",
			// ADV-71R7-004: missing common Russian banking terms
			"Перевод денег",
			"Возврат денег",
			"Снятие денег",
			"Оформление подписки",
			"Расход по карте",
			"Сбор за обслуживание",
			"Автоплатёж",
			"Автооплата связи",
			"Снятие в банкомате",
			"Перевод по реквизитам",
			"Покупка валюты",
			"Пополнение вклада",
		}
		for _, p := range phrases {
			if p == "Сеть аптек" {
				an := AnalyzeNarrative(p)
				for _, tok := range an.SignificantTokens {
					if tok.Norm == "aptek" {
						t.Fatalf("%q leaked category token aptek into SignificantTokens", p)
					}
				}
				continue
			}
			t.Run(p, func(t *testing.T) {
				an := AnalyzeNarrative(p)
				if len(an.SignificantTokens) != 0 {
					t.Fatalf("AnalyzeNarrative(%q).SignificantTokens = %+v, want empty", p, an.SignificantTokens)
				}
				if an.HasSufficientIdentity {
					t.Fatalf("AnalyzeNarrative(%q).HasSufficientIdentity = true, want false", p)
				}
				evSelf := EvaluateMerchantMatch(nil, p, nil, p)
				if evSelf.AutoSettleEligible || evSelf.Classification != MerchantAmbiguous {
					t.Fatalf("EvaluateMerchantMatch(self %q) = %+v, want Ambiguous/AutoSettle=false", p, evSelf)
				}
				branded := p + " - Ozon"
				evBranded := EvaluateMerchantMatch(nil, p, nil, branded)
				if evBranded.AutoSettleEligible || evBranded.Classification != MerchantContradictory {
					t.Fatalf("EvaluateMerchantMatch(%q vs %q) = %+v, want Contradictory/AutoSettle=false", p, branded, evBranded)
				}
				if compat, conf := EvaluateSameStatusDuplicateMerchant(nil, p, nil, branded, true); compat || !conf {
					t.Fatalf("EvaluateSameStatusDuplicateMerchant(%q vs %q) = (%v, %v), want (false, true)", p, branded, compat, conf)
				}
			})
		}
	})

	t.Run("PositiveControls_TrailingHoldAndCommercialVocabularyPreserved", func(t *testing.T) {
		evHold := EvaluateMerchantMatch(nil, "Restaurant Bistro Hold", nil, "Restaurant Bistro Dinner 1")
		if !evHold.AutoSettleEligible || evHold.Classification != MerchantProbableMatch {
			t.Fatalf("Restaurant Bistro Hold -> Dinner 1 must auto-settle cleanly, got %+v", evHold)
		}
		if len(TokenizeSignificantMerchant("Быстроденьги")) != 1 {
			t.Fatalf("compound brand Быстроденьги must stay significant")
		}
		evVal := EvaluateMerchantMatch(sptr("Валюта Плюс"), "Валюта Плюс", sptr("Валюта Плюс"), "Покупка валюты - Валюта Плюс")
		if !evVal.AutoSettleEligible || evVal.Classification != MerchantExactMatch {
			t.Fatalf("Валюта Плюс outside op clause must settle cleanly, got %+v", evVal)
		}
		evVkl := EvaluateMerchantMatch(sptr("Вклад Плюс"), "Вклад Плюс", sptr("Вклад Плюс"), "Пополнение вклада - Вклад Плюс")
		if !evVkl.AutoSettleEligible || evVkl.Classification != MerchantExactMatch {
			t.Fatalf("Вклад Плюс outside op clause must settle cleanly, got %+v", evVkl)
		}
	})
}
