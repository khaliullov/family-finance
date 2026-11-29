package api

import (
	"os"
	"path/filepath"
	"regexp"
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
