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
	Table string            `json:"table"`
	Pkey  string            `json:"pkey"`
	Legs  map[string]string `json:"legs"`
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

// fusionExplainViolations walks every JSON plan node. Any one of a–d fails:
//
//	(a) Node Type Merge Join, whatever the Join Type
//	(b) Seq Scan / Bitmap Heap Scan / Tid Scan / Tid Range Scan on the chunk table
//	(c) Index Scan / Index Only Scan on the chunk pkey with Actual Rows > 1
//	(d) Index Scan / Index Only Scan on the chunk table using neither pkey nor a leg
func fusionExplainViolations(root *explainPlanNode, cat chunkIndexCatalog) []string {
	var errs []string
	walkExplainJSON(root, func(n *explainPlanNode) {
		if n.NodeType == "Merge Join" {
			errs = append(errs, fmt.Sprintf("(a) Merge Join node (Parent Relationship %q Subplan Name %q)", n.ParentRelationship, n.SubplanName))
		}
		if n.RelationName != cat.Table {
			return
		}
		if _, ok := heapScanTypes[n.NodeType]; ok {
			errs = append(errs, fmt.Sprintf("(b) %s on %s", n.NodeType, cat.Table))
			return
		}
		if _, ok := indexScanTypes[n.NodeType]; !ok {
			return
		}
		if n.IndexName == cat.Pkey {
			if n.ActualRows > 1 {
				errs = append(errs, fmt.Sprintf("(c) pkey %s on %s using %s actual rows=%v", n.NodeType, cat.Table, n.IndexName, n.ActualRows))
			}
			return
		}
		if !cat.isLeg(n.IndexName) {
			errs = append(errs, fmt.Sprintf("(d) %s on %s using %s (not pkey or leg)", n.NodeType, cat.Table, n.IndexName))
		}
	})
	return errs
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
