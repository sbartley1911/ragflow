package pgvector

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// explainPlanNode is one node of EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON).
// Plans holds every child, including InitPlan, SubPlan and CTE subtrees.
type explainPlanNode struct {
	NodeType           string            `json:"Node Type"`
	RelationName       string            `json:"Relation Name"`
	IndexName          string            `json:"Index Name"`
	IndexCond          string            `json:"Index Cond"`
	Filter             string            `json:"Filter"`
	ParentRelationship string            `json:"Parent Relationship"`
	SubplanName        string            `json:"Subplan Name"`
	ActualRows         float64           `json:"Actual Rows"`
	ActualLoops        float64           `json:"Actual Loops"`
	Plans              []explainPlanNode `json:"Plans"`
}

// chunkIndexCatalog is the chunk table's indexes from pg_index / pg_am.
// Pkey is indisprimary. Legs are indexes whose access method is hnsw or the
// BM25 method used by the fixture's content_ltks index.
type chunkIndexCatalog struct {
	Table      string            `json:"table"`
	Pkey       string            `json:"pkey"`
	PkeyColumn string            `json:"pkey_column,omitempty"`
	Legs       map[string]string `json:"legs"`
}

func (c chunkIndexCatalog) pkeyColumn() string {
	if c.PkeyColumn != "" {
		return c.PkeyColumn
	}
	return "id"
}

func (c chunkIndexCatalog) isLeg(name string) bool {
	_, ok := c.Legs[name]
	return ok
}

func (c chunkIndexCatalog) isHNSW(name string) bool {
	return c.Legs[name] == "hnsw"
}

func parseExplainJSON(raw []byte) (*explainPlanNode, error) {
	var wrapped []struct {
		Plan explainPlanNode `json:"Plan"`
	}
	if err := json.Unmarshal(raw, &wrapped); err != nil {
		return nil, fmt.Errorf("EXPLAIN JSON: %w", err)
	}
	if len(wrapped) == 0 {
		return nil, fmt.Errorf("EXPLAIN JSON: empty plan array")
	}
	return &wrapped[0].Plan, nil
}

func walkExplainJSON(n *explainPlanNode, fn func(*explainPlanNode)) {
	if n == nil {
		return
	}
	fn(n)
	for i := range n.Plans {
		walkExplainJSON(&n.Plans[i], fn)
	}
}

var heapScanTypes = map[string]struct{}{
	"Seq Scan":         {},
	"Bitmap Heap Scan": {},
	"Tid Scan":         {},
	"Tid Range Scan":   {},
}

var indexScanTypes = map[string]struct{}{
	"Index Scan":      {},
	"Index Only Scan": {},
}

// fusionExplainViolations walks every JSON plan node. Any one of a–f fails:
//
//	(a) Node Type Merge Join, whatever the Join Type
//	(b) Seq Scan / Bitmap Heap Scan / Tid Scan / Tid Range Scan on the chunk table
//	(c) Index Scan / Index Only Scan on the chunk pkey with Actual Rows > 1
//	(d) Index Scan / Index Only Scan on the chunk table using neither pkey nor a leg
//	(e) pkey Index Scan / Index Only Scan whose Index Cond is not (<pk> = a.<pk>)
//	(f) pkey Index Scan / Index Only Scan that does not sit under a SubPlan
func fusionExplainViolations(root *explainPlanNode, cat chunkIndexCatalog) []string {
	var errs []string
	pk := cat.pkeyColumn()
	var walk func(n *explainPlanNode, underSubPlan bool)
	walk = func(n *explainPlanNode, underSubPlan bool) {
		if n == nil {
			return
		}
		here := underSubPlan || n.ParentRelationship == "SubPlan"
		if n.NodeType == "Merge Join" {
			errs = append(errs, fmt.Sprintf("(a) Merge Join node (Parent Relationship %q Subplan Name %q)", n.ParentRelationship, n.SubplanName))
		}
		if n.RelationName == cat.Table {
			if _, ok := heapScanTypes[n.NodeType]; ok {
				errs = append(errs, fmt.Sprintf("(b) %s on %s", n.NodeType, cat.Table))
			} else if _, ok := indexScanTypes[n.NodeType]; ok {
				if n.IndexName == cat.Pkey {
					if n.ActualRows > 1 {
						errs = append(errs, fmt.Sprintf("(c) pkey %s on %s using %s actual rows=%v", n.NodeType, cat.Table, n.IndexName, n.ActualRows))
					}
					if !pkeyPointLookupCond(n.IndexCond, pk) {
						errs = append(errs, fmt.Sprintf("(e) pkey %s on %s using %s Index Cond %q is not (%s = a.%s)", n.NodeType, cat.Table, n.IndexName, n.IndexCond, pk, pk))
					}
					if !here {
						errs = append(errs, fmt.Sprintf("(f) pkey %s on %s using %s is not under a SubPlan (Parent Relationship %q Subplan Name %q)", n.NodeType, cat.Table, n.IndexName, n.ParentRelationship, n.SubplanName))
					}
				} else if !cat.isLeg(n.IndexName) {
					errs = append(errs, fmt.Sprintf("(d) %s on %s using %s (not pkey or leg)", n.NodeType, cat.Table, n.IndexName))
				}
			}
		}
		for i := range n.Plans {
			walk(&n.Plans[i], here)
		}
	}
	walk(root, false)
	return errs
}

// pkeyPointLookupCond reports whether Index Cond is exactly pk = a.pk after
// stripping balanced outer parentheses. LHS is the pk column, optionally
// quoted and optionally qualified by the inner alias t. The operator is
// "=". RHS is a.<pk>, optionally quoted. Each operand, after removing
// balanced wrapping parentheses, is either that bare column reference or
// exactly one cast of it to a value-preserving type (text, varchar, or
// "character varying", compared case-insensitively). Those are the
// value-preserving casts for the varchar(256)/varchar(128) id columns
// (schema.go:69, 116, 137, 146). Chained casts, any other target type
// (integer, bigint, bpchar, character, name, numeric, uuid, …), a cast of
// anything but the bare column, functions, operators, and concatenation
// fail.
func pkeyPointLookupCond(indexCond, pk string) bool {
	if indexCond == "" || pk == "" {
		return false
	}
	lhs, rhs, ok := splitTopLevelEquals(stripBalancedOuterParens(indexCond))
	if !ok {
		return false
	}
	return pkeyOperandBareOrOneAllowlistedCast(lhs, pk, identIsInnerPK) &&
		pkeyOperandBareOrOneAllowlistedCast(rhs, pk, identIsOuterPK)
}

func stripBalancedOuterParens(s string) string {
	s = strings.TrimSpace(s)
	for {
		if len(s) < 2 || s[0] != '(' || s[len(s)-1] != ')' || !parensWrapWhole(s) {
			return s
		}
		s = strings.TrimSpace(s[1 : len(s)-1])
	}
}

func parensWrapWhole(s string) bool {
	depth := 0
	inQuote := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inQuote {
			if c == '"' {
				if i+1 < len(s) && s[i+1] == '"' {
					i++
					continue
				}
				inQuote = false
			}
			continue
		}
		switch c {
		case '"':
			inQuote = true
		case '(':
			depth++
		case ')':
			depth--
			if depth < 0 {
				return false
			}
			if depth == 0 && i != len(s)-1 {
				return false
			}
		}
	}
	return depth == 0
}

func splitTopLevelEquals(s string) (lhs, rhs string, ok bool) {
	s = strings.TrimSpace(s)
	eq := -1
	depth := 0
	inQuote := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inQuote {
			if c == '"' {
				if i+1 < len(s) && s[i+1] == '"' {
					i++
					continue
				}
				inQuote = false
			}
			continue
		}
		switch c {
		case '"':
			inQuote = true
		case '(':
			depth++
		case ')':
			depth--
			if depth < 0 {
				return "", "", false
			}
		case '=':
			if depth != 0 {
				continue
			}
			if i > 0 && (s[i-1] == '<' || s[i-1] == '>' || s[i-1] == '!') {
				continue
			}
			if eq >= 0 {
				return "", "", false
			}
			eq = i
		}
	}
	if eq < 0 || depth != 0 {
		return "", "", false
	}
	lhs = strings.TrimSpace(s[:eq])
	rhs = strings.TrimSpace(s[eq+1:])
	if lhs == "" || rhs == "" {
		return "", "", false
	}
	return lhs, rhs, true
}

// stripOperand peels wrapping parentheses from a single operand. It does
// not remove any trailing ::type: chained or value-changing casts must
// remain visible to pkeyOperandBareOrOneAllowlistedCast.
func stripOperand(s string) string {
	return stripBalancedOuterParens(s)
}

// pkeyOperandBareOrOneAllowlistedCast reports whether expr, after removing
// balanced wrapping parentheses, is the bare pk column (via identOK) or
// exactly one allowlisted ::type cast of that bare column.
func pkeyOperandBareOrOneAllowlistedCast(expr, pk string, identOK func(string, string) bool) bool {
	s := stripOperand(expr)
	if identOK(s, pk) {
		return true
	}
	inner, typ, ok := splitOneTopLevelCast(s)
	if !ok || !allowlistedCastType(typ) {
		return false
	}
	return identOK(stripOperand(inner), pk)
}

// splitOneTopLevelCast splits expr::type at the last :: that sits outside
// parentheses and quotes. The type is the remainder of the operand.
func splitOneTopLevelCast(s string) (expr, typ string, ok bool) {
	s = strings.TrimSpace(s)
	cast := -1
	depth := 0
	inQuote := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inQuote {
			if c == '"' {
				if i+1 < len(s) && s[i+1] == '"' {
					i++
					continue
				}
				inQuote = false
			}
			continue
		}
		switch c {
		case '"':
			inQuote = true
		case '(':
			depth++
		case ')':
			depth--
			if depth < 0 {
				return "", "", false
			}
		case ':':
			if depth == 0 && i+1 < len(s) && s[i+1] == ':' {
				cast = i
				i++
			}
		}
	}
	if cast <= 0 || depth != 0 || inQuote {
		return "", "", false
	}
	expr = strings.TrimSpace(s[:cast])
	typ = strings.TrimSpace(s[cast+2:])
	if expr == "" || typ == "" {
		return "", "", false
	}
	return expr, typ, true
}

func allowlistedCastType(typ string) bool {
	typ = strings.TrimSpace(typ)
	if typ == "" {
		return false
	}
	var name string
	if typ[0] == '"' {
		inner, ok := unquoteSQLIdent(typ)
		if !ok {
			return false
		}
		name = inner
	} else {
		parts := strings.Fields(typ)
		if len(parts) == 0 {
			return false
		}
		for _, p := range parts {
			if !identToken(p) {
				return false
			}
		}
		name = strings.Join(parts, " ")
	}
	switch strings.ToLower(name) {
	case "text", "varchar", "character varying":
		return true
	default:
		return false
	}
}

func identToken(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c == '_' {
			continue
		}
		if i > 0 && c >= '0' && c <= '9' {
			continue
		}
		return false
	}
	return true
}

func identIsInnerPK(expr, pk string) bool {
	qual, name, ok := splitQualifiedIdent(expr)
	if !ok || !sqlIdentEqual(name, pk) {
		return false
	}
	// Unqualified, or qualified by the inner subquery alias t.
	return qual == "" || sqlIdentEqual(qual, "t")
}

func identIsOuterPK(expr, pk string) bool {
	qual, name, ok := splitQualifiedIdent(expr)
	if !ok || !sqlIdentEqual(name, pk) {
		return false
	}
	return sqlIdentEqual(qual, "a")
}

func splitQualifiedIdent(s string) (qual, name string, ok bool) {
	s = strings.TrimSpace(s)
	parts, ok := splitTopLevelDot(s)
	if !ok {
		return "", "", false
	}
	switch len(parts) {
	case 1:
		if !sqlIdent(parts[0]) {
			return "", "", false
		}
		return "", parts[0], true
	case 2:
		if !sqlIdent(parts[0]) || !sqlIdent(parts[1]) {
			return "", "", false
		}
		return parts[0], parts[1], true
	default:
		return "", "", false
	}
}

func splitTopLevelDot(s string) ([]string, bool) {
	var parts []string
	start := 0
	inQuote := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inQuote {
			if c == '"' {
				if i+1 < len(s) && s[i+1] == '"' {
					i++
					continue
				}
				inQuote = false
			}
			continue
		}
		switch c {
		case '"':
			inQuote = true
		case '.':
			parts = append(parts, strings.TrimSpace(s[start:i]))
			start = i + 1
		case '(', ')', ' ', '\t', '|', '+', '-', '*', '/', '<', '>', '=', '!':
			return nil, false
		}
	}
	if inQuote {
		return nil, false
	}
	parts = append(parts, strings.TrimSpace(s[start:]))
	return parts, true
}

func sqlIdent(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" {
		return false
	}
	if s[0] == '"' {
		if len(s) < 2 || s[len(s)-1] != '"' {
			return false
		}
		inner := s[1 : len(s)-1]
		if inner == "" {
			return false
		}
		for i := 0; i < len(inner); i++ {
			if inner[i] == '"' {
				if i+1 >= len(inner) || inner[i+1] != '"' {
					return false
				}
				i++
			}
		}
		return true
	}
	return identToken(s)
}

func sqlIdentEqual(expr, want string) bool {
	got, ok := unquoteSQLIdent(expr)
	if !ok {
		return false
	}
	wantVal, ok := unquoteSQLIdent(want)
	if !ok {
		return false
	}
	if expr[0] != '"' {
		got = strings.ToLower(got)
	}
	if want[0] != '"' {
		wantVal = strings.ToLower(wantVal)
	}
	return got == wantVal
}

func unquoteSQLIdent(s string) (string, bool) {
	s = strings.TrimSpace(s)
	if !sqlIdent(s) {
		return "", false
	}
	if s[0] != '"' {
		return s, true
	}
	inner := s[1 : len(s)-1]
	return strings.ReplaceAll(inner, `""`, `"`), true
}

func testdataFile(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func loadPlanFixture(t *testing.T, name string) *explainPlanNode {
	t.Helper()
	root, err := parseExplainJSON(testdataFile(t, name))
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func loadCatalogFixture(t *testing.T, name string) chunkIndexCatalog {
	t.Helper()
	var cat chunkIndexCatalog
	if err := json.Unmarshal(testdataFile(t, name), &cat); err != nil {
		t.Fatal(err)
	}
	if cat.Legs == nil {
		cat.Legs = map[string]string{}
	}
	return cat
}

func syntheticCatalog(t *testing.T) chunkIndexCatalog {
	t.Helper()
	return loadCatalogFixture(t, "synthetic.catalog.json")
}

func TestExplainGuardA6002a640Fails(t *testing.T) {
	root := loadPlanFixture(t, "a6002a640.explain.json")
	cat := loadCatalogFixture(t, "a6002a640.catalog.json")
	errs := fusionExplainViolations(root, cat)
	if len(errs) == 0 {
		t.Fatal("guard must FAIL the pre-F-2 a6002a640 JSON plan")
	}
	joined := strings.Join(errs, "\n")
	t.Logf("a6002a640 violations:\n%s", joined)
	if !strings.Contains(joined, "(c)") {
		t.Fatalf("want violation (c) pkey rows, got %v", errs)
	}
	if !strings.Contains(joined, "actual rows=") {
		t.Fatalf("want pkey actual rows in (c), got %v", errs)
	}
}

func TestExplainGuardHeadPasses(t *testing.T) {
	root := loadPlanFixture(t, "head.explain.json")
	cat := loadCatalogFixture(t, "head.catalog.json")
	if errs := fusionExplainViolations(root, cat); len(errs) > 0 {
		t.Fatalf("current head plan must PASS, got %v", errs)
	}
	wantCond := strings.TrimSpace(string(testdataFile(t, "head.pkey-index-cond.txt")))
	if wantCond == "" {
		t.Fatal("testdata/head.pkey-index-cond.txt is empty")
	}
	pk := cat.pkeyColumn()
	saw := 0
	walkExplainJSON(root, func(n *explainPlanNode) {
		if n.RelationName != cat.Table {
			return
		}
		if _, ok := indexScanTypes[n.NodeType]; !ok || n.IndexName != cat.Pkey {
			return
		}
		saw++
		if n.IndexCond != wantCond {
			t.Errorf("pkey Index Cond = %q, want recorded %q", n.IndexCond, wantCond)
		}
		if !pkeyPointLookupCond(n.IndexCond, pk) {
			t.Errorf("pkey Index Cond %q is not (%s = a.%s)", n.IndexCond, pk, pk)
		}
		if n.ParentRelationship != "SubPlan" {
			t.Errorf("pkey scan Parent Relationship = %q, want SubPlan", n.ParentRelationship)
		}
	})
	if saw == 0 {
		t.Fatal("head plan has no pkey Index Scan")
	}
}

func TestExplainGuardCTEInitPlanSeqScanFails(t *testing.T) {
	root := loadPlanFixture(t, "cte_initplan_seqscan.json")
	errs := fusionExplainViolations(root, syntheticCatalog(t))
	if len(errs) == 0 {
		t.Fatal("guard must FAIL a CTE InitPlan ahead of a Hash Join whose inner side Seq Scans the chunk table")
	}
	joined := strings.Join(errs, "\n")
	if !strings.Contains(joined, "(b)") || !strings.Contains(joined, "Seq Scan") {
		t.Fatalf("want violation (b) Seq Scan, got %v", errs)
	}
}

func TestExplainGuardCTEInitPlanPkeyFails(t *testing.T) {
	root := loadPlanFixture(t, "cte_initplan_pkey.json")
	errs := fusionExplainViolations(root, syntheticCatalog(t))
	if len(errs) == 0 {
		t.Fatal("guard must FAIL a CTE InitPlan ahead of a Hash Join whose inner Hash holds a chunk pkey Index Scan at Actual Rows 20043")
	}
	joined := strings.Join(errs, "\n")
	if !strings.Contains(joined, "(c)") {
		t.Fatalf("want violation (c), got %v", errs)
	}
	if !strings.Contains(joined, "actual rows=20043") {
		t.Fatalf("want pkey actual rows=20043, got %v", errs)
	}
}

func TestExplainGuardPkeyRowBoundaries(t *testing.T) {
	cat := syntheticCatalog(t)
	for _, tc := range []struct {
		file string
		fail bool
	}{
		{"pkey_rows_1_01.json", true},
		{"pkey_rows_1.json", false},
		{"pkey_rows_0.json", false},
	} {
		errs := fusionExplainViolations(loadPlanFixture(t, tc.file), cat)
		failed := len(errs) > 0
		if failed != tc.fail {
			t.Fatalf("%s: fail=%v want fail=%v errs=%v", tc.file, failed, tc.fail, errs)
		}
		if tc.fail && !strings.Contains(strings.Join(errs, "\n"), "(c)") {
			t.Fatalf("%s: want violation (c), got %v", tc.file, errs)
		}
	}
}

func TestExplainGuardHNSWLegPasses(t *testing.T) {
	errs := fusionExplainViolations(loadPlanFixture(t, "hnsw_leg_1024.json"), syntheticCatalog(t))
	if len(errs) > 0 {
		t.Fatalf("HNSW leg Index Scan Actual Rows 1024 must PASS, got %v", errs)
	}
}

func TestExplainGuardMergeLeftJoinFails(t *testing.T) {
	errs := fusionExplainViolations(loadPlanFixture(t, "merge_left_join.json"), syntheticCatalog(t))
	if len(errs) == 0 {
		t.Fatal("guard must FAIL a Merge Left Join anywhere")
	}
	if !strings.Contains(strings.Join(errs, "\n"), "(a)") {
		t.Fatalf("want violation (a) Merge Join, got %v", errs)
	}
}

func TestExplainGuardPkeyFilterOnlyFails(t *testing.T) {
	errs := fusionExplainViolations(loadPlanFixture(t, "pkey_filter_only.json"), syntheticCatalog(t))
	if len(errs) == 0 {
		t.Fatal("guard must FAIL a pkey scan with Actual Rows 1 but only a Filter")
	}
	joined := strings.Join(errs, "\n")
	if !strings.Contains(joined, "(e)") {
		t.Fatalf("want violation (e) Index Cond, got %v", errs)
	}
	if strings.Contains(joined, "(c)") {
		t.Fatalf("rows=1 must not trip (c), got %v", errs)
	}
}

func TestExplainGuardPkeyIndexCondConstantFails(t *testing.T) {
	errs := fusionExplainViolations(loadPlanFixture(t, "pkey_index_cond_constant.json"), syntheticCatalog(t))
	if len(errs) == 0 {
		t.Fatal("guard must FAIL a pkey Index Cond on a constant instead of a.<pk>")
	}
	joined := strings.Join(errs, "\n")
	if !strings.Contains(joined, "(e)") {
		t.Fatalf("want violation (e) Index Cond, got %v", errs)
	}
	if strings.Contains(joined, "(c)") {
		t.Fatalf("rows=1 must not trip (c), got %v", errs)
	}
}

func TestPkeyPointLookupCond(t *testing.T) {
	for _, tc := range []struct {
		cond string
		ok   bool
	}{
		{`((id)::text = (a.id)::text)`, true},
		{`(id = a.id)`, true},
		{`("id" = a."id")`, true},
		{`(t.id = a.id)`, true},
		{`((id)::character varying = (a.id)::character varying)`, true},
		{`(id)::text = a.id`, true},
		{`(t."id" = a."id")`, true},
		{`((id)::varchar = (a.id)::varchar)`, true},
		{`((id)::"character varying" = (a.id)::"character varying")`, true},
		{`(id = ((a.id)::integer)::text)`, false},
		{`((id)::integer = (a.id)::integer)`, false},
		{`(id = (a.id)::bpchar)`, false},
		{`(id = ((a.id)::text)::text)`, false},
		{`((lower(id))::text = (a.id)::text)`, false},
		{`((id)::text = 'keyword'::text)`, false},
		{`(id = 'x')`, false},
		{``, false},
		{`(kb_id = a.kb_id)`, false},
		{`(id = (a.id || 'x'::text))`, false},
		{`(lower(id) = a.id)`, false},
		{`(id = a.id2)`, false},
		{`(id = a.id) AND (true)`, false},
		{`((id)::text = (a.id)::text) AND (kb_id = 'x'::text)`, false},
	} {
		if got := pkeyPointLookupCond(tc.cond, "id"); got != tc.ok {
			t.Fatalf("pkeyPointLookupCond(%q) = %v, want %v", tc.cond, got, tc.ok)
		}
	}
}

func TestExplainGuardPkeyIndexCondModifiedFails(t *testing.T) {
	for _, file := range []string{
		"pkey_index_cond_concat.json",
		"pkey_index_cond_lower.json",
		"pkey_index_cond_id2.json",
		"pkey_index_cond_and.json",
		"pkey_index_cond_cast_chain.json",
	} {
		errs := fusionExplainViolations(loadPlanFixture(t, file), syntheticCatalog(t))
		if len(errs) == 0 {
			t.Fatalf("%s: guard must FAIL a modified pkey Index Cond", file)
		}
		joined := strings.Join(errs, "\n")
		if !strings.Contains(joined, "(e)") {
			t.Fatalf("%s: want violation (e) Index Cond, got %v", file, errs)
		}
		if strings.Contains(joined, "(c)") {
			t.Fatalf("%s: rows=1 must not trip (c), got %v", file, errs)
		}
	}
}
