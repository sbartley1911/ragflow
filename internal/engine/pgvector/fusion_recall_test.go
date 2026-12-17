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
	sawPkeyLookup := false
	pkeyActual := regexp.MustCompile(`Index Scan using \S+_pkey[^\n]*\(actual time=[^)]*rows=([0-9.]+) loops=([0-9.]+)\)`)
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
	// After the tie insert the text CTE has three rows. The cosine fallback
	// is a correlated pkey lookup: at most one row per loop, loops <= 3.
	const textCTERows = 3
	for _, match := range pkeyActual.FindAllStringSubmatch(full, -1) {
		gotRows, _ := strconv.ParseFloat(match[1], 64)
		gotLoops, _ := strconv.ParseFloat(match[2], 64)
		if gotRows > 1.01 || gotLoops > float64(textCTERows)+0.01 {
			t.Fatalf("pkey lookup must be rows<=1 loops<=%d, got rows=%v loops=%v in\n%s", textCTERows, gotRows, gotLoops, full)
		}
		sawPkeyLookup = true
	}
	if !sawPkeyLookup {
		t.Fatalf("EXPLAIN missing correlated pkey Index Scan for text-CTE cosine fallback:\n%s", full)
	}
	if strings.Contains(full, "LEFT JOIN") && strings.Contains(full, "Merge Left Join") {
		t.Fatalf("cosine fallback must not Merge Left Join the chunk table:\n%s", full)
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
