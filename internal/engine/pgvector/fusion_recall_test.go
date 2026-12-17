//go:build pgvector_integration

package pgvector

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"ragflow/internal/engine/types"
	"ragflow/internal/server/config"
)

// TestFusionRecallsKeywordOutsideVectorTop30 is DoD 3 on real PostgreSQL.
// Retrieval defaults: dense.TopN 1024, fusion.TopN 1024, limit 30, weights
// "0.001,1". Forty chunks are closer to the query vector than the keyword
// chunk and carry none of the query terms; the keyword chunk is therefore
// outside the vector top-30. After the BUG-247 fix it is still in the 30
// because lexical matches sort first. At a4d9b430 the text leg is dropped
// and this test fails.
func TestFusionRecallsKeywordOutsideVectorTop30(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("RAGFLOW_TEST_PGVECTOR_DSN"))
	if dsn == "" {
		t.Skip("RAGFLOW_TEST_PGVECTOR_DSN is not set")
	}
	t.Setenv("PGVECTOR_DSN", dsn)
	engine, err := NewEngine(config.PGVectorConfig{SSLMode: "disable"})
	if err != nil {
		t.Fatal(err)
	}
	defer engine.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()

	table := "pgv_bug247_" + fmt.Sprintf("%d", time.Now().UnixNano())
	defer engine.DropChunkStore(ctx, table, "")
	if err := engine.CreateChunkStore(ctx, table, "kb1", 3, "naive"); err != nil {
		t.Fatal(err)
	}

	const keyword = "quizzleword"
	const neighbors = 40
	const fillers = 20000
	batch := make([]map[string]interface{}, 0, 2000)
	flush := func() {
		t.Helper()
		if len(batch) == 0 {
			return
		}
		if _, err := engine.InsertChunks(ctx, batch, table, "kb1"); err != nil {
			t.Fatal(err)
		}
		batch = batch[:0]
	}
	for i := 0; i < neighbors; i++ {
		batch = append(batch, map[string]interface{}{
			"id":           fmt.Sprintf("n%02d", i),
			"kb_id":        "kb1",
			"doc_id":       "doc-n",
			"content_ltks": fmt.Sprintf("other subject %d", i),
			"q_3_vec":      []float64{1, float64(i) * 0.0001, 0},
			"pagerank_fea": 0.0,
		})
	}
	for i := 0; i < fillers; i++ {
		batch = append(batch, map[string]interface{}{
			"id":           fmt.Sprintf("f%05d", i),
			"kb_id":        "kb1",
			"doc_id":       "doc-f",
			"content_ltks": fmt.Sprintf("filler subject %d", i),
			"q_3_vec":      []float64{0.9, 0, float64(i) * 0.0001},
			"pagerank_fea": 0.0,
		})
		if len(batch) >= 2000 {
			flush()
		}
	}
	batch = append(batch, map[string]interface{}{
		"id":           "keyword",
		"kb_id":        "kb1",
		"doc_id":       "doc-k",
		"content_ltks": keyword + " appears once",
		"q_3_vec":      []float64{0, 1, 0},
		"pagerank_fea": 0.0,
	})
	flush()
	if _, err := engine.db.ExecContext(ctx, fmt.Sprintf("ANALYZE %s", quoteIdent(table))); err != nil {
		t.Fatal(err)
	}

	query := []float64{1, 0, 0}
	req := &types.SearchRequest{
		IndexNames:   []string{table},
		KbIDs:        []string{"kb1"},
		SelectFields: []string{"id", "content_ltks"},
		Limit:        30,
		MatchExprs: []interface{}{
			&types.MatchTextExpr{Fields: []string{"content_ltks"}, MatchingText: keyword, TopN: 100},
			&types.MatchDenseExpr{
				VectorColumnName:  "q_3_vec",
				EmbeddingData:     query,
				EmbeddingDataType: "float",
				TopN:              1024,
				ExtraOptions:      map[string]interface{}{"similarity": 0.0},
			},
			&types.FusionExpr{Method: "weighted_sum", TopN: 1024,
				FusionParams: map[string]interface{}{"weights": "0.001,1"}},
		},
	}
	result, err := engine.Search(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Chunks) != 30 {
		t.Fatalf("want 30 hits, got %d: %#v", len(result.Chunks), idsOf(result.Chunks))
	}
	if !containsID(result.Chunks, "keyword") {
		t.Fatalf("keyword chunk missing from the 30: %v", idsOf(result.Chunks))
	}

	// Tie case: two lexical hits, equal fused score, id ASC.
	if _, err := engine.InsertChunks(ctx, []map[string]interface{}{
		{"id": "tie-b", "kb_id": "kb1", "doc_id": "doc-t", "content_ltks": keyword + " twin b", "q_3_vec": []float64{0, 0, 1}, "pagerank_fea": 0.0},
		{"id": "tie-a", "kb_id": "kb1", "doc_id": "doc-t", "content_ltks": keyword + " twin a", "q_3_vec": []float64{0, 0, 1}, "pagerank_fea": 0.0},
	}, table, "kb1"); err != nil {
		t.Fatal(err)
	}
	tied, err := engine.Search(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	lexicalIDs := make([]string, 0, 3)
	for _, chunk := range tied.Chunks {
		id := stringValue(chunk["id"])
		if id == "keyword" || strings.HasPrefix(id, "tie-") {
			lexicalIDs = append(lexicalIDs, id)
		}
	}
	if len(lexicalIDs) < 3 {
		t.Fatalf("expected three lexical hits first, got %v in %v", lexicalIDs, idsOf(tied.Chunks))
	}
	if lexicalIDs[0] != "keyword" || lexicalIDs[1] != "tie-a" || lexicalIDs[2] != "tie-b" {
		t.Fatalf("tie order = %v, want keyword, tie-a, tie-b", lexicalIDs)
	}

	explainFusionHNSW(t, ctx, engine, table, keyword, query)
}

func explainFusionHNSW(t *testing.T, ctx context.Context, engine *Engine, table, keyword string, query []float64) {
	t.Helper()
	columns, err := engine.listTableColumns(ctx, table)
	if err != nil {
		t.Fatal(err)
	}
	plan := searchPlan{
		text: &types.MatchTextExpr{Fields: []string{"content_ltks"}, MatchingText: keyword, TopN: 100},
		dense: &types.MatchDenseExpr{
			VectorColumnName:  "q_3_vec",
			EmbeddingData:     query,
			EmbeddingDataType: "float",
			TopN:              1024,
			ExtraOptions:      map[string]interface{}{"similarity": 0.0},
		},
		fusion: &types.FusionExpr{Method: "weighted_sum", TopN: 1024,
			FusionParams: map[string]interface{}{"weights": "0.001,1"}},
	}
	filterSQL, filterArgs, err := buildFilter(map[string]interface{}{"kb_id": []string{"kb1"}}, "chunk", columns)
	if err != nil {
		t.Fatal(err)
	}
	vector, err := encodeVector(query)
	if err != nil {
		t.Fatal(err)
	}
	args := &sqlArgs{}
	output := []string{"id", "pagerank_fea"}
	fulltextSQL, err := engine.fullTextCTE(ctx, table, "chunk", output, filterSQL, filterArgs, plan.text, fullTextLimit(plan, 30), args)
	if err != nil {
		t.Fatal(err)
	}
	vectorSQL, err := engine.vectorCTE(table, output, filterSQL, filterArgs, plan.dense, 1024, 0, vector, args)
	if err != nil {
		t.Fatal(err)
	}
	querySQL := engine.buildFusionSQL(table, "chunk", output, fulltextSQL, vectorSQL, vector, plan, 0, 30, args)
	idxRows, err := engine.queryRows(ctx, `SELECT indexname, indexdef FROM pg_indexes WHERE tablename = $1 ORDER BY 1`, table)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("indexes on %s: %#v", table, idxRows)
	rows, err := engine.queryRowsKNN(ctx, "EXPLAIN (ANALYZE, BUFFERS) "+querySQL, args.values...)
	if err != nil {
		t.Fatal(err)
	}
	var planText strings.Builder
	sawIndex := false
	sawHNSW := false
	for _, row := range rows {
		line := stringValue(row["QUERY PLAN"])
		planText.WriteString(line)
		planText.WriteByte('\n')
		if strings.Contains(line, "Index Scan") {
			sawIndex = true
		}
		// Postgres prints the index name, not "USING hnsw". The engine names
		// the graph index <table>_q_N_vec_graph (schema.go ensureVectorColumnAndIndex).
		lower := strings.ToLower(line)
		if strings.Contains(lower, "hnsw") || (strings.Contains(line, "Index Scan") && strings.Contains(line, "_vec_graph")) {
			sawHNSW = true
		}
	}
	full := planText.String()
	t.Logf("fusion EXPLAIN:\n%s", full)
	if !sawIndex {
		t.Fatalf("EXPLAIN (ANALYZE) of the fused statement has no Index Scan (HNSW must stay eligible):\n%s", full)
	}
	if !sawHNSW {
		t.Fatalf("EXPLAIN (ANALYZE) of the fused statement has no hnsw index:\n%s", full)
	}
	if errs := fusionExplainViolations(full, table); len(errs) > 0 {
		t.Fatalf("fusion plan guard:\n%s\n%s", strings.Join(errs, "\n"), full)
	}
}

func idsOf(chunks []map[string]interface{}) []string {
	ids := make([]string, 0, len(chunks))
	for _, chunk := range chunks {
		ids = append(ids, stringValue(chunk["id"]))
	}
	return ids
}

func containsID(chunks []map[string]interface{}, id string) bool {
	for _, chunk := range chunks {
		if stringValue(chunk["id"]) == id {
			return true
		}
	}
	return false
}

type explainNode struct {
	typ, index, relation string
	rows, loops          float64
	hasActual            bool
	indent               int
	children             []*explainNode
}

var (
	explainNodeLine = regexp.MustCompile(`^(\s*)(?:->\s+)?(.+?)\s+\(cost=`)
	explainSubPlan  = regexp.MustCompile(`^(\s*)((?:Sub|Init)Plan)\s+\d+`)
	explainActual   = regexp.MustCompile(`\(actual time=[^)]*rows=([0-9.]+) loops=([0-9.]+)\)`)
	explainUsing    = regexp.MustCompile(`(?i)\busing\s+(\S+)`)
	explainOn       = regexp.MustCompile(`(?i)\bon\s+(\S+)`)
)

func parseExplainPlan(text string) []*explainNode {
	var roots []*explainNode
	var stack []*explainNode
	for _, line := range strings.Split(text, "\n") {
		var node *explainNode
		if match := explainSubPlan.FindStringSubmatch(line); match != nil {
			node = &explainNode{typ: strings.TrimSpace(match[2]), indent: len(match[1])}
		} else if match := explainNodeLine.FindStringSubmatch(line); match != nil {
			typ := strings.TrimSpace(match[2])
			node = &explainNode{typ: typ, indent: len(match[1])}
			if m := explainUsing.FindStringSubmatch(typ); m != nil {
				node.index = strings.Trim(m[1], `"`)
			}
			if m := explainOn.FindStringSubmatch(typ); m != nil {
				node.relation = strings.Trim(m[1], `"`)
			}
			if m := explainActual.FindStringSubmatch(line); m != nil {
				node.rows, _ = strconv.ParseFloat(m[1], 64)
				node.loops, _ = strconv.ParseFloat(m[2], 64)
				node.hasActual = true
			}
		} else {
			continue
		}
		for len(stack) > 0 && stack[len(stack)-1].indent >= node.indent {
			stack = stack[:len(stack)-1]
		}
		if len(stack) == 0 {
			roots = append(roots, node)
		} else {
			parent := stack[len(stack)-1]
			parent.children = append(parent.children, node)
		}
		stack = append(stack, node)
	}
	return roots
}

func walkExplain(nodes []*explainNode, fn func(*explainNode)) {
	for _, node := range nodes {
		fn(node)
		walkExplain(node.children, fn)
	}
}

func joinInputs(node *explainNode) (outer, inner *explainNode) {
	var inputs []*explainNode
	for _, child := range node.children {
		if strings.HasPrefix(child.typ, "SubPlan") || strings.HasPrefix(child.typ, "InitPlan") {
			continue
		}
		inputs = append(inputs, child)
	}
	if len(inputs) > 0 {
		outer = inputs[0]
	}
	if len(inputs) > 1 {
		inner = inputs[1]
	}
	return
}

func scansChunkTable(node *explainNode, table string) bool {
	if node == nil {
		return false
	}
	if node.relation == table && isTableScan(node.typ) {
		return true
	}
	for _, child := range node.children {
		if scansChunkTable(child, table) {
			return true
		}
	}
	return false
}

func isTableScan(typ string) bool {
	return strings.Contains(typ, "Seq Scan") ||
		strings.Contains(typ, "Index Scan") ||
		strings.Contains(typ, "Index Only Scan") ||
		strings.Contains(typ, "Bitmap Heap Scan")
}

func isMergeJoin(typ string) bool {
	return strings.Contains(typ, "Merge") && strings.Contains(typ, "Join")
}

func isHashJoin(typ string) bool {
	return strings.Contains(typ, "Hash") && strings.Contains(typ, "Join")
}

func isNestedLoopJoin(typ string) bool {
	return strings.Contains(typ, "Nested Loop")
}

func isPkeyIndex(node *explainNode, table string) bool {
	if node.relation != table {
		return false
	}
	if !strings.Contains(node.typ, "Index Scan") {
		return false
	}
	return strings.HasSuffix(node.index, "_pkey")
}

// fusionExplainViolations inspects EXPLAIN (ANALYZE) nodes:
// a Merge Join / Merge Left Join is always a fail; a Hash or Nested Loop
// join whose inner side scans the chunk table is a fail; every pkey Index
// Scan on the chunk table must report actual rows <= 1 per loop; a Seq Scan
// on the chunk table is a fail.
func fusionExplainViolations(planText, table string) []string {
	roots := parseExplainPlan(planText)
	var errs []string
	sawPkey := false
	walkExplain(roots, func(node *explainNode) {
		if isMergeJoin(node.typ) {
			errs = append(errs, fmt.Sprintf("merge join node %q", node.typ))
		}
		if isHashJoin(node.typ) || isNestedLoopJoin(node.typ) {
			_, inner := joinInputs(node)
			if scansChunkTable(inner, table) {
				errs = append(errs, fmt.Sprintf("%q inner side scans %s", node.typ, table))
			}
		}
		if strings.Contains(node.typ, "Seq Scan") && node.relation == table {
			errs = append(errs, fmt.Sprintf("seq scan on %s", table))
		}
		if isPkeyIndex(node, table) {
			sawPkey = true
			if node.hasActual && node.rows > 1.01 {
				errs = append(errs, fmt.Sprintf("pkey Index Scan actual rows=%v want <= 1 per loop", node.rows))
			}
		}
	})
	if !sawPkey {
		errs = append(errs, "missing Index Scan on "+table+" pkey")
	}
	return errs
}

func TestFusionExplainGuardCatchesMergeLeftJoin(t *testing.T) {
	const table = "pgv_bug247_x"
	plan := `
Merge Left Join  (cost=100.00..200.00 rows=20000 width=100) (actual time=1.000..50.000 rows=1027.00 loops=1)
  Merge Cond: ((COALESCE(a.id, knn.id))::text = (t.id)::text)
  ->  Hash Full Join  (cost=10.00..20.00 rows=1027 width=50) (actual time=0.100..1.000 rows=1027.00 loops=1)
        ->  CTE Scan on filter_vector knn  (cost=0.00..1.00 rows=1024 width=22) (actual time=0.010..0.500 rows=1024.00 loops=1)
        ->  CTE Scan on filter_fulltext a  (cost=0.00..0.04 rows=3 width=22) (actual time=0.001..0.002 rows=3.00 loops=1)
  ->  Index Scan using pgv_bug247_x_pkey on pgv_bug247_x t  (cost=0.29..8.31 rows=20043 width=40) (actual time=0.010..40.000 rows=20043.00 loops=1)
`
	errs := fusionExplainViolations(plan, table)
	if len(errs) == 0 {
		t.Fatal("guard must FAIL a Merge Left Join of the chunk pkey")
	}
	joined := strings.Join(errs, "\n")
	if !strings.Contains(joined, "merge join") {
		t.Fatalf("want merge join failure, got %v", errs)
	}
	if !strings.Contains(joined, "pkey Index Scan actual rows") {
		t.Fatalf("want pkey rows failure, got %v", errs)
	}
}
