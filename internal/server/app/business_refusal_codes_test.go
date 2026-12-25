package app

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api"
)

// The documentation lists every code the header can carry, in both languages.
func TestRefusalCodesAreDocumented(t *testing.T) {
	for _, page := range []string{"../../../docs/explanation/control-plane-cluster.md", "../../../docs-en/explanation/control-plane-cluster.md"} {
		raw, err := os.ReadFile(page)
		if err != nil {
			t.Fatal(err)
		}
		text := string(raw)
		if !strings.Contains(text, businessRefusalHeader) || !strings.Contains(text, "`business_refusals`") {
			t.Fatalf("%s names neither the header nor the health field", page)
		}
		for _, code := range businessRefusalCodes {
			if !strings.Contains(text, "`"+code+"`") {
				t.Errorf("%s does not list the refusal code %s", page, code)
			}
		}
	}
}

// TestReadinessRefusalHeaderIsAListedCode guards ADR 0153 decision 6: the
// refusal code api.WriteReadiness(w, false) writes directly (without going
// through businessRefusals.mark) must be listed in businessRefusalCodes, must
// not be persistent, and must carry Retry-After.
func TestReadinessRefusalHeaderIsAListedCode(t *testing.T) {
	rec := httptest.NewRecorder()
	api.WriteReadiness(rec, false)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
	code := rec.Header().Get(businessRefusalHeader)
	if !slices.Contains(businessRefusalCodes, code) {
		t.Fatalf("WriteReadiness(false) wrote refusal header %q, which is not in businessRefusalCodes", code)
	}
	if proto.RefusalPersists(code) {
		t.Fatalf("WriteReadiness(false) refusal %q must not be persistent", code)
	}
	if got := rec.Header().Get("Retry-After"); got == "" {
		t.Fatalf("WriteReadiness(false) missing Retry-After header")
	}
}

// TestHAProxyReferenceConfigHealthCheckRules guards the HAProxy 2.2+ reference
// config in both language editions of control-plane-cluster.md (GWKS-993):
// `http-check expect` uses `hdr name <header>` (not `header` and not `-i`),
// and the persistent-refusal regex stays in lockstep with proto.RefusalPersists.
func TestHAProxyReferenceConfigHealthCheckRules(t *testing.T) {
	t.Run("parser", func(t *testing.T) {
		validCases := []struct {
			name         string
			line         string
			wantMatch    string
			wantNegated  bool
			wantNameMeth string
			wantHdrName  string
			wantValMeth  string
			wantValPat   string
		}{
			{
				name:      "status 200",
				line:      "http-check expect status 200",
				wantMatch: "status",
			},
			{
				name:      "prefix modifiers before status",
				line:      "http-check expect min-recv 16 comment ready status 200",
				wantMatch: "status",
			},
			{
				name:         "hdr presence default str",
				line:         "http-check expect hdr name x-gpuworks-refusal",
				wantMatch:    "hdr",
				wantNameMeth: "str",
				wantHdrName:  "x-gpuworks-refusal",
			},
			{
				name:         "hdr negated regex",
				line:         "http-check expect ! hdr name x-gpuworks-refusal value -m reg ^(member_revoked)$",
				wantMatch:    "hdr",
				wantNegated:  true,
				wantNameMeth: "str",
				wantHdrName:  "x-gpuworks-refusal",
				wantValMeth:  "reg",
				wantValPat:   "^(member_revoked)$",
			},
			{
				name:         "hdr name substring method parsed distinctly from str",
				line:         "http-check expect hdr name -m sub x-gpuworks-refusal",
				wantMatch:    "hdr",
				wantNameMeth: "sub",
				wantHdrName:  "x-gpuworks-refusal",
			},
		}
		for _, tc := range validCases {
			t.Run(tc.name, func(t *testing.T) {
				rule, ok, err := parseHAProxyExpectRule(tc.line)
				if err != nil || !ok {
					t.Fatalf("parseHAProxyExpectRule(%q) = (%+v, %v, %v), want valid rule", tc.line, rule, ok, err)
				}
				if rule.match != tc.wantMatch || rule.negated != tc.wantNegated ||
					rule.nameMeth != tc.wantNameMeth || rule.hdrName != tc.wantHdrName ||
					rule.valMeth != tc.wantValMeth || rule.valPat != tc.wantValPat {
					t.Fatalf("parseHAProxyExpectRule(%q) = %+v, want match=%q negated=%v nameMeth=%q hdrName=%q valMeth=%q valPat=%q",
						tc.line, rule, tc.wantMatch, tc.wantNegated, tc.wantNameMeth, tc.wantHdrName, tc.wantValMeth, tc.wantValPat)
				}
			})
		}

		invalidCases := []struct {
			name string
			line string
		}{
			{name: "bare http-check expect", line: "http-check expect"},
			{name: "legacy invalid header keyword", line: "http-check expect header name -i x-gpuworks-refusal"},
			{name: "invalid -i option after hdr name", line: "http-check expect hdr name -i x-gpuworks-refusal"},
			{name: "negated prefix modifier comment", line: "http-check expect ! comment foo status 200"},
			{name: "negated prefix modifier min-recv", line: "http-check expect ! min-recv 16 status 200"},
			{name: "prefix modifier with no match", line: "http-check expect comment foo"},
			{name: "name-lf with -m reg", line: "http-check expect hdr name-lf -m reg x-gpuworks-refusal"},
			{name: "value-lf with -m reg", line: "http-check expect hdr name x-gpuworks-refusal value-lf -m reg ^(a|b)$"},
		}
		for _, tc := range invalidCases {
			t.Run(tc.name, func(t *testing.T) {
				if rule, ok, err := parseHAProxyExpectRule(tc.line); err == nil {
					t.Fatalf("parseHAProxyExpectRule(%q) = (%+v, %v, nil), want error", tc.line, rule, ok)
				}
			})
		}
	})

	fixtureRaw, err := os.ReadFile("../../../test/l3/testdata/haproxy_readyz_backup.cfg")
	if err != nil {
		t.Fatal(err)
	}
	fixtureCfg := strings.TrimRight(string(fixtureRaw), "\n")

	for _, page := range []string{"../../../docs/explanation/control-plane-cluster.md", "../../../docs-en/explanation/control-plane-cluster.md"} {
		raw, err := os.ReadFile(page)
		if err != nil {
			t.Fatal(err)
		}
		blocks := extractFencedCodeBlocks(string(raw), "haproxy")
		if len(blocks) != 1 {
			t.Fatalf("%s has %d haproxy fenced code blocks, want 1", page, len(blocks))
		}
		if got := dedentFencedBlock(t, page, blocks[0]); got != fixtureCfg {
			t.Fatalf("%s haproxy fenced block drifted from test/l3/testdata/haproxy_readyz_backup.cfg:\ngot:\n%s\nwant:\n%s", page, got, fixtureCfg)
		}

		var sawStatus200, sawStatus503, sawHdrPresence bool
		var persistentPattern string
		for _, block := range blocks {
			for _, line := range strings.Split(block, "\n") {
				rule, ok, err := parseHAProxyExpectRule(line)
				if err != nil {
					t.Fatalf("%s: %v", page, err)
				}
				if !ok {
					continue
				}
				switch rule.match {
				case "status":
					if !rule.negated && rule.pattern == "200" {
						sawStatus200 = true
					}
					if !rule.negated && rule.pattern == "503" {
						sawStatus503 = true
					}
				case "hdr", "fhdr":
					if rule.nameMeth != "str" || !strings.EqualFold(rule.hdrName, businessRefusalHeader) {
						continue
					}
					if !rule.negated && rule.valPat == "" {
						sawHdrPresence = true
					}
					if rule.negated && rule.valMeth == "reg" && rule.valPat != "" {
						persistentPattern = rule.valPat
					}
				}
			}
		}

		if !sawStatus200 || !sawStatus503 || !sawHdrPresence || persistentPattern == "" {
			t.Fatalf("%s: missing expected HAProxy readyz rules (status200=%v status503=%v hdrPresence=%v persistentPattern=%q)",
				page, sawStatus200, sawStatus503, sawHdrPresence, persistentPattern)
		}
		re, err := regexp.Compile(persistentPattern)
		if err != nil {
			t.Fatalf("%s: invalid persistent-refusal regex %q: %v", page, persistentPattern, err)
		}
		for _, code := range businessRefusalCodes {
			want := proto.RefusalPersists(code)
			if got := re.MatchString(code); got != want {
				t.Errorf("%s: persistent-refusal regex %q match(%q) = %v, want %v", page, persistentPattern, code, got, want)
			}
		}
	}
}

type haproxyExpectRule struct {
	negated  bool
	match    string
	pattern  string
	nameMeth string
	hdrName  string
	valMeth  string
	valPat   string
}

func parseHAProxyExpectRule(line string) (haproxyExpectRule, bool, error) {
	validMatchKeywords := []string{"status", "rstatus", "string", "rstring", "string-lf", "hdr", "fhdr"}
	validHdrMethods := []string{"str", "beg", "end", "sub", "reg"}

	fields := strings.Fields(line)
	if len(fields) < 2 || fields[0] != "http-check" || fields[1] != "expect" {
		return haproxyExpectRule{}, false, nil
	}
	args := fields[2:]
	for len(args) > 0 {
		switch args[0] {
		case "min-recv":
			if len(args) < 2 {
				return haproxyExpectRule{}, true, fmt.Errorf("missing min-recv argument in %q", strings.TrimSpace(line))
			}
			if _, err := strconv.Atoi(args[1]); err != nil {
				return haproxyExpectRule{}, true, fmt.Errorf("invalid min-recv value %q in %q", args[1], strings.TrimSpace(line))
			}
			args = args[2:]
		case "comment":
			if len(args) < 2 {
				return haproxyExpectRule{}, true, fmt.Errorf("missing comment argument in %q", strings.TrimSpace(line))
			}
			args = args[2:]
		default:
			goto matchKeyword
		}
	}

matchKeyword:
	var rule haproxyExpectRule
	if len(args) > 0 && args[0] == "!" {
		rule.negated = true
		args = args[1:]
	}
	if len(args) == 0 || !slices.Contains(validMatchKeywords, args[0]) {
		return haproxyExpectRule{}, true, fmt.Errorf("invalid http-check expect match keyword in %q", strings.TrimSpace(line))
	}
	rule.match = args[0]
	switch rule.match {
	case "hdr", "fhdr":
		nameMeth, hdrName, valMeth, valPat, err := parseHAProxyExpectHdr(line, args[1:], validHdrMethods)
		if err != nil {
			return haproxyExpectRule{}, true, err
		}
		rule.nameMeth = nameMeth
		rule.hdrName = hdrName
		rule.valMeth = valMeth
		rule.valPat = valPat
	default:
		if len(args) < 2 {
			return haproxyExpectRule{}, true, fmt.Errorf("missing http-check expect pattern in %q", strings.TrimSpace(line))
		}
		rule.pattern = args[1]
	}
	return rule, true, nil
}

func dedentFencedBlock(t *testing.T, page, block string) string {
	t.Helper()
	lines := strings.Split(block, "\n")
	var indent string
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		indent = line[:len(line)-len(strings.TrimLeft(line, " \t"))]
		break
	}
	out := make([]string, len(lines))
	for i, line := range lines {
		if strings.TrimSpace(line) == "" {
			out[i] = ""
			continue
		}
		if !strings.HasPrefix(line, indent) {
			t.Fatalf("%s: haproxy block line %d %q lacks common indent %q", page, i+1, line, indent)
		}
		out[i] = strings.TrimPrefix(line, indent)
	}
	return strings.Join(out, "\n")
}

func extractFencedCodeBlocks(doc, lang string) []string {
	var blocks []string
	var cur []string
	inBlock := false
	for _, line := range strings.Split(doc, "\n") {
		trimmed := strings.TrimSpace(line)
		if !inBlock {
			if strings.HasPrefix(trimmed, "```"+lang) && (len(trimmed) == len("```"+lang) || trimmed[len("```"+lang)] == ' ') {
				inBlock = true
				cur = nil
			}
			continue
		}
		if trimmed == "```" {
			blocks = append(blocks, strings.Join(cur, "\n"))
			inBlock = false
			continue
		}
		cur = append(cur, line)
	}
	return blocks
}

func parseHAProxyExpectHdr(line string, args, validMethods []string) (nameMeth, name, valMeth, valPat string, err error) {
	if len(args) < 2 || (args[0] != "name" && args[0] != "name-lf") {
		return "", "", "", "", fmt.Errorf("http-check expect hdr must start with name|name-lf in %q", strings.TrimSpace(line))
	}
	nameKw := args[0]
	nameMeth = "str"
	i := 1
	if i < len(args) && args[i] == "-m" {
		if i+1 >= len(args) || !slices.Contains(validMethods, args[i+1]) {
			return "", "", "", "", fmt.Errorf("invalid hdr name -m method in %q", strings.TrimSpace(line))
		}
		nameMeth = args[i+1]
		if nameKw == "name-lf" && nameMeth == "reg" {
			return "", "", "", "", fmt.Errorf("hdr name-lf does not support -m reg in %q", strings.TrimSpace(line))
		}
		i += 2
	}
	if i >= len(args) || strings.HasPrefix(args[i], "-") {
		return "", "", "", "", fmt.Errorf("unexpected option or missing header name %q in %q", strings.Join(args[i:], " "), strings.TrimSpace(line))
	}
	name = args[i]
	i++
	if i == len(args) {
		return nameMeth, name, "", "", nil
	}
	if args[i] != "value" && args[i] != "value-lf" {
		return "", "", "", "", fmt.Errorf("unexpected token %q after hdr name in %q", args[i], strings.TrimSpace(line))
	}
	valKw := args[i]
	i++
	valMeth = "str"
	if i < len(args) && args[i] == "-m" {
		if i+1 >= len(args) || !slices.Contains(validMethods, args[i+1]) {
			return "", "", "", "", fmt.Errorf("invalid hdr value -m method in %q", strings.TrimSpace(line))
		}
		valMeth = args[i+1]
		if valKw == "value-lf" && valMeth == "reg" {
			return "", "", "", "", fmt.Errorf("hdr value-lf does not support -m reg in %q", strings.TrimSpace(line))
		}
		i += 2
	}
	if i != len(args)-1 || strings.HasPrefix(args[i], "-") {
		return "", "", "", "", fmt.Errorf("invalid hdr value pattern in %q", strings.TrimSpace(line))
	}
	return nameMeth, name, valMeth, args[i], nil
}
