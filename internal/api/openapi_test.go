package api

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

func TestOpenAPIV1ContractValidation(t *testing.T) {
	specPath := filepath.Join("..", "..", "docs", "openapi", "v1.yaml")
	rawBytes, err := os.ReadFile(specPath)
	if err != nil {
		t.Fatalf("failed to read %s: %v", specPath, err)
	}
	spec := string(rawBytes)

	// 1. Version, server prefix, and auth scheme
	requiredFragments := []string{
		"openapi: 3.1.0",
		"url: /api/v1",
		"BearerAuth:",
		"scheme: bearer",
		"bearerFormat: JWT",
		"application/problem+json:",
		"ProblemDetails:",
		"request_id:",
		"invalid_params:",
		"MoneyDTO:",
		"XFamilyID:",
		"IdempotencyKey:",
		"IdempotencyReplayed:",
		"PageLimit:",
		"PageCursor:",
	}
	for _, frag := range requiredFragments {
		if !strings.Contains(spec, frag) {
			t.Errorf("docs/openapi/v1.yaml missing required contract fragment %q", frag)
		}
	}

	// 2. Every Stage 4.0-4.3 implemented /api/v1 path must be documented
	implementedPaths := []string{
		"  /health:",
		"  /ready:",
		"  /auth/register:",
		"  /auth/login:",
		"  /auth/refresh:",
		"  /auth/logout:",
		"  /auth/me:",
		"  /auth/sessions:",
		"  /auth/sessions/{id}:",
		"  /accounts:",
		"  /accounts/{id}:",
		"  /accounts/{id}/archive:",
		"  /accounts/{id}/balance:",
		"  /accounts/{id}/cards:",
		"  /cards/{id}:",
		"  /cards/{id}/close:",
		"  /categories:",
		"  /categories/{id}:",
		"  /categories/{id}/archive:",
		"  /rules:",
		"  /rules/{id}:",
		"  /transfers/suggested:",
		"  /transfers/{id}/confirm:",
		"  /transfers/{id}/reject:",
		"  /transfers/manual-link:",
		"  /transactions:",
		"  /transactions/{id}:",
		"  /transactions/{id}/splits:",
		"  /transactions/entries/{id}/category:",
		"  /manual-transactions:",
		"  /manual-transactions/{id}:",
		"  /transfers:",
		"  /analytics/summary:",
		"  /analytics/cashflow:",
		"  /analytics/categories:",
		"  /analytics/accounts:",
		"  /connections:",
		"  /imports:",
	}
	for _, p := range implementedPaths {
		if !strings.Contains(spec, p) {
			t.Errorf("docs/openapi/v1.yaml missing implemented endpoint %q", strings.TrimSpace(p))
		}
	}

	// 3. Deferred / unimplemented endpoints must NOT be speculatively listed in v1.yaml
	deferredPaths := []string{
		"  /families/members:",
		"  /jobs/{id}:",
	}
	for _, p := range deferredPaths {
		if strings.Contains(spec, p) {
			t.Errorf("docs/openapi/v1.yaml must not list unimplemented endpoint %q", strings.TrimSpace(p))
		}
	}

	// 4. Strict no-float policy on monetary, confidence_score, and share_percent fields
	lines := strings.Split(spec, "\n")
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasSuffix(trimmed, "_minor:") || trimmed == "confidence_score:" || trimmed == "share_percent:" {
			windowEnd := i + 5
			if windowEnd > len(lines) {
				windowEnd = len(lines)
			}
			window := strings.Join(lines[i:windowEnd], "\n")
			if strings.Contains(window, "format: float") || strings.Contains(window, "format: double") || strings.Contains(window, "type: number") {
				t.Errorf("line %d (%s) violates zero-float monetary contract:\n%s", i+1, trimmed, window)
			}
		}
	}

	// 5. Examples must never contain real personal/banking data (PANs, JWTs, bank cookies, real email domains)
	unmaskedPAN := regexp.MustCompile(`\b\d{13,19}\b`)
	if m := unmaskedPAN.FindString(spec); m != "" {
		t.Errorf("docs/openapi/v1.yaml contains unmasked PAN-like number: %q", m)
	}
	if jwtPattern.MatchString(spec) {
		t.Errorf("docs/openapi/v1.yaml contains a real/literal JWT")
	}
	for _, forbidden := range []string{"psid=", "wses=", "@gmail.com", "@yandex.ru", "@mail.ru"} {
		if strings.Contains(strings.ToLower(spec), forbidden) {
			t.Errorf("docs/openapi/v1.yaml contains prohibited real-looking personal/banking example %q", forbidden)
		}
	}
}

func TestOpenAPIV1ProblemCodesMatchCodebase(t *testing.T) {
	specPath := filepath.Join("..", "..", "docs", "openapi", "v1.yaml")
	rawBytes, err := os.ReadFile(specPath)
	if err != nil {
		t.Fatalf("failed to read %s: %v", specPath, err)
	}
	specCodes := extractOpenAPIProblemCodeEnum(t, string(rawBytes))

	wantSet := make(map[string]bool)
	for _, c := range AllProblemCodes() {
		wantSet[c] = true
	}
	gotSet := make(map[string]bool)
	for _, c := range specCodes {
		if gotSet[c] {
			t.Errorf("duplicate problem code %q in ProblemDetails.properties.code.enum", c)
		}
		gotSet[c] = true
	}

	var missingFromSpec, extraInSpec []string
	for c := range wantSet {
		if !gotSet[c] {
			missingFromSpec = append(missingFromSpec, c)
		}
	}
	for c := range gotSet {
		if !wantSet[c] {
			extraInSpec = append(extraInSpec, c)
		}
	}
	sort.Strings(missingFromSpec)
	sort.Strings(extraInSpec)
	if len(missingFromSpec) > 0 {
		t.Errorf("ProblemDetails.properties.code.enum missing API codes: %v", missingFromSpec)
	}
	if len(extraInSpec) > 0 {
		t.Errorf("ProblemDetails.properties.code.enum contains unknown codes: %v", extraInSpec)
	}
}

func extractOpenAPIProblemCodeEnum(t *testing.T, spec string) []string {
	t.Helper()
	lines := strings.Split(spec, "\n")
	inSchemas := false
	inProblemDetails := false
	inCodeProp := false
	inEnum := false
	var codes []string

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if !inSchemas {
			if line == "  schemas:" {
				inSchemas = true
			}
			continue
		}
		if !inProblemDetails {
			if line == "    ProblemDetails:" {
				inProblemDetails = true
			}
			continue
		}
		// Exit ProblemDetails when hitting next schema at 4-space indentation
		if strings.HasPrefix(line, "    ") && !strings.HasPrefix(line, "     ") && line != "    ProblemDetails:" {
			break
		}
		if !inCodeProp {
			if line == "        code:" {
				inCodeProp = true
			}
			continue
		}
		if strings.HasPrefix(line, "        ") && !strings.HasPrefix(line, "         ") && line != "        code:" {
			break
		}
		if !inEnum {
			if line == "          enum:" {
				inEnum = true
			}
			continue
		}
		if strings.HasPrefix(line, "            - ") {
			code := strings.TrimSpace(strings.TrimPrefix(line, "            - "))
			code = strings.Trim(code, `"'`)
			codes = append(codes, code)
		} else {
			break
		}
	}
	if len(codes) == 0 {
		t.Fatal("failed to locate ProblemDetails.properties.code.enum in docs/openapi/v1.yaml")
	}
	return codes
}

func TestOpenAPIV1StatementImportsContract(t *testing.T) {
	specPath := filepath.Join("..", "..", "docs", "openapi", "v1.yaml")
	raw, err := os.ReadFile(specPath)
	if err != nil {
		t.Fatalf("failed to read %s: %v", specPath, err)
	}
	spec := string(raw)

	requiredImportFragments := []string{
		"/imports/{id}/rows/{row_id}:",
		"operationId: updateStagedImportRow",
		"operationId: listStatementImports",
		"operationId: uploadStatementImport",
		"operationId: getStatementImport",
		"operationId: previewStatementImport",
		"operationId: approveStatementImport",
		"operationId: promoteStatementImport",
		"operationId: cancelStatementImport",
		"operationId: overrideStatementImport",
		"ImportSummary:",
		"StagedRowPreview:",
		"ImportPreviewResponse:",
		"ImportHistoryResponse:",
		"UpdateStagedRowRequest:",
		"ApproveBatchRequest:",
		"ReconciliationOverrideRequest:",
		"PromotionResult:",
		"format: binary",
		"10485760",
	}
	for _, frag := range requiredImportFragments {
		if !strings.Contains(spec, frag) {
			t.Errorf("docs/openapi/v1.yaml missing required statement import contract fragment %q", frag)
		}
	}
}
