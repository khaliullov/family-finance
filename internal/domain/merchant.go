package domain

import (
	"fmt"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"golang.org/x/text/unicode/norm"
)

// MerchantMatchClassification defines confidence levels for matching merchant evidence.
type MerchantMatchClassification int

const (
	MerchantContradictory   MerchantMatchClassification = 0 // Conflicting evidence; cannot match
	MerchantAmbiguous       MerchantMatchClassification = 1 // Inconclusive evidence; requires user review
	MerchantProbableMatch   MerchantMatchClassification = 2 // Likely match (significant token overlap)
	MerchantNormalizedMatch MerchantMatchClassification = 3 // Identical after transliteration & stop-word cleanup
	MerchantExactMatch      MerchantMatchClassification = 4 // Exact string identity
)

// NarrativeClass classifies the structural semantic role of a transaction narrative.
type NarrativeClass string

const (
	NarrativeUnknown            NarrativeClass = "unknown"
	NarrativeCommercialMerchant NarrativeClass = "commercial_merchant"
	NarrativeGenericPhrase      NarrativeClass = "generic_phrase"
	NarrativeGenericOnly        NarrativeClass = "generic_only"
	NarrativeNumericOnly        NarrativeClass = "numeric_only"
	NarrativeAmbiguousGeneric   NarrativeClass = "ambiguous_generic"
)

// BankingTokenRole classifies a normalized token's semantic role during merchant extraction.
type BankingTokenRole string

const (
	RoleCommercial         BankingTokenRole = "commercial"
	RoleOperationHead      BankingTokenRole = "operation_head"
	RoleAuthMarker         BankingTokenRole = "auth_marker"
	RoleUnconditionalNoise BankingTokenRole = "unconditional_noise"
	RoleCategory           BankingTokenRole = "category"
	RoleBankingPurpose     BankingTokenRole = "banking_purpose"
	RoleNumeric            BankingTokenRole = "numeric"
)

// NarrativeAnalysis provides inspectable, deterministic results from Russian/Latin banking
// narrative normalization, morphological canonicalization, and merchant identity extraction.
type NarrativeAnalysis struct {
	RawNarrative                string
	NormalizedNarrative         string
	NormalizedTokens            []string
	CanonicalTokens             []string
	PhraseClass                 NarrativeClass
	GenericEvidenceTokens       []string
	SignificantTokens           []SignificantTokenInfo
	HasSufficientIdentity       bool
	IsGenericOperationNarrative bool
	HasOperationHead            bool
	HasUnconditionalGeneric     bool
	ReasonCodes                 []string
}

type bankingSuffixClass int

const (
	sfxExact        bankingSuffixClass = iota
	sfxFemA                            // -a, -y, -i, -e, -u, -oy, -ey, -oyu, -eyu, -am, -ami, -akh (no bare stem)
	sfxFemVelar                        // -a, -i, -e, -u, -oy, -ey, -oyu, -am, -ami, -akh (Russian velar stems k/g/kh)
	sfxFemVelarBare                    // "" plus sfxFemVelar (uslug, aptek, dostavk gen.pl)
	sfxFemABare                        // "" plus sfxFemA
	sfxFemCh                           // -a, -i, -e, -u, -ey, -oyu, -am, -ami, -akh (vydacha, etc.)
	sfxFemYa                           // -ya, -i, -e, -yu, -ey, -eyu, -yam, -yami, -yakh, -y (kofeynya, pekarnya)
	sfxVerbalNoun                      // -ie, -iya, -ia, -iyu, -iu, -iem, -ii, -iy, -iyam, -iyami, -iyakh
	sfxTsiy                            // -tsiya/-ciya declensions (+ -ia/-iu)
	sfxSiya                            // -siya declensions (+ -ia/-iu)
	sfxNounHard                        // "", -a, -y, -e, -u, -om, -ov, -am, -ami, -akh (and informal -ah)
	sfxNounNeuter                      // "", -o, -a, -y, -e, -u, -om, -ov, -am, -ami, -akh, -ah, -i
	sfxNounVelar                       // "", -a, -i, -e, -u, -om, -ov, -am, -ami, -akh (nalog, bank, etc.)
	sfxNounMascSoft                    // "", -a, -e, -i, -u, -em, -om, -ey, -am, -ami, -akh (platezh, otel, etc.)
	sfxAdjHard                         // -yy, -iy, -aya, -oe, -ye, -ogo, -omu, -ym, -om, -oy, -uyu, -ykh, -yh, -ymi
	sfxAdjSoft                         // -iy, -yy, -yaya, -aya, -ee, -oe, -ie, -ego/-ogo, -emu/-omu, -im, -em, -ey/-oy/-om, -uyu/-yuyu, -ikh/-ih/-imi/-ykh/-yh/-ymi
	sfxSoftFem                         // "", -i, -yu, -ey, -yam, -yami, -yakh (svyaz, zadolzhennost)
)

var suffixClassSets = map[bankingSuffixClass]map[string]struct{}{
	sfxExact: {"": {}},
	sfxFemA: {
		"a": {}, "y": {}, "i": {}, "e": {}, "u": {}, "oy": {}, "ey": {}, "oyu": {}, "eyu": {},
		"am": {}, "ami": {}, "akh": {}, "ah": {},
	},
	sfxFemVelar: {
		"a": {}, "i": {}, "e": {}, "u": {}, "oy": {}, "ey": {}, "oyu": {},
		"am": {}, "ami": {}, "akh": {}, "ah": {},
	},
	sfxFemVelarBare: {
		"": {}, "a": {}, "i": {}, "e": {}, "u": {}, "oy": {}, "ey": {}, "oyu": {},
		"am": {}, "ami": {}, "akh": {}, "ah": {},
	},
	sfxFemABare: {
		"": {}, "a": {}, "y": {}, "i": {}, "e": {}, "u": {}, "oy": {}, "ey": {}, "oyu": {}, "eyu": {},
		"am": {}, "ami": {}, "akh": {}, "ah": {},
	},
	sfxFemCh: {
		"a": {}, "i": {}, "e": {}, "u": {}, "ey": {}, "oyu": {}, "am": {}, "ami": {}, "akh": {}, "ah": {},
	},
	sfxFemYa: {
		"ya": {}, "ia": {}, "i": {}, "e": {}, "yu": {}, "iu": {}, "ey": {}, "eyu": {},
		"yam": {}, "yami": {}, "yakh": {}, "y": {},
	},
	sfxVerbalNoun: {
		"ie": {}, "iya": {}, "ia": {}, "iyu": {}, "iu": {}, "iem": {}, "ii": {}, "iy": {},
		"iyam": {}, "iyami": {}, "iyakh": {}, "iyah": {}, "iam": {}, "iami": {}, "iakh": {}, "iah": {},
	},
	sfxTsiy: {
		"tsiya": {}, "tsia": {}, "tsii": {}, "tsiyu": {}, "tsiu": {}, "tsiey": {}, "tsieyu": {}, "tsiyam": {}, "tsiyami": {}, "tsiyakh": {}, "tsiy": {},
		"ciya": {}, "cia": {}, "cii": {}, "ciyu": {}, "ciu": {}, "ciey": {}, "cieyu": {}, "ciyam": {}, "ciyami": {}, "ciyakh": {}, "ciy": {},
	},
	sfxSiya: {
		"a": {}, "u": {}, "ya": {}, "ia": {}, "i": {}, "yu": {}, "iu": {}, "ey": {}, "eyu": {}, "yam": {}, "yami": {}, "yakh": {}, "y": {},
	},
	sfxNounHard: {
		"": {}, "a": {}, "y": {}, "e": {}, "u": {}, "om": {}, "ov": {}, "am": {}, "ami": {}, "akh": {}, "ah": {},
	},
	sfxNounNeuter: {
		"": {}, "o": {}, "a": {}, "y": {}, "e": {}, "u": {}, "om": {}, "ov": {}, "am": {}, "ami": {}, "akh": {}, "ah": {}, "i": {},
	},
	sfxNounVelar: {
		"": {}, "a": {}, "i": {}, "e": {}, "u": {}, "om": {}, "ov": {}, "am": {}, "ami": {}, "akh": {}, "ah": {},
	},
	sfxNounMascSoft: {
		"": {}, "a": {}, "e": {}, "i": {}, "u": {}, "ya": {}, "yu": {}, "yom": {}, "em": {}, "om": {}, "ey": {}, "am": {}, "ami": {}, "akh": {}, "ah": {},
	},
	sfxAdjHard: {
		"yy": {}, "iy": {}, "oy": {}, "aya": {}, "oe": {}, "ye": {},
		"ogo": {}, "omu": {}, "ym": {}, "om": {}, "uyu": {},
		"ykh": {}, "yh": {}, "ymi": {},
	},
	sfxAdjSoft: {
		"iy": {}, "yy": {}, "yaya": {}, "aya": {}, "ee": {}, "oe": {}, "ie": {},
		"ego": {}, "ogo": {}, "emu": {}, "omu": {}, "im": {}, "em": {}, "ey": {}, "oy": {}, "om": {}, "uyu": {}, "yuyu": {},
		"ikh": {}, "ih": {}, "imi": {}, "ykh": {}, "yh": {}, "ymi": {},
	},
	sfxSoftFem: {
		"": {}, "i": {}, "yu": {}, "iu": {}, "ey": {}, "yam": {}, "yami": {}, "yakh": {},
	},
}

type stemFamily struct {
	stem        string
	suffixClass bankingSuffixClass
	role        BankingTokenRole
	canonical   string
}

type exactTokenSpec struct {
	role      BankingTokenRole
	canonical string
}

// bankingExactTokens covers exact words (legal, locations, channels, prepositions, EN banking nouns,
// irregular stems) with O(1) lookup.
var bankingExactTokens = map[string]exactTokenSpec{
	// Legal entities
	"ooo": {RoleUnconditionalNoise, "ooo"}, "zao": {RoleUnconditionalNoise, "zao"},
	"pao": {RoleUnconditionalNoise, "pao"}, "oao": {RoleUnconditionalNoise, "oao"},
	"ao": {RoleUnconditionalNoise, "ao"}, "ip": {RoleUnconditionalNoise, "ip"},
	"llc": {RoleUnconditionalNoise, "llc"}, "ltd": {RoleUnconditionalNoise, "ltd"},
	"inc": {RoleUnconditionalNoise, "inc"}, "corp": {RoleUnconditionalNoise, "corp"},
	"gmbh": {RoleUnconditionalNoise, "gmbh"}, "co": {RoleUnconditionalNoise, "co"},
	"cjsc": {RoleUnconditionalNoise, "cjsc"}, "pjsc": {RoleUnconditionalNoise, "pjsc"},
	// Locations
	"moscow": {RoleUnconditionalNoise, "moscow"}, "moskva": {RoleUnconditionalNoise, "moskva"},
	"msk": {RoleUnconditionalNoise, "msk"}, "spb": {RoleUnconditionalNoise, "spb"},
	"sankt": {RoleUnconditionalNoise, "sankt"}, "peterburg": {RoleUnconditionalNoise, "peterburg"},
	"rus": {RoleUnconditionalNoise, "rus"}, "ru": {RoleUnconditionalNoise, "ru"},
	"rf": {RoleUnconditionalNoise, "rf"}, "city": {RoleUnconditionalNoise, "city"},
	"russia": {RoleUnconditionalNoise, "russia"}, "rossiya": {RoleUnconditionalNoise, "rossiya"},
	// Channels & generic boilerplate
	"card": {RoleUnconditionalNoise, "card"}, "cards": {RoleUnconditionalNoise, "card"},
	"retail": {RoleUnconditionalNoise, "retail"}, "pos": {RoleUnconditionalNoise, "pos"},
	"ecom": {RoleUnconditionalNoise, "ecom"}, "atm": {RoleUnconditionalNoise, "atm"},
	"online": {RoleUnconditionalNoise, "online"}, "onlayn": {RoleUnconditionalNoise, "online"},
	"sbp": {RoleUnconditionalNoise, "sbp"}, "unspecified": {RoleUnconditionalNoise, "unspecified"},
	"zhku": {RoleUnconditionalNoise, "zhku"}, "zhkkh": {RoleUnconditionalNoise, "zhku"},
	"zhkh":     {RoleUnconditionalNoise, "zhku"},
	"cashback": {RoleUnconditionalNoise, "keshbek"},
	"sebe":     {RoleUnconditionalNoise, "sebe"}, "sebya": {RoleUnconditionalNoise, "sebe"},
	"soboy": {RoleUnconditionalNoise, "sebe"}, "soboiu": {RoleUnconditionalNoise, "sebe"},
	// Russian prepositions & connectors
	"po": {RoleUnconditionalNoise, "po"}, "ot": {RoleUnconditionalNoise, "ot"},
	"na": {RoleUnconditionalNoise, "na"}, "iz": {RoleUnconditionalNoise, "iz"},
	"za": {RoleUnconditionalNoise, "za"}, "dlya": {RoleUnconditionalNoise, "dlya"},
	"dlia": {RoleUnconditionalNoise, "dlya"}, "so": {RoleUnconditionalNoise, "so"},
	"ko": {RoleUnconditionalNoise, "ko"}, "pri": {RoleUnconditionalNoise, "pri"},
	"bez": {RoleUnconditionalNoise, "bez"}, "mezhdu": {RoleUnconditionalNoise, "mezhdu"},
	"cherez": {RoleUnconditionalNoise, "cherez"}, "vo": {RoleUnconditionalNoise, "vo"},
	// Irregular inflected forms for svoy
	"svoy": {RoleUnconditionalNoise, "svoy"}, "svoya": {RoleUnconditionalNoise, "svoy"},
	"svoe": {RoleUnconditionalNoise, "svoy"}, "svoi": {RoleUnconditionalNoise, "svoy"},
	"svoego": {RoleUnconditionalNoise, "svoy"}, "svoey": {RoleUnconditionalNoise, "svoy"},
	"svoemu": {RoleUnconditionalNoise, "svoy"}, "svoim": {RoleUnconditionalNoise, "svoy"},
	"svoem": {RoleUnconditionalNoise, "svoy"}, "svoyu": {RoleUnconditionalNoise, "svoy"},
	"svoikh": {RoleUnconditionalNoise, "svoy"}, "svoih": {RoleUnconditionalNoise, "svoy"},
	"svoimi": {RoleUnconditionalNoise, "svoy"},
	// Exact Russian operation head irregulars
	"oplat":    {RoleOperationHead, "oplata"},
	"oplachen": {RoleOperationHead, "oplata"}, "oplachena": {RoleOperationHead, "oplata"},
	"oplacheno": {RoleOperationHead, "oplata"}, "oplacheny": {RoleOperationHead, "oplata"},
	"pokupok":    {RoleOperationHead, "pokupka"},
	"dostavok":   {RoleCategory, "dostavka"},
	"strakhovok": {RoleBankingPurpose, "strakhovka"},
	"strahovok":  {RoleBankingPurpose, "strakhovka"},
	"storno":     {RoleOperationHead, "storno"}, "stornirovanie": {RoleOperationHead, "storno"},
	// Money / informal translit lic- forms
	"dengi": {RoleUnconditionalNoise, "dengi"}, "deneg": {RoleUnconditionalNoise, "dengi"},
	"dengam": {RoleUnconditionalNoise, "dengi"}, "dengami": {RoleUnconditionalNoise, "dengi"},
	"dengakh": {RoleUnconditionalNoise, "dengi"}, "dengah": {RoleUnconditionalNoise, "dengi"},
	"lico": {RoleUnconditionalNoise, "litso"}, "lica": {RoleUnconditionalNoise, "litso"},
	"licu": {RoleUnconditionalNoise, "litso"}, "licom": {RoleUnconditionalNoise, "litso"},
	"lice": {RoleUnconditionalNoise, "litso"}, "licam": {RoleUnconditionalNoise, "litso"},
	"licami": {RoleUnconditionalNoise, "litso"}, "licakh": {RoleUnconditionalNoise, "litso"},
	"licah": {RoleUnconditionalNoise, "litso"},
	// English & auth heads / hold markers
	"hold": {RoleAuthMarker, "hold"}, "auth": {RoleAuthMarker, "auth"},
	"authorization": {RoleOperationHead, "auth"},
	"payment":       {RoleOperationHead, "payment"}, "payments": {RoleOperationHead, "payment"},
	"purchase": {RoleOperationHead, "purchase"}, "purchases": {RoleOperationHead, "purchase"},
	"pay":      {RoleOperationHead, "pay"},
	"transfer": {RoleOperationHead, "transfer"}, "transfers": {RoleOperationHead, "transfer"},
	"refund": {RoleOperationHead, "refund"}, "refunds": {RoleOperationHead, "refund"},
	"withdrawal": {RoleOperationHead, "withdrawal"}, "withdrawals": {RoleOperationHead, "withdrawal"},
	"commission": {RoleOperationHead, "commission"}, "fee": {RoleOperationHead, "fee"},
	"fees": {RoleOperationHead, "fee"}, "charge": {RoleOperationHead, "charge"},
	"charges": {RoleOperationHead, "charge"}, "payout": {RoleOperationHead, "payout"},
	"repayment": {RoleOperationHead, "repayment"}, "cancellation": {RoleOperationHead, "cancellation"},
	"transaction": {RoleOperationHead, "transaction"}, "transactions": {RoleOperationHead, "transaction"},
	"operation": {RoleOperationHead, "operation"}, "operations": {RoleOperationHead, "operation"},
	// Categories (English & Russian invariants)
	"cafe": {RoleCategory, "cafe"}, "kafe": {RoleCategory, "cafe"},
	"shop": {RoleCategory, "shop"}, "store": {RoleCategory, "store"}, "bar": {RoleCategory, "bar"},
	"restaurant": {RoleCategory, "restaurant"}, "market": {RoleCategory, "market"},
	"supermarket": {RoleCategory, "supermarket"}, "gipermarket": {RoleCategory, "gipermarket"},
	"hypermarket": {RoleCategory, "hypermarket"}, "taxi": {RoleCategory, "taxi"},
	"taksi": {RoleCategory, "taxi"}, "pharmacy": {RoleCategory, "pharmacy"},
	"coffee": {RoleCategory, "coffee"}, "kofe": {RoleCategory, "coffee"},
	"hotel": {RoleCategory, "hotel"}, "delivery": {RoleCategory, "delivery"},
	"fuel": {RoleCategory, "fuel"}, "azs": {RoleCategory, "azs"},
	"gas": {RoleCategory, "gas"}, "petrol": {RoleCategory, "petrol"},
	"bakery": {RoleCategory, "bakery"}, "service": {RoleCategory, "service"},
	"services": {RoleCategory, "service"},
	// Irregular purpose forms
	"qr": {RoleBankingPurpose, "qr"}, "sms": {RoleBankingPurpose, "sms"},
	"zaem": {RoleBankingPurpose, "zaym"}, "podpisok": {RoleBankingPurpose, "podpiska"},
	"penya": {RoleUnconditionalNoise, "penya"}, "peni": {RoleUnconditionalNoise, "penya"},
	"peney": {RoleUnconditionalNoise, "penya"},
}

// bankingStemFamilies encodes bounded Russian banking morphology families (longest stems first).
var bankingStemFamilies = []stemFamily{
	// Operation heads (Russian verbs / deverbal nouns / international -tsiya/-siya)
	{"obsluzhivan", sfxVerbalNoun, RoleOperationHead, "obsluzhivanie"},
	{"perechislen", sfxVerbalNoun, RoleOperationHead, "perechislenie"},
	{"avtoplatezh", sfxNounMascSoft, RoleOperationHead, "avtoplatezh"},
	{"avtoplatyezh", sfxNounMascSoft, RoleOperationHead, "avtoplatezh"},
	{"avtooplat", sfxFemA, RoleOperationHead, "avtooplata"},
	{"oformlen", sfxVerbalNoun, RoleOperationHead, "oformlenie"},
	{"popolnen", sfxVerbalNoun, RoleOperationHead, "popolnenie"},
	{"postuplen", sfxVerbalNoun, RoleOperationHead, "postuplenie"},
	{"zachislen", sfxVerbalNoun, RoleOperationHead, "zachislenie"},
	{"nachislen", sfxVerbalNoun, RoleOperationHead, "nachislenie"},
	{"uderzhan", sfxVerbalNoun, RoleOperationHead, "uderzhanie"},
	{"pogashen", sfxVerbalNoun, RoleOperationHead, "pogashenie"},
	{"kompensa", sfxTsiy, RoleOperationHead, "kompensatsiya"},
	{"konverta", sfxTsiy, RoleOperationHead, "konvertatsiya"},
	{"avtoriza", sfxTsiy, RoleOperationHead, "avtorizatsiya"},
	{"tranzak", sfxTsiy, RoleOperationHead, "tranzaktsiya"},
	{"transak", sfxTsiy, RoleOperationHead, "tranzaktsiya"},
	{"komissi", sfxSiya, RoleOperationHead, "komissiya"},
	{"komisi", sfxSiya, RoleOperationHead, "komissiya"},
	{"spisan", sfxVerbalNoun, RoleOperationHead, "spisanie"},
	{"vnesen", sfxVerbalNoun, RoleOperationHead, "vnesenie"},
	{"otkryt", sfxVerbalNoun, RoleOperationHead, "otkrytie"},
	{"zakryt", sfxVerbalNoun, RoleOperationHead, "zakrytie"},
	{"opera", sfxTsiy, RoleOperationHead, "operatsiya"},
	{"perevod", sfxNounHard, RoleOperationHead, "perevod"},
	{"vozvrat", sfxNounHard, RoleOperationHead, "vozvrat"},
	{"raskhod", sfxNounHard, RoleOperationHead, "raskhod"},
	{"rashod", sfxNounHard, RoleOperationHead, "raskhod"},
	{"obmen", sfxNounHard, RoleOperationHead, "obmen"},
	{"sbor", sfxNounHard, RoleOperationHead, "sbor"},
	{"platezh", sfxNounMascSoft, RoleOperationHead, "platezh"},
	{"platyezh", sfxNounMascSoft, RoleOperationHead, "platezh"},
	{"pokupk", sfxFemVelar, RoleOperationHead, "pokupka"},
	{"oplat", sfxFemA, RoleOperationHead, "oplata"},
	{"plat", sfxFemA, RoleOperationHead, "plata"},
	{"vyplat", sfxFemABare, RoleOperationHead, "vyplata"},
	{"viplat", sfxFemABare, RoleOperationHead, "vyplata"},
	{"otmen", sfxFemA, RoleOperationHead, "otmena"},
	{"snyat", sfxVerbalNoun, RoleOperationHead, "snyatie"},
	{"vydach", sfxFemCh, RoleOperationHead, "vydacha"},
	{"vidach", sfxFemCh, RoleOperationHead, "vydacha"},

	// Unconditional banking/instrument/direction/tax/cashback noise
	{"iskhodyashch", sfxAdjSoft, RoleUnconditionalNoise, "iskhodyashchiy"},
	{"iskhodyasch", sfxAdjSoft, RoleUnconditionalNoise, "iskhodyashchiy"},
	{"ishodyashch", sfxAdjSoft, RoleUnconditionalNoise, "iskhodyashchiy"},
	{"ishodyasch", sfxAdjSoft, RoleUnconditionalNoise, "iskhodyashchiy"},
	{"vkhodyashch", sfxAdjSoft, RoleUnconditionalNoise, "vkhodyashchiy"},
	{"vkhodyasch", sfxAdjSoft, RoleUnconditionalNoise, "vkhodyashchiy"},
	{"vhodyashch", sfxAdjSoft, RoleUnconditionalNoise, "vkhodyashchiy"},
	{"vhodyasch", sfxAdjSoft, RoleUnconditionalNoise, "vkhodyashchiy"},
	{"beznalichn", sfxAdjHard, RoleUnconditionalNoise, "beznalichnyy"},
	{"yuridichesk", sfxAdjSoft, RoleUnconditionalNoise, "yuridicheskiy"},
	{"fizichesk", sfxAdjSoft, RoleUnconditionalNoise, "fizicheskiy"},
	{"kommunaln", sfxAdjHard, RoleUnconditionalNoise, "kommunalnyy"},
	{"protsentn", sfxAdjHard, RoleUnconditionalNoise, "protsentnyy"},
	{"procentn", sfxAdjHard, RoleUnconditionalNoise, "protsentnyy"},
	{"gosposhlin", sfxFemA, RoleUnconditionalNoise, "gosposhlina"},
	{"protsent", sfxNounHard, RoleUnconditionalNoise, "protsent"},
	{"procent", sfxNounHard, RoleUnconditionalNoise, "protsent"},
	{"bankomat", sfxNounHard, RoleUnconditionalNoise, "bankomat"},
	{"rekvizit", sfxNounHard, RoleUnconditionalNoise, "rekvizity"},
	{"denezhn", sfxAdjHard, RoleUnconditionalNoise, "denezhnyy"},
	{"sobstvenn", sfxAdjHard, RoleUnconditionalNoise, "sobstvennyy"},
	{"nalichn", sfxAdjHard, RoleUnconditionalNoise, "nalichnye"},
	{"tekushch", sfxAdjSoft, RoleUnconditionalNoise, "tekushchiy"},
	{"tekusch", sfxAdjSoft, RoleUnconditionalNoise, "tekushchiy"},
	{"vnutrenn", sfxAdjSoft, RoleUnconditionalNoise, "vnutrenniy"},
	{"nalogov", sfxAdjHard, RoleUnconditionalNoise, "nalogovyy"},
	{"sredstv", sfxNounNeuter, RoleUnconditionalNoise, "sredstva"},
	{"poshlin", sfxFemA, RoleUnconditionalNoise, "poshlina"},
	{"keshbek", sfxNounHard, RoleUnconditionalNoise, "keshbek"},
	{"keshbak", sfxNounHard, RoleUnconditionalNoise, "keshbek"},
	{"kashbek", sfxNounHard, RoleUnconditionalNoise, "keshbek"},
	{"fizlits", sfxNounNeuter, RoleUnconditionalNoise, "fizlitso"},
	{"yurlits", sfxNounNeuter, RoleUnconditionalNoise, "yurlitso"},
	{"fizlic", sfxNounNeuter, RoleUnconditionalNoise, "fizlitso"},
	{"yurlic", sfxNounNeuter, RoleUnconditionalNoise, "yurlitso"},
	{"vneshn", sfxAdjSoft, RoleUnconditionalNoise, "vneshniy"},
	{"shtraf", sfxNounHard, RoleUnconditionalNoise, "shtraf"},
	{"nalog", sfxNounVelar, RoleUnconditionalNoise, "nalog"},
	{"schet", sfxNounHard, RoleUnconditionalNoise, "schet"},
	{"kart", sfxFemABare, RoleUnconditionalNoise, "karta"},
	{"lits", sfxNounNeuter, RoleUnconditionalNoise, "litso"},

	// Categories (excluded from significant identity, retained in qualifiers)
	{"gostinits", sfxFemA, RoleCategory, "gostinitsa"},
	{"restoran", sfxNounHard, RoleCategory, "restoran"},
	{"magazin", sfxNounHard, RoleCategory, "magazin"},
	{"dostavk", sfxFemVelarBare, RoleCategory, "dostavka"},
	{"kofeyn", sfxFemYa, RoleCategory, "kofeynya"},
	{"pekarn", sfxFemYa, RoleCategory, "pekarnya"},
	{"mobiln", sfxAdjHard, RoleCategory, "mobilnyy"},
	{"servis", sfxNounHard, RoleCategory, "servis"},
	{"aptek", sfxFemVelarBare, RoleCategory, "apteka"},
	{"tovar", sfxNounHard, RoleCategory, "tovar"},
	{"sotov", sfxAdjHard, RoleCategory, "sotovyy"},
	{"uslug", sfxFemVelarBare, RoleCategory, "uslugi"},
	{"otel", sfxNounMascSoft, RoleCategory, "otel"},
	{"bank", sfxNounVelar, RoleCategory, "bank"},

	// Context-sensitive banking purposes (stripped ONLY inside clauses governed by RoleOperationHead / RoleAuthMarker)
	{"zadolzhennost", sfxSoftFem, RoleBankingPurpose, "zadolzhennost"},
	{"strakhovan", sfxVerbalNoun, RoleBankingPurpose, "strakhovanie"},
	{"strahovan", sfxVerbalNoun, RoleBankingPurpose, "strakhovanie"},
	{"internetn", sfxAdjHard, RoleBankingPurpose, "internetnyy"},
	{"telefonn", sfxAdjHard, RoleBankingPurpose, "telefonnyy"},
	{"ipotechn", sfxAdjHard, RoleBankingPurpose, "ipotechnyy"},
	{"kreditn", sfxAdjHard, RoleBankingPurpose, "kreditnyy"},
	{"valyutn", sfxAdjHard, RoleBankingPurpose, "valyutnyy"},
	{"strakhovk", sfxFemVelar, RoleBankingPurpose, "strakhovka"},
	{"strahovk", sfxFemVelar, RoleBankingPurpose, "strakhovka"},
	{"kvitan", sfxTsiy, RoleBankingPurpose, "kvitantsiya"},
	{"zarplatn", sfxAdjHard, RoleBankingPurpose, "zarplatnyy"},
	{"obuchen", sfxVerbalNoun, RoleBankingPurpose, "obuchenie"},
	{"internet", sfxNounHard, RoleBankingPurpose, "internet"},
	{"telefon", sfxNounHard, RoleBankingPurpose, "telefon"},
	{"zarplat", sfxFemA, RoleBankingPurpose, "zarplata"},
	{"podpisk", sfxFemVelar, RoleBankingPurpose, "podpiska"},
	{"aliment", sfxNounHard, RoleBankingPurpose, "alimenty"},
	{"balans", sfxNounHard, RoleBankingPurpose, "balans"},
	{"kredit", sfxNounHard, RoleBankingPurpose, "kredit"},
	{"ipotek", sfxFemVelar, RoleBankingPurpose, "ipoteka"},
	{"valyut", sfxFemA, RoleBankingPurpose, "valyuta"},
	{"proezd", sfxNounHard, RoleBankingPurpose, "proezd"},
	{"nomer", sfxNounHard, RoleBankingPurpose, "nomer"},
	{"zakaz", sfxNounHard, RoleBankingPurpose, "zakaz"},
	{"tarif", sfxNounHard, RoleBankingPurpose, "tarif"},
	{"vklad", sfxNounHard, RoleBankingPurpose, "vklad"},
	{"vznos", sfxNounHard, RoleBankingPurpose, "vznos"},
	{"arend", sfxFemA, RoleBankingPurpose, "arenda"},
	{"svyaz", sfxSoftFem, RoleBankingPurpose, "svyaz"},
	{"sviaz", sfxSoftFem, RoleBankingPurpose, "svyaz"},
	{"zaym", sfxNounHard, RoleBankingPurpose, "zaym"},
}

func isNumericToken(tok string) bool {
	if tok == "" {
		return false
	}
	for _, r := range tok {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func canonicalizeToken(tok string) (canonical string, role BankingTokenRole) {
	if isNumericToken(tok) {
		return tok, RoleNumeric
	}
	if spec, ok := bankingExactTokens[tok]; ok {
		return spec.canonical, spec.role
	}
	for _, fam := range bankingStemFamilies {
		if strings.HasPrefix(tok, fam.stem) {
			sfx := tok[len(fam.stem):]
			if _, ok := suffixClassSets[fam.suffixClass][sfx]; ok {
				return fam.canonical, fam.role
			}
		}
	}
	return tok, RoleCommercial
}

// isMerchantStopWord reports whether tok is unconditionally excluded from merchant identity tokens.
func isMerchantStopWord(tok string) bool {
	_, role := canonicalizeToken(tok)
	return role == RoleUnconditionalNoise || role == RoleOperationHead || role == RoleAuthMarker || role == RoleCategory
}

// TransliterateRussianToLatin maps Russian Cyrillic characters to lowercase Latin equivalents.
func TransliterateRussianToLatin(s string) string {
	var sb strings.Builder
	sb.Grow(len(s))
	for _, r := range s {
		switch r {
		case 'а', 'А':
			sb.WriteString("a")
		case 'б', 'Б':
			sb.WriteString("b")
		case 'в', 'В':
			sb.WriteString("v")
		case 'г', 'Г':
			sb.WriteString("g")
		case 'д', 'Д':
			sb.WriteString("d")
		case 'е', 'Е', 'ё', 'Ё':
			sb.WriteString("e")
		case 'ж', 'Ж':
			sb.WriteString("zh")
		case 'з', 'З':
			sb.WriteString("z")
		case 'и', 'И':
			sb.WriteString("i")
		case 'й', 'Й':
			sb.WriteString("y")
		case 'к', 'К':
			sb.WriteString("k")
		case 'л', 'Л':
			sb.WriteString("l")
		case 'м', 'М':
			sb.WriteString("m")
		case 'н', 'Н':
			sb.WriteString("n")
		case 'о', 'О':
			sb.WriteString("o")
		case 'п', 'П':
			sb.WriteString("p")
		case 'р', 'Р':
			sb.WriteString("r")
		case 'с', 'С':
			sb.WriteString("s")
		case 'т', 'Т':
			sb.WriteString("t")
		case 'у', 'У':
			sb.WriteString("u")
		case 'ф', 'Ф':
			sb.WriteString("f")
		case 'х', 'Х':
			sb.WriteString("kh")
		case 'ц', 'Ц':
			sb.WriteString("ts")
		case 'ч', 'Ч':
			sb.WriteString("ch")
		case 'ш', 'Ш':
			sb.WriteString("sh")
		case 'щ', 'Щ':
			sb.WriteString("shch")
		case 'ъ', 'Ъ', 'ь', 'Ь':
			// omit hard/soft signs
		case 'ы', 'Ы':
			sb.WriteString("y")
		case 'э', 'Э':
			sb.WriteString("e")
		case 'ю', 'Ю':
			sb.WriteString("yu")
		case 'я', 'Я':
			sb.WriteString("ya")
		case 'і', 'І', 'ї', 'Ї':
			sb.WriteString("i")
		case 'є', 'Є':
			sb.WriteString("ye")
		case 'ґ', 'Ґ':
			sb.WriteString("g")
		case 'ў', 'Ў':
			sb.WriteString("u")
		default:
			sb.WriteRune(r)
		}
	}
	return sb.String()
}

// isCombiningMark reports whether r is any Unicode combining mark (Mn, Mc, Me).
func isCombiningMark(r rune) bool {
	return unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Mc, r) || unicode.Is(unicode.Me, r)
}

// hasCJKOrIdeograph reports whether s contains at least one CJK / Hangul / Kana rune.
func hasCJKOrIdeograph(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Han, r) || unicode.Is(unicode.Hiragana, r) ||
			unicode.Is(unicode.Katakana, r) || unicode.Is(unicode.Hangul, r) {
			return true
		}
	}
	return false
}

// CanonicalizeUnicodeForMatching normalizes Unicode text deterministically at the canonical
// merchant-matching boundary (strictly separate from CanonicalizeDescription and import fingerprints):
//  1. Composes to Unicode NFC so decomposed Cyrillic sequences (e.g. Е+U+0308 -> Ё, И+U+0306 -> Й),
//     Turkish dotted I (I+U+0307 -> İ), and decomposed Latin/Greek sequences unify cleanly.
//  2. Lowercases the composed string (folding German ẞ -> ß and Turkish İ -> i).
//  3. Preserves Cyrillic letters intact (retaining Cyrillic script semantics for ё, й, etc.).
//  4. Compatibility-folds non-ASCII Latin letters (accented, Fullwidth Latin Ｃａｆｅ, Latin ligatures,
//     and non-decomposing Latin ı/ø/ł/ß/æ/œ/đ/ð/þ/ħ/ŧ/ŋ/ƒ/ſ/ĳ) via NFKD + explicit folds to ASCII
//     Latin, accent-folds Greek letters (preserving Greek script), and NFKD-folds compatibility
//     letters/digits (e.g. Mathematical Alphanumerics 𝐂𝐚𝐟𝐞, Fullwidth/Math digits ０..９) so
//     compatibility forms cannot bypass category stop-word detection or homoglyph script checks.
//  5. Drops combining marks (Mn, Mc, Me) so combining marks never split words into fragments.
func CanonicalizeUnicodeForMatching(text string) string {
	composed := strings.ToLower(norm.NFC.String(text))
	var sb strings.Builder
	sb.Grow(len(composed))
	for _, r := range composed {
		// Preserve Cyrillic letters intact (e.g. 'ё', 'й') for accurate script detection & transliteration
		if (r >= 0x0400 && r <= 0x04FF) || unicode.Is(unicode.Cyrillic, r) {
			sb.WriteRune(r)
			continue
		}
		// Skip orphan/combining marks so they cannot split words into fragments
		if isCombiningMark(r) {
			continue
		}
		// Fold non-ASCII Latin letters (accented, fullwidth Latin, compatibility ligatures, and
		// non-decomposing Latin) to base ASCII Latin via NFKD + explicit folds.
		if r > 0x7F && unicode.Is(unicode.Latin, r) {
			switch r {
			case 'ß':
				sb.WriteString("ss")
			case 'ı':
				sb.WriteByte('i')
			case 'ø':
				sb.WriteByte('o')
			case 'ł':
				sb.WriteByte('l')
			case 'æ':
				sb.WriteString("ae")
			case 'œ':
				sb.WriteString("oe")
			case 'đ', 'ð':
				sb.WriteByte('d')
			case 'þ':
				sb.WriteString("th")
			case 'ħ':
				sb.WriteByte('h')
			case 'ŧ':
				sb.WriteByte('t')
			case 'ŋ':
				sb.WriteByte('n')
			case 'ƒ':
				sb.WriteByte('f')
			case 'ſ':
				sb.WriteByte('s')
			case 'ĳ':
				sb.WriteString("ij")
			default:
				for _, dr := range strings.ToLower(norm.NFKD.String(string(r))) {
					if !isCombiningMark(dr) {
						sb.WriteRune(dr)
					}
				}
			}
			continue
		}
		// Accent-fold Greek letters (e.g. 'έ' -> 'ε', 'ή' -> 'η') while preserving Greek script identity
		if r > 0x7F && unicode.Is(unicode.Greek, r) {
			for _, dr := range strings.ToLower(norm.NFD.String(string(r))) {
				if !isCombiningMark(dr) {
					sb.WriteRune(dr)
				}
			}
			continue
		}
		// Compatibility-fold mathematical alphanumeric letters (e.g. 𝐂𝐚𝐟𝐞 -> cafe, 𝛂 -> α) and
		// compatibility decimal digits (e.g. ０..９, 𝟎..𝟗 -> 0..9) while leaving symbols (™, №, ℃)
		// and distinct non-compatibility scripts (Cherokee, Devanagari, CJK, Deseret, etc.) intact.
		if r > 0x7F && (unicode.IsLetter(r) || unicode.IsDigit(r)) &&
			!unicode.Is(unicode.Han, r) && !unicode.Is(unicode.Hiragana, r) &&
			!unicode.Is(unicode.Katakana, r) && !unicode.Is(unicode.Hangul, r) {
			kd := norm.NFKD.String(string(r))
			if kd != string(r) {
				for _, dr := range strings.ToLower(kd) {
					if !isCombiningMark(dr) {
						sb.WriteRune(dr)
					}
				}
				continue
			}
		}
		sb.WriteRune(r)
	}
	return sb.String()
}

// NormalizeForMatching converts text to Unicode-canonicalized, lowercased, transliterated, normalized string.
func NormalizeForMatching(text string) string {
	s := CanonicalizeUnicodeForMatching(text)
	s = TransliterateRussianToLatin(s)
	s = strings.ReplaceAll(s, "x", "ks")
	return s
}

// isRawTokenRune reports whether r is a Unicode letter or decimal digit prior to compatibility/ligature
// expansion. Combining marks are stripped before splitting so they neither break words nor inflate raw length.
func isRawTokenRune(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') ||
		(r >= 0x0400 && r <= 0x04FF) ||
		unicode.IsLetter(r) || unicode.IsDigit(r)
}

// splitRawPreExpansionTokens composes text to NFC, strips combining marks without performing any
// 1-to-many ligature, compatibility, or transliteration expansion, and splits on non-letter/digit
// boundaries. Measuring rune length on these raw tokens prevents single-character identifiers
// ("ß", "æ", "œ", "þ", "ĳ", "ﬁ", "ﬂ", "X", "Я", "Щ", etc.) from bypassing the 2-rune minimum.
func splitRawPreExpansionTokens(text string) []string {
	nfc := norm.NFC.String(text)
	var stripped strings.Builder
	stripped.Grow(len(nfc))
	for _, r := range nfc {
		if isCombiningMark(r) {
			continue
		}
		stripped.WriteRune(r)
	}
	return strings.FieldsFunc(stripped.String(), func(r rune) bool {
		return !isRawTokenRune(r)
	})
}

// isTokenRune reports whether r is a Unicode letter (ASCII Latin, Cyrillic, Greek, CJK, Non-BMP, etc.)
// or any Unicode decimal digit (category Nd: ASCII, Fullwidth, Arabic-Indic, Devanagari, Bengali, etc.).
func isTokenRune(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') ||
		(r >= 0x0400 && r <= 0x04FF) ||
		unicode.IsLetter(r) || unicode.IsDigit(r)
}

// isAllDigits reports whether s is non-empty and consists solely of Unicode decimal digits (Nd).
func isAllDigits(s string) bool {
	if len(s) == 0 {
		return false
	}
	for _, r := range s {
		if !unicode.IsDigit(r) {
			return false
		}
	}
	return true
}

// SignificantTokenInfo retains the normalized token alongside the raw scripts and numeric
// classification observed prior to transliteration. This allows cross-script phonetic
// matching even when a description mixes boilerplate in one script with a merchant name
// in another (e.g. "Оплата AUCHAN MOSCOW" vs "Ашан"), while preserving digits consistently
// and flagging any intra-token mixture of incompatible scripts (e.g. Latin+Cyrillic, Latin+Greek,
// Cherokee+Devanagari, Armenian+Hebrew, etc.) so they can never be auto-settled.
type SignificantTokenInfo struct {
	Norm           string
	HasCyr         bool
	HasLat         bool
	HasMixedScript bool
	IsNumeric      bool
}

type namedScriptTable struct {
	name  string
	table *unicode.RangeTable
}

// orderedUnicodeScripts holds all specific Unicode script RangeTables from Go's unicode.Scripts
// (excluding Common and Inherited) in deterministic sorted order.
var orderedUnicodeScripts []namedScriptTable

func init() {
	names := make([]string, 0, len(unicode.Scripts))
	for name := range unicode.Scripts {
		if name == "Common" || name == "Inherited" {
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)
	orderedUnicodeScripts = make([]namedScriptTable, 0, len(names))
	for _, name := range names {
		orderedUnicodeScripts = append(orderedUnicodeScripts, namedScriptTable{
			name:  name,
			table: unicode.Scripts[name],
		})
	}
}

// isJapaneseCompatibleMark reports whether r is a Japanese prolongation or iteration mark
// (e.g. U+30FC 'ー', U+3005 '々') whose UAX #24 Script_Extensions belongs to the Japanese
// Han/Hiragana/Katakana family even though its primary Script property is Common.
func isJapaneseCompatibleMark(r rune) bool {
	return r == 0x30FC || r == 0x3005 || (r >= 0x3031 && r <= 0x3035)
}

// runeScript returns the exact canonical Unicode script family name for a letter rune, or "" for
// non-letter runes (digits, punctuation, symbols).
//
// Script classification and UAX #24 Script_Extensions note:
//   - Han, Hiragana, Katakana, and Japanese prolongation/iteration marks ('ー', '々') map to
//     "Japanese" because legitimate Japanese merchant names combine Kanji and Kana inside a
//     single unspaced token (e.g. "東京カフェ", "スターバックス").
//   - Every other Unicode letter is resolved to its exact primary Unicode script name from Go's
//     unicode.Scripts table (e.g. "Cherokee", "Devanagari", "Armenian", "Hebrew", "Deseret", ...),
//     removing any shared catch-all bucket so unrelated scripts are never conflated.
//   - Limitation: Go's standard unicode.Scripts exposes the primary Script (sc) property rather
//     than full UAX #24 Script_Extensions (scx). Conservatively, any letter whose primary script
//     is Common/Inherited/unlisted (aside from explicit Japanese marks above) receives a unique
//     code-point sentinel ("unknown:U+XXXX") rather than a shared bucket, failing closed.
func runeScript(r rune) string {
	switch {
	case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z'):
		return "Latin"
	case r >= 0x0400 && r <= 0x04FF:
		return "Cyrillic"
	case !unicode.IsLetter(r):
		return ""
	case unicode.Is(unicode.Latin, r):
		return "Latin"
	case unicode.Is(unicode.Cyrillic, r):
		return "Cyrillic"
	case unicode.Is(unicode.Greek, r):
		return "Greek"
	case unicode.Is(unicode.Han, r) || unicode.Is(unicode.Hiragana, r) || unicode.Is(unicode.Katakana, r) || isJapaneseCompatibleMark(r):
		return "Japanese"
	}
	for _, st := range orderedUnicodeScripts {
		if unicode.Is(st.table, r) {
			return st.name
		}
	}
	return fmt.Sprintf("unknown:U+%04X", r)
}

// hasMixedScriptsInToken reports whether a single canonicalized token mixes two or more
// distinct incompatible Unicode letter scripts (e.g., Latin+Cyrillic "Сafé"/"ОZОN",
// Latin+Greek "Cαfe"/"Ηotel"/"Αlpha", Cyrillic+Greek "Кαфе", Cherokee+Devanagari "Ꭺक",
// Armenian+Hebrew "Հא", Latin+Cherokee "CᎪfe", etc.). Digits do not count as a script,
// and separate words using different scripts (e.g., "Оплата STARBUCKS", "Яндекс Go") are NOT
// flagged because each individual token is single-script.
func hasMixedScriptsInToken(rw string) bool {
	seen := ""
	for _, r := range rw {
		sc := runeScript(r)
		if sc == "" {
			continue
		}
		if seen == "" {
			seen = sc
		} else if sc != seen {
			return true
		}
	}
	return false
}

// splitNarrativeClauses splits a narrative into independent clauses at CSV comment/record
// separators (" - ", " — ", " – ", ";", newlines) while keeping inline hyphens in brands
// like "Т-Банк" or "Связь-Банк" intact.
func splitNarrativeClauses(text string) []string {
	normalized := strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", ";"), "\n", ";")
	normalized = strings.ReplaceAll(normalized, "\r", ";")
	var rawClauses []string
	for _, part := range strings.Split(normalized, ";") {
		collapsed := strings.Join(strings.Fields(part), " ")
		if collapsed == "" {
			continue
		}
		// Split on spaced dashes used by banks/CSV comments without breaking inline hyphenated names.
		for _, dash := range []string{" — ", " – "} {
			collapsed = strings.ReplaceAll(collapsed, dash, " - ")
		}
		for _, sub := range strings.Split(collapsed, " - ") {
			sub = strings.TrimSpace(sub)
			if sub != "" {
				rawClauses = append(rawClauses, sub)
			}
		}
	}
	return rawClauses
}

func appendUniqueString(dst []string, seen map[string]struct{}, v string) []string {
	if _, ok := seen[v]; ok {
		return dst
	}
	seen[v] = struct{}{}
	return append(dst, v)
}

func appendTokenInfo(dst []SignificantTokenInfo, seen map[string]int, info SignificantTokenInfo) []SignificantTokenInfo {
	if idx, ok := seen[info.Norm]; ok {
		dst[idx].HasCyr = dst[idx].HasCyr || info.HasCyr
		dst[idx].HasLat = dst[idx].HasLat || info.HasLat
		dst[idx].HasMixedScript = dst[idx].HasMixedScript || info.HasMixedScript
		return dst
	}
	seen[info.Norm] = len(dst)
	return append(dst, info)
}

// AnalyzeNarrative runs bounded morphological normalization and clause-level Russian/Latin
// banking phrase classification, returning both inspectable evidence and filtered brand identity tokens.
func AnalyzeNarrative(text string) NarrativeAnalysis {
	out := NarrativeAnalysis{
		RawNarrative:        text,
		NormalizedNarrative: strings.Join(strings.Fields(CanonicalizeUnicodeForMatching(NormalizeForMatching(text))), " "),
		PhraseClass:         NarrativeUnknown,
	}
	clauses := splitNarrativeClauses(text)
	if len(clauses) == 0 {
		out.ReasonCodes = []string{"empty_narrative"}
		return out
	}

	normSeen := make(map[string]struct{})
	canonSeen := make(map[string]struct{})
	genSeen := make(map[string]struct{})
	sigSeen := make(map[string]int)

	hasCategoryOrPurpose := false
	for _, clause := range clauses {
		infos := extractTokenInfos(clause, false)
		if len(infos) == 0 {
			continue
		}
		canons := make([]string, len(infos))
		roles := make([]BankingTokenRole, len(infos))
		clauseGovernsPurpose := false
		for i, info := range infos {
			canon, role := canonicalizeToken(info.Norm)
			canons[i] = canon
			roles[i] = role
			out.NormalizedTokens = appendUniqueString(out.NormalizedTokens, normSeen, info.Norm)
			out.CanonicalTokens = appendUniqueString(out.CanonicalTokens, canonSeen, canon)
			if role == RoleOperationHead {
				clauseGovernsPurpose = true
				out.HasOperationHead = true
			} else if role == RoleAuthMarker {
				clauseGovernsPurpose = true
				if i == 0 {
					out.HasOperationHead = true
				}
			}
		}
		for i, info := range infos {
			canon := canons[i]
			role := roles[i]
			switch role {
			case RoleUnconditionalNoise, RoleOperationHead, RoleAuthMarker:
				out.HasUnconditionalGeneric = true
				out.GenericEvidenceTokens = appendUniqueString(out.GenericEvidenceTokens, genSeen, canon)
			case RoleCategory:
				out.HasUnconditionalGeneric = true
				hasCategoryOrPurpose = true
				out.GenericEvidenceTokens = appendUniqueString(out.GenericEvidenceTokens, genSeen, canon)
			case RoleBankingPurpose:
				if clauseGovernsPurpose {
					out.HasUnconditionalGeneric = true
					hasCategoryOrPurpose = true
					out.GenericEvidenceTokens = appendUniqueString(out.GenericEvidenceTokens, genSeen, canon)
					continue
				}
				// Outside an operation-headed clause (e.g. "Интернет Плюс", "Связь Банк",
				// "Яндекс.Маркет - Заказ"), purpose words stay commercial tokens.
				out.SignificantTokens = appendTokenInfo(out.SignificantTokens, sigSeen, info)
			default:
				out.SignificantTokens = appendTokenInfo(out.SignificantTokens, sigSeen, info)
			}
		}
	}

	nonNumeric := 0
	for _, info := range out.SignificantTokens {
		if !info.IsNumeric {
			nonNumeric++
		}
	}

	switch {
	case len(out.SignificantTokens) == 0:
		if out.HasOperationHead {
			out.IsGenericOperationNarrative = true
			if hasCategoryOrPurpose {
				out.PhraseClass = NarrativeGenericPhrase
				out.ReasonCodes = []string{"generic_operation_phrase"}
			} else {
				out.PhraseClass = NarrativeGenericOnly
				out.ReasonCodes = []string{"generic_operation_only"}
			}
		} else if len(out.GenericEvidenceTokens) > 0 {
			out.PhraseClass = NarrativeGenericOnly
			out.ReasonCodes = []string{"generic_noise_or_category_only"}
		} else {
			out.PhraseClass = NarrativeUnknown
			out.ReasonCodes = []string{"empty_narrative"}
		}
	case nonNumeric == 0:
		if out.HasOperationHead || len(out.GenericEvidenceTokens) > 0 {
			out.PhraseClass = NarrativeAmbiguousGeneric
			out.ReasonCodes = []string{"numeric_with_generic_boilerplate"}
		} else {
			out.PhraseClass = NarrativeNumericOnly
			out.ReasonCodes = []string{"numeric_only"}
		}
	default:
		out.PhraseClass = NarrativeCommercialMerchant
		out.HasSufficientIdentity = true
		out.ReasonCodes = []string{"commercial_tokens_present"}
		if out.HasOperationHead {
			out.ReasonCodes = append(out.ReasonCodes, "operation_head_with_commercial_tokens")
		}
	}

	return out
}

// AnalyzeMerchantInputs analyzes optional merchant metadata separately from raw narrative text
// so operation verbs in raw descriptions cannot suppress legitimate commercial merchant names
// such as "Интернет Плюс" or "Связь Банк", while identical fallback metadata still inherits
// the generic narrative classification.
func AnalyzeMerchantInputs(merchant *string, rawDesc string) NarrativeAnalysis {
	cleanM := CleanMerchantName(merchant)
	cleanD := CanonicalizeDescription(rawDesc)
	if cleanM == "" || CanonicalizeUnicodeForMatching(cleanM) == CanonicalizeUnicodeForMatching(cleanD) {
		if cleanD == "" {
			return AnalyzeNarrative(cleanM)
		}
		return AnalyzeNarrative(rawDesc)
	}
	if cleanD == "" {
		return AnalyzeNarrative(cleanM)
	}

	mAn := AnalyzeNarrative(cleanM)
	dAn := AnalyzeNarrative(rawDesc)

	merged := NarrativeAnalysis{
		RawNarrative:            strings.TrimSpace(cleanM + " " + cleanD),
		NormalizedNarrative:     strings.TrimSpace(mAn.NormalizedNarrative + " " + dAn.NormalizedNarrative),
		HasOperationHead:        dAn.HasOperationHead || mAn.HasOperationHead,
		HasUnconditionalGeneric: mAn.HasUnconditionalGeneric || dAn.HasUnconditionalGeneric,
	}
	normSeen := make(map[string]struct{})
	canonSeen := make(map[string]struct{})
	genSeen := make(map[string]struct{})
	sigSeen := make(map[string]int)
	reasonSeen := make(map[string]struct{})

	for _, src := range []NarrativeAnalysis{mAn, dAn} {
		for _, v := range src.NormalizedTokens {
			merged.NormalizedTokens = appendUniqueString(merged.NormalizedTokens, normSeen, v)
		}
		for _, v := range src.CanonicalTokens {
			merged.CanonicalTokens = appendUniqueString(merged.CanonicalTokens, canonSeen, v)
		}
		for _, v := range src.GenericEvidenceTokens {
			merged.GenericEvidenceTokens = appendUniqueString(merged.GenericEvidenceTokens, genSeen, v)
		}
		for _, info := range src.SignificantTokens {
			merged.SignificantTokens = appendTokenInfo(merged.SignificantTokens, sigSeen, info)
		}
		for _, rc := range src.ReasonCodes {
			merged.ReasonCodes = appendUniqueString(merged.ReasonCodes, reasonSeen, rc)
		}
	}

	nonNumeric := 0
	for _, info := range merged.SignificantTokens {
		if !info.IsNumeric {
			nonNumeric++
		}
	}
	switch {
	case len(merged.SignificantTokens) == 0:
		if merged.HasOperationHead {
			merged.IsGenericOperationNarrative = true
			if dAn.PhraseClass == NarrativeGenericPhrase || mAn.PhraseClass == NarrativeGenericPhrase {
				merged.PhraseClass = NarrativeGenericPhrase
			} else {
				merged.PhraseClass = NarrativeGenericOnly
			}
		} else if len(merged.GenericEvidenceTokens) > 0 {
			merged.PhraseClass = NarrativeGenericOnly
		} else {
			merged.PhraseClass = NarrativeUnknown
		}
	case nonNumeric == 0:
		if merged.HasOperationHead || len(merged.GenericEvidenceTokens) > 0 {
			merged.PhraseClass = NarrativeAmbiguousGeneric
		} else {
			merged.PhraseClass = NarrativeNumericOnly
		}
	default:
		merged.PhraseClass = NarrativeCommercialMerchant
		merged.HasSufficientIdentity = true
	}

	return merged
}

// extractTokenInfos is the single canonical tokenizer for merchant matching.
// It splits raw NFC-composed text BEFORE any 1-to-many ligature, compatibility, or transliteration
// expansion so single-character identifiers ("ß", "æ", "œ", "þ", "ĳ", "ﬁ", "ﬂ", "X", "Я", "Щ", etc.)
// cannot bypass the 2-rune minimum (preserving CJK ideographs), then canonicalizes Unicode
// (compatibility-folding Fullwidth Latin & Mathematical Alphanumerics while preserving Cyrillic NFC
// and Greek script identity), flags intra-token multi-script homoglyphs using exact Unicode scripts,
// transliterates while preserving digits/leading zeros, and optionally filters stop/category words.
func extractTokenInfos(text string, filterStopWords bool) []SignificantTokenInfo {
	preTokens := splitRawPreExpansionTokens(text)
	seen := make(map[string]int)
	var infos []SignificantTokenInfo
	for _, rawTok := range preTokens {
		// Enforce minimum token length BEFORE ALL expansions (ligatures ß/æ/œ/þ/ĳ, NFKD ligatures
		// ﬁ/ﬂ/ﬀ, Cyrillic transliteration Я/Щ/Ж, and x->ks). Legitimate CJK ideographs are preserved.
		if utf8.RuneCountInString(rawTok) < 2 && !hasCJKOrIdeograph(rawTok) {
			continue
		}
		rw := CanonicalizeUnicodeForMatching(rawTok)
		if utf8.RuneCountInString(rw) < 2 && !hasCJKOrIdeograph(rw) {
			continue
		}
		norm := NormalizeForMatching(rw)
		var cleaned strings.Builder
		cleaned.Grow(len(norm))
		for _, r := range norm {
			if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || unicode.IsLetter(r) || unicode.IsDigit(r) {
				cleaned.WriteRune(r)
			}
		}
		tok := cleaned.String()
		if utf8.RuneCountInString(tok) < 2 && !hasCJKOrIdeograph(tok) {
			continue
		}
		if filterStopWords && isMerchantStopWord(tok) {
			continue
		}
		cyr := hasCyrillic(rw)
		lat := hasLatin(rw)
		mixed := hasMixedScriptsInToken(rw)
		if idx, exists := seen[tok]; exists {
			infos[idx].HasCyr = infos[idx].HasCyr || cyr
			infos[idx].HasLat = infos[idx].HasLat || lat
			infos[idx].HasMixedScript = infos[idx].HasMixedScript || mixed
			continue
		}
		seen[tok] = len(infos)
		infos = append(infos, SignificantTokenInfo{
			Norm:           tok,
			HasCyr:         cyr,
			HasLat:         lat,
			HasMixedScript: mixed,
			IsNumeric:      isAllDigits(tok),
		})
	}
	return infos
}

// ExtractSignificantTokenInfos splits raw text before transliteration, runs bounded banking
// morphology & phrase classification, and preserves per-token script & numeric metadata.
func ExtractSignificantTokenInfos(text string) []SignificantTokenInfo {
	return AnalyzeNarrative(text).SignificantTokens
}

// TokenizeSignificantMerchant extracts normalized, transliterated non-stop-word tokens
// (including numeric and alphanumeric tokens) via AnalyzeNarrative.
func TokenizeSignificantMerchant(text string) map[string]struct{} {
	infos := AnalyzeNarrative(text).SignificantTokens
	tokens := make(map[string]struct{}, len(infos))
	for _, info := range infos {
		tokens[info.Norm] = struct{}{}
	}
	return tokens
}

// AllTokensExtract extracts all normalized tokens without stop-word filtering (minimum 2 chars,
// including numeric and alphanumeric tokens) using the canonical tokenizer.
func AllTokensExtract(text string) map[string]struct{} {
	infos := extractTokenInfos(text, false)
	tokens := make(map[string]struct{}, len(infos))
	for _, info := range infos {
		tokens[info.Norm] = struct{}{}
	}
	return tokens
}

// CleanMerchantName normalizes a merchant name string.
func CleanMerchantName(name *string) string {
	if name == nil {
		return ""
	}
	return strings.ToLower(strings.Join(strings.Fields(*name), " "))
}

// TokenizeMerchant splits text into meaningful Unicode-canonicalized lowercase tokens
// (enforcing minimum length prior to compatibility/ligature expansion).
func TokenizeMerchant(text string) map[string]struct{} {
	preTokens := splitRawPreExpansionTokens(text)
	tokens := make(map[string]struct{})
	for _, rawTok := range preTokens {
		if utf8.RuneCountInString(rawTok) < 2 && !hasCJKOrIdeograph(rawTok) {
			continue
		}
		tok := CanonicalizeUnicodeForMatching(rawTok)
		if utf8.RuneCountInString(tok) >= 2 || hasCJKOrIdeograph(tok) {
			tokens[tok] = struct{}{}
		}
	}
	return tokens
}

// hasCyrillic reports whether s contains at least one Cyrillic rune.
func hasCyrillic(s string) bool {
	for _, r := range s {
		if r >= 0x0400 && r <= 0x04FF {
			return true
		}
	}
	return false
}

// hasLatin reports whether s contains at least one ASCII Latin letter.
func hasLatin(s string) bool {
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') {
			return true
		}
	}
	return false
}

// phoneticSkeleton produces a deterministic phonetic skeleton for cross-script token comparison
// (e.g. "ashan"/"auchan" -> "asan", "lerua"/"leroy" -> "lara", "merlen"/"merlin" -> "marlan"/"marlin").
func phoneticSkeleton(tok string) string {
	replacer := strings.NewReplacer(
		"shch", "s",
		"sch", "s",
		"ch", "s",
		"sh", "s",
		"zh", "s",
		"kh", "k",
		"ck", "k",
		"ph", "f",
		"au", "a",
		"ou", "u",
		"oy", "a",
		"ey", "e",
		"ua", "a",
		"ya", "a",
		"yu", "u",
		"ts", "c",
		"ks", "k",
	)
	s := replacer.Replace(tok)
	var sb strings.Builder
	sb.Grow(len(s))
	var last byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch c {
		case 'c', 'q':
			c = 'k'
		case 'w':
			c = 'v'
		case 'y', 'j':
			c = 'i'
		case 'e', 'o', 'u':
			c = 'a'
		}
		if c != last {
			sb.WriteByte(c)
			last = c
		}
	}
	return sb.String()
}

// levenshteinDistance computes edit distance between two ASCII strings using integer arithmetic only.
func levenshteinDistance(a, b string) int {
	la, lb := len(a), len(b)
	if la == 0 {
		return lb
	}
	if lb == 0 {
		return la
	}
	prev := make([]int, lb+1)
	curr := make([]int, lb+1)
	for j := 0; j <= lb; j++ {
		prev[j] = j
	}
	for i := 1; i <= la; i++ {
		curr[0] = i
		for j := 1; j <= lb; j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			del := prev[j] + 1
			ins := curr[j-1] + 1
			sub := prev[j-1] + cost
			m := del
			if ins < m {
				m = ins
			}
			if sub < m {
				m = sub
			}
			curr[j] = m
		}
		prev, curr = curr, prev
	}
	return prev[lb]
}

// tokensPhoneticallyPlausible checks if any cross-script significant token pair
// (one token containing Cyrillic and the other containing Latin prior to transliteration)
// has a strong deterministic phonetic skeleton similarity (>= 65%, integer-only check).
func tokensPhoneticallyPlausible(stTokens, candTokens []SignificantTokenInfo) bool {
	for _, t1 := range stTokens {
		s1 := phoneticSkeleton(t1.Norm)
		if len(s1) < 3 {
			continue
		}
		for _, t2 := range candTokens {
			if !((t1.HasCyr && t2.HasLat) || (t2.HasCyr && t1.HasLat)) {
				continue
			}
			s2 := phoneticSkeleton(t2.Norm)
			if len(s2) < 3 {
				continue
			}
			maxLen := len(s1)
			if len(s2) > maxLen {
				maxLen = len(s2)
			}
			dist := levenshteinDistance(s1, s2)
			// Require similarity >= 65% (distance <= 35% of maxLen) using pure integer arithmetic
			if dist*100 <= maxLen*35 {
				return true
			}
		}
	}
	return false
}

// NormalizeCardMaskLast4 extracts the trailing 4 digits of a card mask (e.g. "*1234" or "****1234" -> "1234").
func NormalizeCardMaskLast4(mask *string) string {
	if mask == nil {
		return ""
	}
	var digits strings.Builder
	for _, r := range *mask {
		if r >= '0' && r <= '9' {
			digits.WriteRune(r)
		}
	}
	d := digits.String()
	if len(d) < 4 {
		return ""
	}
	return d[len(d)-4:]
}

// MerchantMatchEvidence captures both the merchant similarity classification and conservative
// structural evidence used by the downstream settlement eligibility policy.
type MerchantMatchEvidence struct {
	Classification       MerchantMatchClassification
	SharedTokens         int
	OnlyStagedTokens     int
	OnlyCandidateTokens  int
	AllSharedNumeric     bool
	HasConflictingTokens bool
	AutoSettleEligible   bool
}

// extractQualifierTokenSet returns all canonicalized tokens excluding pure noise words,
// operation heads, and context-active banking purposes, retaining both meaningful brand tokens and
// business-category/product-line qualifiers (e.g. "market", "bank", "taxi", "go") to detect
// parent-brand submerchant conflicts like "Yandex Go" vs "Yandex Market".
func extractQualifierTokenSet(text string) map[string]struct{} {
	out := make(map[string]struct{})
	for _, clause := range splitNarrativeClauses(text) {
		infos := extractTokenInfos(clause, false)
		if len(infos) == 0 {
			continue
		}
		canons := make([]string, len(infos))
		roles := make([]BankingTokenRole, len(infos))
		clauseGovernsPurpose := false
		for i, info := range infos {
			canon, role := canonicalizeToken(info.Norm)
			canons[i] = canon
			roles[i] = role
			if role == RoleOperationHead || role == RoleAuthMarker {
				clauseGovernsPurpose = true
			}
		}
		for i, info := range infos {
			switch roles[i] {
			case RoleUnconditionalNoise, RoleOperationHead, RoleAuthMarker:
				continue
			case RoleBankingPurpose:
				if clauseGovernsPurpose {
					continue
				}
				out[info.Norm] = struct{}{}
			case RoleCategory:
				out[canons[i]] = struct{}{}
			default:
				out[info.Norm] = struct{}{}
			}
		}
	}
	return out
}

func mergeQualifierSets(a, b map[string]struct{}) map[string]struct{} {
	out := make(map[string]struct{}, len(a)+len(b))
	for k := range a {
		out[k] = struct{}{}
	}
	for k := range b {
		out[k] = struct{}{}
	}
	return out
}

func hasIndependentCommercialMerchant(cleanM, cleanD string, mTokens map[string]struct{}) bool {
	if cleanM == "" || len(mTokens) == 0 {
		return false
	}
	if CanonicalizeUnicodeForMatching(cleanM) == CanonicalizeUnicodeForMatching(cleanD) {
		return false
	}
	return !AnalyzeNarrative(cleanM).HasOperationHead
}

// hasQualifierConflict reports whether two non-noise qualifier token sets both contain
// mutually exclusive tokens (i.e. each side has at least one brand or category/product-line
// qualifier absent from the other side).
func hasQualifierConflict(a, b map[string]struct{}) bool {
	onlyA := false
	for tok := range a {
		if _, ok := b[tok]; !ok {
			onlyA = true
			break
		}
	}
	if !onlyA {
		return false
	}
	for tok := range b {
		if _, ok := a[tok]; !ok {
			return true
		}
	}
	return false
}

// EvaluateMerchantMatch implements the conservative merchant identity decision model:
//   - Generic category/stop words and Russian/Latin banking phrases never establish merchant identity on their own.
//   - Mutually exclusive distinguishing tokens or product-line qualifiers on both sides
//     (e.g. "Yandex Go" vs "Yandex Market", "Sber Bank" vs "Sber Market", or "585 Gold" vs "585 Silver")
//     prevent automatic settlement even when parent merchant_name is identical.
//   - Numeric-only shared tokens with additional unshared words never auto-settle.
//   - Unverified operation-headed prefixes with unshared commercial additions never auto-settle.
//   - Cross-script phonetic plausibility always routes to MerchantAmbiguous (manual review).
func EvaluateMerchantMatch(stMerchant *string, stRawDesc string, candMerchant *string, candRawDesc string) MerchantMatchEvidence {
	stCleanM := CleanMerchantName(stMerchant)
	candCleanM := CleanMerchantName(candMerchant)
	stCleanD := CanonicalizeDescription(stRawDesc)
	candCleanD := CanonicalizeDescription(candRawDesc)

	stMerchAnalysis := AnalyzeNarrative(stCleanM)
	candMerchAnalysis := AnalyzeNarrative(candCleanM)
	stDescAnalysis := AnalyzeNarrative(stCleanD)
	candDescAnalysis := AnalyzeNarrative(candCleanD)

	stMerchantTokens := TokenizeSignificantMerchant(stCleanM)
	candMerchantTokens := TokenizeSignificantMerchant(candCleanM)
	stDescTokens := TokenizeSignificantMerchant(stCleanD)
	candDescTokens := TokenizeSignificantMerchant(candCleanD)

	stCombined := stCleanM + " " + stCleanD
	candCombined := candCleanM + " " + candCleanD

	stMerged := AnalyzeMerchantInputs(stMerchant, stRawDesc)
	candMerged := AnalyzeMerchantInputs(candMerchant, candRawDesc)
	stTokenInfos := stMerged.SignificantTokens
	candTokenInfos := candMerged.SignificantTokens

	stQualifiers := mergeQualifierSets(extractQualifierTokenSet(stCleanM), extractQualifierTokenSet(stCleanD))
	candQualifiers := mergeQualifierSets(extractQualifierTokenSet(candCleanM), extractQualifierTokenSet(candCleanD))
	qualifierConflict := hasQualifierConflict(stQualifiers, candQualifiers)

	stTokens := make(map[string]SignificantTokenInfo, len(stTokenInfos))
	for _, info := range stTokenInfos {
		stTokens[info.Norm] = info
	}
	candTokens := make(map[string]SignificantTokenInfo, len(candTokenInfos))
	for _, info := range candTokenInfos {
		candTokens[info.Norm] = info
	}

	if len(stTokens) > 0 && len(candTokens) > 0 {
		shared := 0
		allSharedNumeric := true
		hasMixedScriptToken := false
		for tok, info := range stTokens {
			if info.HasMixedScript {
				hasMixedScriptToken = true
			}
			if candInfo, ok := candTokens[tok]; ok {
				shared++
				if !info.IsNumeric {
					allSharedNumeric = false
				}
				if candInfo.HasMixedScript {
					hasMixedScriptToken = true
				}
			}
		}
		for _, info := range candTokens {
			if info.HasMixedScript {
				hasMixedScriptToken = true
				break
			}
		}
		if shared == 0 {
			allSharedNumeric = false
		}
		onlySt := len(stTokens) - shared
		onlyCand := len(candTokens) - shared
		hasConflict := onlySt > 0 && onlyCand > 0

		ev := MerchantMatchEvidence{
			SharedTokens:         shared,
			OnlyStagedTokens:     onlySt,
			OnlyCandidateTokens:  onlyCand,
			AllSharedNumeric:     allSharedNumeric,
			HasConflictingTokens: hasConflict || qualifierConflict,
		}

		// Case 1: Zero shared meaningful tokens
		if shared == 0 {
			if tokensPhoneticallyPlausible(stTokenInfos, candTokenInfos) {
				ev.Classification = MerchantAmbiguous
				return ev
			}
			ev.Classification = MerchantContradictory
			return ev
		}

		// Case 2: Both sides have mutually exclusive distinguishing brand tokens (e.g. "Sber Prime" vs
		// "Sber Zvuk", or "585 Gold" vs "585 Silver"). Never auto-settle even if merchant_name is identical.
		if hasConflict {
			if allSharedNumeric {
				ev.Classification = MerchantContradictory
				return ev
			}
			ev.Classification = MerchantAmbiguous
			return ev
		}

		// Case 3: Exact meaningful token-set equality (onlySt == 0 && onlyCand == 0)
		if shared == len(stTokens) && shared == len(candTokens) {
			if qualifierConflict || hasMixedScriptToken {
				// Conflicting product-line/category qualifiers (e.g. "Sber Bank" vs "Sber Market")
				// or intra-token Cyrillic/Latin homoglyphs (e.g. "Сafé" / "ОZОN") -> manual review, never auto-settle.
				ev.Classification = MerchantAmbiguous
				return ev
			}
			if allSharedNumeric {
				// Purely numeric shared tokens (e.g. "12345", "36.6", "Pharmacy 36.6") cannot safely
				// absorb unshared noise/category/comment suffixes or metadata differences ("12345 - Hotel",
				// "36.6 - Card", "Pharmacy 36.6 - Card"): only exact identical numeric descriptions &
				// identical cleaned merchant_name metadata qualify (ADV-71R4-001).
				stAll := AllTokensExtract(stCombined)
				candAll := AllTokensExtract(candCombined)
				if !tokenSetsEqual(stAll, candAll) ||
					CanonicalizeUnicodeForMatching(stCleanD) != CanonicalizeUnicodeForMatching(candCleanD) ||
					CanonicalizeUnicodeForMatching(stCleanM) != CanonicalizeUnicodeForMatching(candCleanM) {
					ev.Classification = MerchantAmbiguous
					return ev
				}
			}
			ev.AutoSettleEligible = true
			if (len(stMerchantTokens) > 0 && len(candMerchantTokens) > 0 &&
				CanonicalizeUnicodeForMatching(stCleanM) == CanonicalizeUnicodeForMatching(candCleanM)) ||
				(len(stDescTokens) > 0 && len(candDescTokens) > 0 &&
					CanonicalizeUnicodeForMatching(stCleanD) == CanonicalizeUnicodeForMatching(candCleanD)) {
				ev.Classification = MerchantExactMatch
				return ev
			}
			ev.Classification = MerchantNormalizedMatch
			return ev
		}

		// Case 4: Strict subset overlap (one side is more specific, the other adds no conflicting brand tokens)
		if allSharedNumeric || hasMixedScriptToken {
			// Numeric-only shared tokens (e.g. "36.6" vs "36.6 Rigla") or intra-token mixed-script
			// homoglyphs (e.g. "Сafé" vs "Сafé Pushkin") never auto-settle -> require manual review.
			ev.Classification = MerchantAmbiguous
			return ev
		}
		// Guard against unseen generic operation-headed prefixes ("Оплата незнакомого сбора" vs
		// "Оплата незнакомого сбора - Лукойл"): if the less-specific subset side is governed by an
		// operation head without independent non-narrative merchant_name metadata, fail closed.
		_ = stMerchAnalysis
		_ = candMerchAnalysis
		if (onlySt == 0 && onlyCand > 0 && stDescAnalysis.HasOperationHead && !hasIndependentCommercialMerchant(stCleanM, stCleanD, stMerchantTokens)) ||
			(onlyCand == 0 && onlySt > 0 && candDescAnalysis.HasOperationHead && !hasIndependentCommercialMerchant(candCleanM, candCleanD, candMerchantTokens)) {
			ev.Classification = MerchantAmbiguous
			return ev
		}

		ev.Classification = MerchantProbableMatch
		// Conservative settlement gate: if the two sides carry mutually exclusive product-line/category
		// qualifiers (e.g. "Yandex Go" vs "Yandex Market"), keep probable classification for UI review
		// but disallow automatic settlement!
		ev.AutoSettleEligible = !qualifierConflict
		return ev
	}

	// One side has meaningful tokens and the other has only stop/category words or is empty
	if len(stTokens) > 0 || len(candTokens) > 0 {
		return MerchantMatchEvidence{Classification: MerchantContradictory}
	}

	// Neither side has meaningful tokens (only stop/category words or completely empty)
	stAll := AllTokensExtract(stCleanM + " " + stCleanD)
	candAll := AllTokensExtract(candCleanM + " " + candCleanD)
	if len(stAll) == 0 && len(candAll) == 0 {
		return MerchantMatchEvidence{Classification: MerchantAmbiguous}
	}
	if len(stAll) > 0 && tokenSetsEqual(stAll, candAll) {
		return MerchantMatchEvidence{Classification: MerchantAmbiguous}
	}

	return MerchantMatchEvidence{Classification: MerchantContradictory}
}

func tokenSetsEqual(a, b map[string]struct{}) bool {
	if len(a) != len(b) {
		return false
	}
	for tok := range a {
		if _, ok := b[tok]; !ok {
			return false
		}
	}
	return true
}

func hasNonNumericSignificantToken(text string) bool {
	for _, info := range ExtractSignificantTokenInfos(text) {
		if !info.IsNumeric {
			return true
		}
	}
	return false
}

// ClassifyMerchantMatch evaluates whether staged row merchant/description matches
// an existing candidate pending transaction with confidence classification.
func ClassifyMerchantMatch(stMerchant *string, stRawDesc string, candMerchant *string, candRawDesc string) MerchantMatchClassification {
	return EvaluateMerchantMatch(stMerchant, stRawDesc, candMerchant, candRawDesc).Classification
}

// CheckMerchantCompatibility evaluates whether staged row merchant/description matches
// an existing candidate pending transaction.
// Returns (matches, isContradictory).
func CheckMerchantCompatibility(stMerchant *string, stRawDesc string, candMerchant *string, candRawDesc string) (bool, bool) {
	cls := ClassifyMerchantMatch(stMerchant, stRawDesc, candMerchant, candRawDesc)
	switch cls {
	case MerchantExactMatch, MerchantNormalizedMatch, MerchantProbableMatch:
		return true, false
	case MerchantContradictory:
		return false, true
	default:
		return false, false
	}
}

func sharedCSVPrefixHasSignificantIdentity(descA, descB string) bool {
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
			if !hasNonNumericSignificantToken(a) {
				continue
			}
			an := AnalyzeNarrative(a)
			if an.HasOperationHead && !tokenSetsEqual(TokenizeSignificantMerchant(descA), TokenizeSignificantMerchant(descB)) {
				continue
			}
			return true
		}
	}
	return false
}

// SameStatusMerchantNamesCompatible enforces that optional merchant_name metadata across two
// same-status transactions never pairs a transaction carrying unshared significant merchant_name
// metadata with a row lacking it or carrying a different merchant.
func SameStatusMerchantNamesCompatible(a, b *string) bool {
	ca := CleanMerchantName(a)
	cb := CleanMerchantName(b)
	tokA := TokenizeSignificantMerchant(ca)
	tokB := TokenizeSignificantMerchant(cb)
	if len(tokA) == 0 && len(tokB) == 0 {
		return ca == cb
	}
	if len(tokA) == 0 || len(tokB) == 0 {
		return false
	}
	mEv := EvaluateMerchantMatch(a, "", b, "")
	return mEv.AutoSettleEligible && mEv.Classification >= MerchantNormalizedMatch
}

// EvaluateSameStatusDuplicateMerchant enforces canonical merchant identity compatibility for
// same-status duplicate detection across both CSV deduplication and online ingestion.
//   - Rejects MerchantContradictory and HasConflictingTokens unconditionally (never overridden by aliases or suffixes).
//   - Restricts CSV " - " comment-suffix bridging to compatible merchant_name parity where the shared
//     prefix itself contains non-stopword merchant identity.
//   - Permits exact duplicate suppression on identical canonical descriptions & clean merchant names
//     only when no contradiction or conflict exists.
func EvaluateSameStatusDuplicateMerchant(
	incomingMerchant *string,
	incomingRawDesc string,
	existingMerchant *string,
	existingRawDesc string,
	allowCommentBridge bool,
) (compatible bool, isContradictory bool) {
	ev := EvaluateMerchantMatch(incomingMerchant, incomingRawDesc, existingMerchant, existingRawDesc)
	if ev.Classification == MerchantContradictory || ev.HasConflictingTokens {
		return false, true
	}

	if ev.AutoSettleEligible && ev.Classification >= MerchantProbableMatch {
		if !SameStatusMerchantNamesCompatible(incomingMerchant, existingMerchant) {
			return false, true
		}
		if CanonicalizeDescription(incomingRawDesc) != CanonicalizeDescription(existingRawDesc) &&
			DescriptionsMatchCrossSource(existingRawDesc, incomingRawDesc) {
			if !allowCommentBridge || !sharedCSVPrefixHasSignificantIdentity(existingRawDesc, incomingRawDesc) {
				return false, true
			}
		}
		return true, false
	}

	if CanonicalizeDescription(incomingRawDesc) == CanonicalizeDescription(existingRawDesc) &&
		CleanMerchantName(incomingMerchant) == CleanMerchantName(existingMerchant) {
		return true, false
	}

	return false, false
}

// SettlementDecision encodes the explicit fail-closed outcome for pending settlement
// and cancellation candidate selection.
type SettlementDecision int

const (
	SettlementDecisionNone         SettlementDecision = iota // No compatible pending candidates exist
	SettlementDecisionAutoSettle                             // Unambiguous single pending candidate eligible for auto-link
	SettlementDecisionManualReview                           // Ambiguous or competing candidates; requires explicit user review
)

// PendingMatchCandidate represents a non-contradictory pending transaction candidate evaluated
// by SelectPendingSettlementCandidate / SelectPendingCancellationCandidate.
type PendingMatchCandidate struct {
	ID                   uuid.UUID
	AmountMinor          int64
	IsExactAmount        bool
	Confidence           MerchantMatchClassification
	CardAmbiguous        bool
	AutoSettleIneligible bool
}

// SelectPendingSettlementCandidate applies an exhaustive, fail-closed decision matrix over
// all non-contradictory pending candidates for an incoming posted transaction.
//
// Invariants:
//   - 0 candidates -> SettlementDecisionNone
//   - >1 candidates of ANY confidence combination (including 1 exact + 1 probable, 1 exact + 1 ambiguous,
//     multiple exact, multiple probable, etc.) -> ALWAYS SettlementDecisionManualReview (nil ID).
//     No fall-through from a higher confidence bucket to a lower confidence bucket is possible.
//   - 1 candidate with CardAmbiguous or AutoSettleIneligible -> SettlementDecisionManualReview.
//   - 1 candidate with Confidence >= MerchantNormalizedMatch -> SettlementDecisionAutoSettle.
//   - 1 candidate with Confidence == MerchantProbableMatch && IsExactAmount -> SettlementDecisionAutoSettle.
//   - 1 candidate with Confidence == MerchantProbableMatch && !IsExactAmount -> SettlementDecisionManualReview.
//   - 1 candidate with Confidence == MerchantAmbiguous -> SettlementDecisionManualReview.
func SelectPendingSettlementCandidate(candidates []PendingMatchCandidate) (SettlementDecision, *uuid.UUID) {
	if len(candidates) == 0 {
		return SettlementDecisionNone, nil
	}
	if len(candidates) > 1 {
		return SettlementDecisionManualReview, nil
	}
	cand := candidates[0]
	if cand.CardAmbiguous || cand.AutoSettleIneligible {
		return SettlementDecisionManualReview, nil
	}
	if cand.Confidence >= MerchantNormalizedMatch {
		id := cand.ID
		return SettlementDecisionAutoSettle, &id
	}
	if cand.Confidence == MerchantProbableMatch && cand.IsExactAmount {
		id := cand.ID
		return SettlementDecisionAutoSettle, &id
	}
	return SettlementDecisionManualReview, nil
}

// SelectPendingCancellationCandidate applies the same fail-closed decision matrix when matching
// an incoming cancelled statement row against open pending authorization holds.
func SelectPendingCancellationCandidate(candidates []PendingMatchCandidate) (SettlementDecision, *uuid.UUID) {
	return SelectPendingSettlementCandidate(candidates)
}

// EvaluateCardMaskCompatibility evaluates card identity across incoming staged and existing rows.
//   - Malformed non-empty masks fail closed (compatible=false, ambiguous=true).
//   - Contradictory masks fail closed (compatible=false, ambiguous=false).
//   - One-sided mask fails closed when requireBothIfOnePresent is true (never invents compatibility).
//   - Absent masks on both sides are neutral (compatible=true, ambiguous=false) and never act as positive evidence.
func EvaluateCardMaskCompatibility(stMask, exMask *string, requireBothIfOnePresent bool) (compatible bool, ambiguous bool) {
	stRaw := ""
	if stMask != nil {
		stRaw = strings.TrimSpace(*stMask)
	}
	exRaw := ""
	if exMask != nil {
		exRaw = strings.TrimSpace(*exMask)
	}
	stHas := stRaw != ""
	exHas := exRaw != ""
	if !stHas && !exHas {
		return true, false
	}
	var st4, ex4 string
	if stHas {
		st4 = NormalizeCardMaskLast4(&stRaw)
		if len(st4) != 4 {
			return false, true
		}
	}
	if exHas {
		ex4 = NormalizeCardMaskLast4(&exRaw)
		if len(ex4) != 4 {
			return false, true
		}
	}
	if stHas && exHas {
		if st4 != ex4 {
			return false, false
		}
		return true, false
	}
	if requireBothIfOnePresent {
		return false, true
	}
	return true, false
}
