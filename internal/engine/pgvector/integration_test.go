//go:build integration

package pgvector

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"ragflow/internal/common"
	"ragflow/internal/engine/types"
	"ragflow/internal/server/config"
)

func TestPGVectorRoundTrip(t *testing.T) {
	if err := common.InitLogger("info", common.FileOutput{}, "pgvector_test"); err != nil {
		t.Fatal(err)
	}
	host := os.Getenv("RAGFLOW_TEST_PGVECTOR_HOST")
	if host == "" {
		t.Skip("RAGFLOW_TEST_PGVECTOR_HOST is not set")
	}
	port := 5432
	if s := os.Getenv("RAGFLOW_TEST_PGVECTOR_PORT"); s != "" {
		var err error
		port, err = strconv.Atoi(s)
		if err != nil {
			t.Fatal(err)
		}
	}
	e, err := NewEngine(config.PGVectorConfig{Host: host, Port: port,
		User:     os.Getenv("RAGFLOW_TEST_PGVECTOR_USER"),
		Password: os.Getenv("RAGFLOW_TEST_PGVECTOR_PASSWORD"),
		DBName:   os.Getenv("RAGFLOW_TEST_PGVECTOR_DBNAME"), SSLMode: "disable"})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	table := "pgv_it_" + strconv.FormatInt(time.Now().UnixNano(), 10)
	defer e.DropChunkStore(ctx, table, "")
	if err := e.CreateChunkStore(ctx, table, "kb1", 3, "naive"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.InsertChunks(ctx, []map[string]interface{}{
		{"id": "one", "kb_id": "kb1", "doc_id": "doc1", "content_ltks": "hello postgres search", "q_3_vec": []float64{1, 0, 0}},
		{"id": "two", "kb_id": "kb1", "doc_id": "doc1", "content_ltks": "other subject", "q_3_vec": []float64{0, 1, 0}},
	}, table, "kb1"); err != nil {
		t.Fatal(err)
	}
	textResult, err := e.Search(ctx, &types.SearchRequest{IndexNames: []string{table}, KbIDs: []string{"kb1"}, Limit: 10,
		SelectFields: []string{"id"}, MatchExprs: []interface{}{&types.MatchTextExpr{Fields: []string{"content_ltks"}, MatchingText: "postgres", TopN: 10}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(textResult.Chunks) != 1 || textResult.Chunks[0]["id"] != "one" {
		t.Fatalf("BM25 hits: %#v", textResult.Chunks)
	}
	vectorResult, err := e.Search(ctx, &types.SearchRequest{IndexNames: []string{table}, KbIDs: []string{"kb1"}, Limit: 10,
		SelectFields: []string{"id"}, MatchExprs: []interface{}{&types.MatchDenseExpr{VectorColumnName: "q_3_vec", EmbeddingData: []float64{1, 0, 0}, EmbeddingDataType: "float", TopN: 10}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(vectorResult.Chunks) != 2 || vectorResult.Chunks[0]["id"] != "one" {
		t.Fatalf("HNSW hits: %#v", vectorResult.Chunks)
	}
	fusionResult, err := e.Search(ctx, &types.SearchRequest{IndexNames: []string{table}, KbIDs: []string{"kb1"}, Limit: 10,
		SelectFields: []string{"id"}, MatchExprs: []interface{}{
			&types.MatchTextExpr{Fields: []string{"content_ltks"}, MatchingText: "postgres", TopN: 10},
			&types.MatchDenseExpr{VectorColumnName: "q_3_vec", EmbeddingData: []float64{1, 0, 0}, EmbeddingDataType: "float", TopN: 10},
			&types.FusionExpr{Method: "weighted_sum", TopN: 10, FusionParams: map[string]interface{}{"weights": "0.5,0.5"}},
		}})
	if err != nil {
		t.Fatal(err)
	}
	if len(fusionResult.Chunks) != 2 || fusionResult.Chunks[0]["id"] != "one" {
		t.Fatalf("fusion hits: %#v", fusionResult.Chunks)
	}
	filtered, err := e.Search(ctx, &types.SearchRequest{IndexNames: []string{table}, KbIDs: []string{"kb1"}, Limit: 1, Offset: 1,
		SelectFields: []string{"id"}, Filter: map[string]interface{}{"doc_id": "doc1"}})
	if err != nil {
		t.Fatal(err)
	}
	if filtered.Total != 2 || len(filtered.Chunks) != 1 {
		t.Fatalf("filtered pagination: %#v", filtered)
	}
	if err := e.UpdateChunks(ctx, map[string]interface{}{"id": "two"}, map[string]interface{}{"content_ltks": "updated subject"}, table, "kb1"); err != nil {
		t.Fatal(err)
	}
	deleted, err := e.DeleteChunks(ctx, map[string]interface{}{"id": "two"}, table, "kb1")
	if err != nil || deleted != 1 {
		t.Fatalf("delete: %d %v", deleted, err)
	}
	metadataTenant := "pgv" + strconv.FormatInt(time.Now().UnixNano(), 10)
	defer e.DropMetadataStore(ctx, metadataTenant)
	if err := e.CreateMetadataStore(ctx, metadataTenant); err != nil {
		t.Fatal(err)
	}
	if _, err := e.InsertMetadata(ctx, []map[string]interface{}{{"id": "md1", "kb_id": "kb1", "doc_id": "doc1",
		"meta_fields": map[string]interface{}{"source": "test"}}}, metadataTenant); err != nil {
		t.Fatal(err)
	}
	meta, err := e.SearchMetadata(ctx, &types.SearchMetadataRequest{TenantID: metadataTenant, Limit: 10,
		Filter: map[string]interface{}{"kb_id": "kb1"}})
	if err != nil || meta.Total != 1 {
		t.Fatalf("metadata search: %#v %v", meta, err)
	}
	memoryTable := "memory_pgv_" + strconv.FormatInt(time.Now().UnixNano(), 10)
	memoryID := "mem1"
	defer e.DropChunkStore(ctx, memoryTable, "")
	if err := e.CreateChunkStore(ctx, memoryTable, memoryID, 0, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := e.InsertChunks(ctx, []map[string]interface{}{{"id": "m1", "content": "remember postgres meeting",
		"status": true, "content_embed": []float64{0.25, 0.5}}}, memoryTable, memoryID); err != nil {
		t.Fatal(err)
	}
	memory, err := e.Search(ctx, &types.SearchRequest{IndexNames: []string{memoryTable}, KbIDs: []string{memoryID}, Limit: 10,
		SelectFields: []string{"content", "status"}, MatchExprs: []interface{}{&types.MatchTextExpr{MatchingText: "postgres meeting"}}})
	if err != nil || len(memory.Chunks) != 1 {
		t.Fatalf("memory search: %#v %v", memory, err)
	}
	if err := e.UpdateChunks(ctx, map[string]interface{}{"id": "m1"}, map[string]interface{}{"forget_at": "2026-12-05"}, memoryTable, memoryID); err != nil {
		t.Fatal(err)
	}
	memory, err = e.Search(ctx, &types.SearchRequest{IndexNames: []string{memoryTable}, KbIDs: []string{memoryID}, Limit: 10,
		SelectFields: []string{"content"}, MatchExprs: []interface{}{&types.MatchTextExpr{MatchingText: "postgres meeting"}}})
	if err != nil || len(memory.Chunks) != 0 {
		t.Fatalf("forgotten memory search: %#v %v", memory, err)
	}
	if os.Getenv("RAGFLOW_TEST_PGVECTOR_MEASURE") == "1" {
		vector := make([]float64, 1536)
		for i := range vector {
			vector[i] = 0.1
		}
		start := time.Now()
		largeVector, err := e.Search(ctx, &types.SearchRequest{IndexNames: []string{"rsi223_measure"}, KbIDs: []string{"small"}, Limit: 10,
			SelectFields: []string{"id"}, MatchExprs: []interface{}{&types.MatchDenseExpr{VectorColumnName: "q_1536_vec", EmbeddingData: vector, EmbeddingDataType: "float", TopN: 10}}})
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("10 of 50000 vector search: %s", time.Since(start))
		if len(largeVector.Chunks) != 10 {
			t.Fatalf("small dataset vector hits: %d", len(largeVector.Chunks))
		}
		start = time.Now()
		largeText, err := e.Search(ctx, &types.SearchRequest{IndexNames: []string{"rsi223_measure"}, KbIDs: []string{"small"}, Limit: 10,
			SelectFields: []string{"id"}, MatchExprs: []interface{}{&types.MatchTextExpr{Fields: []string{"content_ltks"}, MatchingText: "postgres", TopN: 10}}})
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("10 of 50000 BM25 search: %s", time.Since(start))
		if len(largeText.Chunks) != 10 {
			t.Fatalf("small dataset BM25 hits: %d", len(largeText.Chunks))
		}
		showPlan := func(name string, knn bool, query string, values ...interface{}) {
			var rows []map[string]interface{}
			var err error
			if knn {
				rows, err = e.queryRowsKNN(ctx, "EXPLAIN (ANALYZE, BUFFERS) "+query, values...)
			} else {
				rows, err = e.queryRows(ctx, "EXPLAIN (ANALYZE, BUFFERS) "+query, values...)
			}
			if err != nil {
				t.Fatal(err)
			}
			for _, row := range rows {
				line := stringValue(row["QUERY PLAN"])
				if strings.Contains(line, "Index Scan") || strings.Contains(line, "Seq Scan") ||
					strings.Contains(line, "Rows Removed") || strings.Contains(line, "Execution Time") {
					t.Logf("%s plan: %s", name, line)
				}
			}
		}
		encoded, err := encodeVector(vector)
		if err != nil {
			t.Fatal(err)
		}
		args := &sqlArgs{}
		dense := &types.MatchDenseExpr{VectorColumnName: "q_1536_vec", EmbeddingData: vector, EmbeddingDataType: "float", TopN: 10}
		cte, err := e.vectorCTE("rsi223_measure", []string{"id"}, "TRUE", nil, dense, 10, -1, encoded, args)
		if err != nil {
			t.Fatal(err)
		}
		showPlan("unfiltered vector", true, fmt.Sprintf("SELECT * FROM (%s) AS candidates ORDER BY _score DESC LIMIT 10 OFFSET 0", cte), args.values...)
		args = &sqlArgs{}
		cte, err = e.vectorCTE("rsi223_measure", []string{"id"}, `"kb_id" = $1`, []interface{}{"small"}, dense, 10, -1, encoded, args)
		if err != nil {
			t.Fatal(err)
		}
		showPlan("filtered vector", true, fmt.Sprintf("SELECT * FROM (%s) AS candidates ORDER BY _score DESC LIMIT 10 OFFSET 0", cte), args.values...)
		args = &sqlArgs{}
		cte, err = e.pgFullTextCTE(ctx, "rsi223_measure", "id", selectFieldsSQL([]string{"id"}), []string{"content_ltks"}, []string{"1"},
			`"kb_id" = $1`, []interface{}{"small"}, "postgres", "100%", 10, args)
		if err != nil {
			t.Fatal(err)
		}
		showPlan("filtered BM25", false, fmt.Sprintf("SELECT * FROM (%s) AS candidates ORDER BY _score DESC LIMIT 10 OFFSET 0", cte), args.values...)
	}
}
