//go:build pgvector_integration

package pgvector

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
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
	got := idsOf(tied.Chunks)
	if len(got) < 3 {
		t.Fatalf("expected three lexical hits first, got %v", got)
	}
	if got[0] != "keyword" || got[1] != "tie-a" || got[2] != "tie-b" {
		t.Fatalf("result prefix = %v, want keyword, tie-a, tie-b", got)
	}

	explainFusionHNSW(t, ctx, engine, table, keyword, query)
}

func TestFusionZeroVectorPlaceholderRanksFiniteFirst(t *testing.T) {
	engine, ctx, cleanup := replicaEngine(t)
	defer cleanup()

	table := "pgv_bug247_zvec_" + fmt.Sprintf("%d", time.Now().UnixNano())
	defer engine.DropChunkStore(ctx, table, "")
	if err := engine.CreateChunkStore(ctx, table, "kb1", 3, "naive"); err != nil {
		t.Fatal(err)
	}
	const keyword = "quizzleword"
	if _, err := engine.InsertChunks(ctx, []map[string]interface{}{
		{
			"id": "zero-lex", "kb_id": "kb1", "doc_id": "doc-z",
			"content_ltks": keyword + " once",
			"pagerank_fea": 0.0,
		},
		{
			"id": "finite-lex", "kb_id": "kb1", "doc_id": "doc-f",
			"content_ltks": keyword + " " + keyword + " " + keyword + " extra tokens for bm25",
			"q_3_vec":      []float64{1, 0, 0},
			"pagerank_fea": 0.0,
		},
	}, table, "kb1"); err != nil {
		t.Fatal(err)
	}
	if _, err := engine.db.ExecContext(ctx, fmt.Sprintf("ANALYZE %s", quoteIdent(table))); err != nil {
		t.Fatal(err)
	}

	result, err := engine.Search(ctx, fusionRequest(table, keyword, []float64{1, 0, 0}, "0.001,1", 0, 10))
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Chunks) < 2 {
		t.Fatalf("want both lexical rows, got %v", idsOf(result.Chunks))
	}
	if stringValue(result.Chunks[0]["id"]) != "finite-lex" {
		t.Fatalf("finite BM25 row must rank first, got %v scores=%v", idsOf(result.Chunks), scoresOf(result.Chunks))
	}
	for i, chunk := range result.Chunks {
		score, ok := numberToFloat(chunk["_score"])
		if !ok || math.IsNaN(score) || math.IsInf(score, 0) {
			t.Fatalf("row %d id=%s _score=%v is not finite", i, chunk["id"], chunk["_score"])
		}
	}
}

func TestFusionPagerankOrderAndAdjacentPages(t *testing.T) {
	engine, ctx, cleanup := replicaEngine(t)
	defer cleanup()

	table := "pgv_bug247_pr_" + fmt.Sprintf("%d", time.Now().UnixNano())
	defer engine.DropChunkStore(ctx, table, "")
	if err := engine.CreateChunkStore(ctx, table, "kb1", 3, "naive"); err != nil {
		t.Fatal(err)
	}
	const keyword = "quizzleword"
	if _, err := engine.InsertChunks(ctx, []map[string]interface{}{
		{
			"id": "lex-score", "kb_id": "kb1", "doc_id": "doc-s",
			"content_ltks": keyword + " score",
			"q_3_vec":      []float64{0.9, 0.4358898943540673, 0},
			"pagerank_fea": 0.0,
		},
		{
			"id": "lex-rank", "kb_id": "kb1", "doc_id": "doc-r",
			"content_ltks": keyword + " rank",
			"q_3_vec":      []float64{0.8, 0.6, 0},
			"pagerank_fea": 1.0,
		},
	}, table, "kb1"); err != nil {
		t.Fatal(err)
	}
	if _, err := engine.db.ExecContext(ctx, fmt.Sprintf("ANALYZE %s", quoteIdent(table))); err != nil {
		t.Fatal(err)
	}

	page0, err := engine.Search(ctx, fusionRequest(table, keyword, []float64{1, 0, 0}, "0.001,1", 0, 1))
	if err != nil {
		t.Fatal(err)
	}
	if len(page0.Chunks) != 1 || stringValue(page0.Chunks[0]["id"]) != "lex-rank" {
		t.Fatalf("limit 1 must return the Go winner lex-rank, got %v", idsOf(page0.Chunks))
	}

	page1, err := engine.Search(ctx, fusionRequest(table, keyword, []float64{1, 0, 0}, "0.001,1", 1, 1))
	if err != nil {
		t.Fatal(err)
	}
	if len(page1.Chunks) != 1 || stringValue(page1.Chunks[0]["id"]) != "lex-score" {
		t.Fatalf("offset 1 limit 1 must return lex-score, got %v", idsOf(page1.Chunks))
	}
	if stringValue(page0.Chunks[0]["id"]) == stringValue(page1.Chunks[0]["id"]) {
		t.Fatal("adjacent pages duplicated a row")
	}
}

func TestFusionCollationTieBreakUsesByteOrder(t *testing.T) {
	engine, ctx, cleanup := replicaEngine(t)
	defer cleanup()

	table := "pgv_bug247_collate_" + fmt.Sprintf("%d", time.Now().UnixNano())
	defer engine.DropChunkStore(ctx, table, "")
	if err := engine.CreateChunkStore(ctx, table, "kb1", 3, "naive"); err != nil {
		t.Fatal(err)
	}

	var coll string
	if err := engine.db.QueryRowContext(ctx, `SELECT collname FROM pg_collation WHERE collname = 'und-x-icu'`).Scan(&coll); err != nil {
		if err := engine.db.QueryRowContext(ctx, `SELECT collname FROM pg_collation WHERE collname IN ('en_US.utf8', 'en_US.UTF-8') ORDER BY collname LIMIT 1`).Scan(&coll); err != nil {
			t.Fatalf("no und-x-icu or en_US.utf8 collation: %v", err)
		}
	}
	if _, err := engine.db.ExecContext(ctx, fmt.Sprintf(
		`ALTER TABLE %s ALTER COLUMN id TYPE varchar(256) COLLATE %s`,
		quoteIdent(table), quoteIdent(coll))); err != nil {
		t.Fatal(err)
	}
	var gotColl string
	if err := engine.db.QueryRowContext(ctx, `
SELECT c.collname
FROM pg_attribute a
JOIN pg_class t ON t.oid = a.attrelid
JOIN pg_namespace n ON n.oid = t.relnamespace
JOIN pg_collation c ON c.oid = a.attcollation
WHERE n.nspname = current_schema() AND t.relname = $1 AND a.attname = 'id'`, table).Scan(&gotColl); err != nil {
		t.Fatal(err)
	}
	if gotColl != coll {
		t.Fatalf("id collname = %q, want %q", gotColl, coll)
	}
	t.Logf("id column collation collname=%s", gotColl)

	const keyword = "quizzleword"
	if _, err := engine.InsertChunks(ctx, []map[string]interface{}{
		{
			"id": "a-tie", "kb_id": "kb1", "doc_id": "doc-t",
			"content_ltks": keyword + " same tokens",
			"q_3_vec":      []float64{0, 1, 0},
			"pagerank_fea": 0.0,
		},
		{
			"id": "B-tie", "kb_id": "kb1", "doc_id": "doc-t",
			"content_ltks": keyword + " same tokens",
			"q_3_vec":      []float64{0, 1, 0},
			"pagerank_fea": 0.0,
		},
	}, table, "kb1"); err != nil {
		t.Fatal(err)
	}
	if _, err := engine.db.ExecContext(ctx, fmt.Sprintf("ANALYZE %s", quoteIdent(table))); err != nil {
		t.Fatal(err)
	}

	ling := queryIDs(t, ctx, engine, fmt.Sprintf(`SELECT id FROM %s ORDER BY id ASC`, quoteIdent(table)))
	bytewise := queryIDs(t, ctx, engine, fmt.Sprintf(`SELECT id FROM %s ORDER BY id COLLATE "C" ASC`, quoteIdent(table)))
	t.Logf("linguistic ORDER BY id = %v; COLLATE C = %v", ling, bytewise)
	if len(ling) != 2 || len(bytewise) != 2 {
		t.Fatalf("want two rows, linguistic=%v COLLATE C=%v", ling, bytewise)
	}
	if ling[0] != "a-tie" || ling[1] != "B-tie" {
		t.Fatalf("linguistic order = %v, want a-tie then B-tie", ling)
	}
	if bytewise[0] != "B-tie" || bytewise[1] != "a-tie" {
		t.Fatalf("byte order = %v, want B-tie then a-tie", bytewise)
	}

	page0, err := engine.Search(ctx, fusionRequest(table, keyword, []float64{1, 0, 0}, "0.001,1", 0, 1))
	if err != nil {
		t.Fatal(err)
	}
	if len(page0.Chunks) != 1 || stringValue(page0.Chunks[0]["id"]) != "B-tie" {
		t.Fatalf("limit 1 offset 0 must return B-tie (byte order), got %v", idsOf(page0.Chunks))
	}
	page1, err := engine.Search(ctx, fusionRequest(table, keyword, []float64{1, 0, 0}, "0.001,1", 1, 1))
	if err != nil {
		t.Fatal(err)
	}
	if len(page1.Chunks) != 1 || stringValue(page1.Chunks[0]["id"]) != "a-tie" {
		t.Fatalf("limit 1 offset 1 must return a-tie (byte order), got %v", idsOf(page1.Chunks))
	}

	both, err := engine.Search(ctx, fusionRequest(table, keyword, []float64{1, 0, 0}, "0.001,1", 0, 2))
	if err != nil {
		t.Fatal(err)
	}
	got := idsOf(both.Chunks)
	if len(got) != 2 || got[0] != "B-tie" || got[1] != "a-tie" {
		t.Fatalf("Search order = %v, want B-tie, a-tie", got)
	}
	sqlIDs := fusionSQLIDs(t, ctx, engine, table, keyword, []float64{1, 0, 0}, 0, 2)
	if len(sqlIDs) != 2 || sqlIDs[0] != got[0] || sqlIDs[1] != got[1] {
		t.Fatalf("Go order %v != SQL order %v", got, sqlIDs)
	}
}

func queryIDs(t *testing.T, ctx context.Context, engine *Engine, sql string) []string {
	t.Helper()
	rows, err := engine.queryRows(ctx, sql)
	if err != nil {
		t.Fatal(err)
	}
	return idsOf(rows)
}

func fusionSQLIDs(t *testing.T, ctx context.Context, engine *Engine, table, keyword string, query []float64, offset, limit int) []string {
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
	fulltextSQL, err := engine.fullTextCTE(ctx, table, "chunk", output, filterSQL, filterArgs, plan.text, fullTextLimit(plan, limit), args)
	if err != nil {
		t.Fatal(err)
	}
	vectorSQL, err := engine.vectorCTE(table, output, filterSQL, filterArgs, plan.dense, 1024, 0, vector, args)
	if err != nil {
		t.Fatal(err)
	}
	querySQL := engine.buildFusionSQL(table, "chunk", output, fulltextSQL, vectorSQL, vector, plan, offset, limit, args)
	rows, err := engine.queryRowsKNN(ctx, querySQL, args.values...)
	if err != nil {
		t.Fatal(err)
	}
	return idsOf(rows)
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
	cat, err := loadChunkIndexCatalog(ctx, engine, table)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("chunk index catalog on %s: pkey=%s legs=%v", table, cat.Pkey, cat.Legs)
	if path := os.Getenv("BUG247_CATALOG_JSON"); path != "" {
		b, err := json.MarshalIndent(cat, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, append(b, '\n'), 0644); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := engine.queryRowsKNN(ctx, "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+querySQL, args.values...)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) == 0 {
		t.Fatal("EXPLAIN FORMAT JSON returned no rows")
	}
	raw := strings.TrimSpace(stringValue(rows[0]["QUERY PLAN"]))
	if raw == "" {
		t.Fatalf("empty QUERY PLAN: %#v", rows[0])
	}
	if path := os.Getenv("BUG247_EXPLAIN_JSON"); path != "" {
		pretty := json.RawMessage(raw)
		b, err := json.MarshalIndent(pretty, "", "  ")
		if err != nil {
			b = []byte(raw)
		}
		if err := os.WriteFile(path, append(b, '\n'), 0644); err != nil {
			t.Fatal(err)
		}
	}
	root, err := parseExplainJSON([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	sawIndex := false
	sawHNSW := false
	walkExplainJSON(root, func(n *explainPlanNode) {
		if n.NodeType != "Index Scan" && n.NodeType != "Index Only Scan" {
			return
		}
		sawIndex = true
		if cat.isHNSW(n.IndexName) {
			sawHNSW = true
		}
	})
	t.Logf("fusion EXPLAIN JSON root Node Type=%q", root.NodeType)
	if !sawIndex {
		t.Fatalf("EXPLAIN (ANALYZE, FORMAT JSON) of the fused statement has no Index Scan (HNSW must stay eligible):\n%s", raw)
	}
	if !sawHNSW {
		t.Fatalf("EXPLAIN (ANALYZE, FORMAT JSON) of the fused statement has no hnsw index:\n%s", raw)
	}
	if errs := fusionExplainViolations(root, cat); len(errs) > 0 {
		t.Fatalf("fusion plan guard:\n%s\n%s", strings.Join(errs, "\n"), raw)
	}
}

func loadChunkIndexCatalog(ctx context.Context, engine *Engine, table string) (chunkIndexCatalog, error) {
	const q = `
SELECT i.relname AS index_name,
       am.amname AS access_method,
       idx.indisprimary AS is_primary,
       EXISTS (
         SELECT 1
         FROM pg_attribute a
         WHERE a.attrelid = t.oid
           AND a.attnum = ANY (idx.indkey)
           AND a.attname = 'content_ltks'
       ) AS covers_content
FROM pg_class t
JOIN pg_namespace n ON n.oid = t.relnamespace
JOIN pg_index idx ON idx.indrelid = t.oid
JOIN pg_class i ON i.oid = idx.indexrelid
JOIN pg_am am ON am.oid = i.relam
WHERE t.relname = $1 AND n.nspname = current_schema()`
	rows, err := engine.queryRows(ctx, q, table)
	if err != nil {
		return chunkIndexCatalog{}, err
	}
	cat := chunkIndexCatalog{Table: table, Legs: map[string]string{}}
	contentAM := ""
	type idxRow struct {
		name, am         string
		primary, content bool
	}
	parsed := make([]idxRow, 0, len(rows))
	for _, row := range rows {
		item := idxRow{
			name:    stringValue(row["index_name"]),
			am:      stringValue(row["access_method"]),
			primary: boolValue(row["is_primary"]),
			content: boolValue(row["covers_content"]),
		}
		parsed = append(parsed, item)
		if item.primary {
			cat.Pkey = item.name
		}
		if item.content && !item.primary && item.am != "btree" && item.am != "hnsw" {
			contentAM = item.am
		}
	}
	for _, item := range parsed {
		if item.am == "hnsw" || (contentAM != "" && item.am == contentAM) {
			cat.Legs[item.name] = item.am
		}
	}
	if cat.Pkey == "" {
		return cat, fmt.Errorf("no primary key on %s", table)
	}
	return cat, nil
}

func boolValue(value interface{}) bool {
	switch v := value.(type) {
	case bool:
		return v
	case string:
		return v == "t" || v == "true" || v == "1"
	case []byte:
		return boolValue(string(v))
	case int64:
		return v != 0
	case int:
		return v != 0
	default:
		return false
	}
}

func replicaEngine(t *testing.T) (*Engine, context.Context, func()) {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv("RAGFLOW_TEST_PGVECTOR_DSN"))
	if dsn == "" {
		t.Skip("RAGFLOW_TEST_PGVECTOR_DSN is not set")
	}
	t.Setenv("PGVECTOR_DSN", dsn)
	engine, err := NewEngine(config.PGVectorConfig{SSLMode: "disable"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	return engine, ctx, func() {
		cancel()
		engine.Close()
	}
}

func fusionRequest(table, keyword string, query []float64, weights string, offset, limit int) *types.SearchRequest {
	return &types.SearchRequest{
		IndexNames:   []string{table},
		KbIDs:        []string{"kb1"},
		SelectFields: []string{"id", "content_ltks", "pagerank_fea"},
		Offset:       offset,
		Limit:        limit,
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
				FusionParams: map[string]interface{}{"weights": weights}},
		},
	}
}

func scoresOf(chunks []map[string]interface{}) []interface{} {
	out := make([]interface{}, 0, len(chunks))
	for _, chunk := range chunks {
		out = append(out, chunk["_score"])
	}
	return out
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
