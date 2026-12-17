//
//  Copyright 2026 The InfiniFlow Authors. All Rights Reserved.
//
//  Licensed under the Apache License, Version 2.0 (the "License");
//  you may not use this file except in compliance with the License.
//  See the License for the specific language governing permissions and
//  limitations under the License.
//

package pgvector

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"

	"ragflow/internal/common"
	"ragflow/internal/engine/types"
	"ragflow/internal/server/config"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestMain(m *testing.M) {
	_ = common.InitLogger("info", common.FileOutput{}, "pgvector_search_test")
	os.Exit(m.Run())
}

const (
	tableExistsQuery = `SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = current_schema() AND table_name = $1`
	listColumnsQuery = `SELECT column_name, data_type, column_default, is_nullable FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = $1`
)

func expectTableColumns(mock sqlmock.Sqlmock, table string, columns ...string) {
	mock.ExpectQuery(regexp.QuoteMeta(tableExistsQuery)).WithArgs(table).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
	rows := sqlmock.NewRows([]string{"column_name", "data_type", "column_default", "is_nullable"})
	for _, column := range columns {
		rows.AddRow(column, "text", nil, "YES")
	}
	mock.ExpectQuery(regexp.QuoteMeta(listColumnsQuery)).WithArgs(table).WillReturnRows(rows)
}

func expectTx(mock sqlmock.Sqlmock, knn bool) {
	mock.ExpectBegin()
	mock.ExpectExec(regexp.QuoteMeta("SET LOCAL hnsw.iterative_scan = strict_order")).
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(regexp.QuoteMeta("SET LOCAL default_text_search_config = 'simple'")).
		WillReturnResult(sqlmock.NewResult(0, 0))
	if knn {
		mock.ExpectExec(regexp.QuoteMeta("SET LOCAL enable_seqscan = off")).
			WillReturnResult(sqlmock.NewResult(0, 0))
	}
}

func expectLexemeProbe(mock sqlmock.Sqlmock, query, rendered string) {
	expectTx(mock, false)
	mock.ExpectQuery(regexp.QuoteMeta(`SELECT to_tsvector('simple', $1)::text AS lexemes`)).
		WithArgs(query).
		WillReturnRows(sqlmock.NewRows([]string{"lexemes"}).AddRow(rendered))
	mock.ExpectCommit()
}

func chunkSearchColumns() []string {
	return []string{"id", "kb_id", "content_ltks", "pagerank_fea", "q_3_vec"}
}

func newSQLCapture(t *testing.T) (*sql.DB, sqlmock.Sqlmock, *strings.Builder) {
	t.Helper()
	dump := &strings.Builder{}
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherFunc(
		func(expectedSQL, actualSQL string) error {
			dump.WriteString(actualSQL)
			dump.WriteByte('\n')
			re, err := regexp.Compile(expectedSQL)
			if err != nil {
				return err
			}
			if !re.MatchString(actualSQL) {
				return fmt.Errorf("sql mock: expected match %q, got %q", expectedSQL, actualSQL)
			}
			return nil
		},
	)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db, mock, dump
}

func assertSQLHas(t *testing.T, dump, token string) {
	t.Helper()
	if !strings.Contains(dump, token) {
		t.Fatalf("SQL missing %q in\n%s", token, dump)
	}
}

func assertSQLLacks(t *testing.T, dump string, tokens ...string) {
	t.Helper()
	for _, token := range tokens {
		if strings.Contains(dump, token) {
			t.Fatalf("SQL must not contain %q in\n%s", token, dump)
		}
	}
}

func hybridRequest(weights string, denseTopN, fusionTopN, limit int) *types.SearchRequest {
	return &types.SearchRequest{
		IndexNames:   []string{"t1"},
		KbIDs:        []string{"kb-1"},
		SelectFields: []string{"id"},
		Limit:        limit,
		MatchExprs: []interface{}{
			&types.MatchTextExpr{Fields: []string{"content_ltks"}, MatchingText: "hello", TopN: 100},
			&types.MatchDenseExpr{
				VectorColumnName:  "q_3_vec",
				EmbeddingData:     []float64{1, 0, 0},
				EmbeddingDataType: "float",
				TopN:              denseTopN,
			},
			&types.FusionExpr{Method: "weighted_sum", TopN: fusionTopN,
				FusionParams: map[string]interface{}{"weights": weights}},
		},
	}
}

func TestParseFusionWeights(t *testing.T) {
	cases := []struct {
		weights    string
		paramsNil  bool
		fusionNil  bool
		text, vec  float64
		ok         bool
		vectorWant float64
	}{
		{fusionNil: true, vectorWant: 0.5},
		{paramsNil: true, vectorWant: 0.5},
		{weights: "0.001,1", text: 0.001, vec: 1, ok: true, vectorWant: 1},
		{weights: "0,1", text: 0, vec: 1, ok: true, vectorWant: 1},
		{weights: "1,0", text: 1, vec: 0, ok: true, vectorWant: 0},
		{weights: " 0.5 , 0.9 ", text: 0.5, vec: 0.9, ok: true, vectorWant: 0.9},
		{weights: "1", vectorWant: 0.5},
		{weights: "0.001,x", vectorWant: 0.5},
		{weights: "foo,1", vectorWant: 0.5},
		{weights: "0.2,0.3,0.5", vectorWant: 0.5},
		{weights: "", vectorWant: 0.5},
		{weights: "0.5,-1", text: 0.5, vec: -1, ok: true, vectorWant: -1},
		{weights: "0.001,+Inf", vectorWant: 0.5},
		{weights: "0.001,Inf", vectorWant: 0.5},
		{weights: "0.001,NaN", vectorWant: 0.5},
		{weights: "NaN,1", vectorWant: 0.5},
		{weights: "-Inf,0", vectorWant: 0.5},
	}
	for _, test := range cases {
		var fusion *types.FusionExpr
		if !test.fusionNil {
			fusion = &types.FusionExpr{}
			if !test.paramsNil {
				fusion.FusionParams = map[string]interface{}{"weights": test.weights}
			}
		}
		text, vec, ok := parseFusionWeights(fusion)
		if ok != test.ok || (ok && (text != test.text || vec != test.vec)) {
			t.Fatalf("parseFusionWeights(%q) = %v,%v,%v want %v,%v,%v", test.weights, text, vec, ok, test.text, test.vec, test.ok)
		}
		if got := fusionVectorWeight(fusion); got != test.vectorWant {
			t.Fatalf("fusionVectorWeight(%q) = %v, want %v", test.weights, got, test.vectorWant)
		}
	}
}

func TestSortScoredChunksLexicalFirstDespitePagerank(t *testing.T) {
	// pagerank_fea feedback is clamped to [0, 100] (chat_session.go:771-772);
	// fused vector scores are ~[0,1]. A vector-only row with pagerank 0 and
	// score 0.9 would otherwise outrank a lexical row with score 0.
	chunks := []map[string]interface{}{
		{"id": "vec", "_score": 0.9, "pagerank_fea": 0.0, lexicalFlagField: false},
		{"id": "lex-b", "_score": 0.0, "pagerank_fea": 0.0, lexicalFlagField: true},
		{"id": "lex-a", "_score": 0.0, "pagerank_fea": 0.0, lexicalFlagField: true},
	}
	sortScoredChunks(chunks)
	if chunks[0]["id"] != "lex-a" || chunks[1]["id"] != "lex-b" || chunks[2]["id"] != "vec" {
		t.Fatalf("order = %v, %v, %v", chunks[0]["id"], chunks[1]["id"], chunks[2]["id"])
	}
}

func TestSortScoredChunksPageRankBreaksEqualLexicalScore(t *testing.T) {
	// Justinian's F2 case: two lexical rows (score .9, rank 0) and
	// (score .8, rank 1). The Go key is score+pagerank, so rank 1 wins.
	chunks := []map[string]interface{}{
		{"id": "lex-score", "_score": 0.9, "pagerank_fea": 0.0, lexicalFlagField: true},
		{"id": "lex-rank", "_score": 0.8, "pagerank_fea": 1.0, lexicalFlagField: true},
	}
	sortScoredChunks(chunks)
	if chunks[0]["id"] != "lex-rank" || chunks[1]["id"] != "lex-score" {
		t.Fatalf("order = %v, %v, want lex-rank, lex-score", chunks[0]["id"], chunks[1]["id"])
	}
}

func TestSearchKeepsBM25LegUnderTinyTextWeight(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	engine := newEngineWithDB(config.PGVectorConfig{}, db)

	expectTableColumns(mock, "t1", chunkSearchColumns()...)
	expectTableColumns(mock, "t1", chunkSearchColumns()...)
	expectLexemeProbe(mock, "hello", `'hello':1`)

	expectTx(mock, true)
	mock.ExpectQuery(`to_bm25query`).WillReturnRows(
		sqlmock.NewRows([]string{"id", "pagerank_fea", "_score", lexicalFlagField}).
			AddRow("kw", 0, 0, true).
			AddRow("v1", 0, 0.9, false))
	mock.ExpectCommit()

	result, err := engine.Search(context.Background(), hybridRequest("0.001,1", 2, 10, 10))
	if err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	if len(result.Chunks) != 2 {
		t.Fatalf("chunks = %#v", result.Chunks)
	}
	ids := []string{stringValue(result.Chunks[0]["id"]), stringValue(result.Chunks[1]["id"])}
	if ids[0] != "kw" {
		t.Fatalf("lexical match should lead the page, got %v", ids)
	}
	if _, ok := result.Chunks[0][lexicalFlagField]; ok {
		t.Fatal("pgvector.lexical leaked to the caller")
	}
}

func TestSearchDropsTextLegWhenTextWeightIsZero(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	engine := newEngineWithDB(config.PGVectorConfig{}, db)

	expectTableColumns(mock, "t1", chunkSearchColumns()...)
	expectTx(mock, true)
	mock.ExpectQuery(`q_3_vec`).WillReturnRows(
		sqlmock.NewRows([]string{"id", "pagerank_fea", "_score"}).AddRow("v1", 0, 0.9))
	mock.ExpectCommit()

	if _, err := engine.Search(context.Background(), hybridRequest("0,1", 10, 10, 10)); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestSearchDropsVectorLegWhenVectorWeightIsZero(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	engine := newEngineWithDB(config.PGVectorConfig{}, db)

	expectTableColumns(mock, "t1", chunkSearchColumns()...)
	expectLexemeProbe(mock, "hello", `'hello':1`)
	expectTx(mock, false)
	mock.ExpectQuery(`to_bm25query`).WillReturnRows(
		sqlmock.NewRows([]string{"id", "pagerank_fea", "_score"}).AddRow("kw", 0, 1.2))
	mock.ExpectCommit()

	if _, err := engine.Search(context.Background(), hybridRequest("1,0", 10, 10, 10)); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestSearchFusionSQLShapeUnderTinyWeight(t *testing.T) {
	engine := &Engine{}
	plan := searchPlan{
		text:  &types.MatchTextExpr{Fields: []string{"content_ltks"}, MatchingText: "hello", TopN: 100},
		dense: &types.MatchDenseExpr{VectorColumnName: "q_3_vec", EmbeddingData: []float64{1, 0, 0}, TopN: 1024},
		fusion: &types.FusionExpr{Method: "weighted_sum", TopN: 1024,
			FusionParams: map[string]interface{}{"weights": "0.001,1"}},
	}
	args := &sqlArgs{}
	got := engine.buildFusionSQL("t1", "chunk", []string{"id", "pagerank_fea"},
		"SELECT 1", "SELECT 2", "[1,0,0]", plan, 0, 30, args)
	for _, want := range []string{
		"WITH filter_fulltext AS",
		"filter_vector AS",
		"FULL OUTER JOIN",
		`NULLIF(b._score, 'NaN'::float8)`,
		`NULLIF(1 - (t."q_3_vec" <=>`,
		`'NaN'::float8) FROM "t1" t WHERE t."id" = a."id")`,
		`CASE WHEN a."id" IS NOT NULL THEN`,
		`(a._score IS NOT NULL AND a._score > 0) AS "pgvector.lexical"`,
		`) AS fused ORDER BY "pgvector.lexical" DESC, (_score + COALESCE("pagerank_fea", 0)) DESC, "id" COLLATE "C" ASC`,
		"LIMIT 30 OFFSET 0",
		"* 0 +", // textWeight = 1-1 = 0
		"* 1)",  // vectorWeight = 1
		`COALESCE(NULLIF((`,
		`'NaN'::float8), 0) AS _score`,
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("fusion SQL missing %q in\n%s", want, got)
		}
	}
	if strings.Contains(got, "LEFT JOIN") {
		t.Fatalf("cosine fallback must not LEFT JOIN the chunk table:\n%s", got)
	}
	if strings.Contains(got, "ORDER BY t.") {
		t.Fatalf("point-lookup similarity must not ORDER BY the table:\n%s", got)
	}
}

func TestSearchMalformedWeightsKeepBothLegs(t *testing.T) {
	for _, weights := range []string{"", "1", "0.001,x", "foo,1", "0.2,0.3,0.5"} {
		t.Run(weights, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			engine := newEngineWithDB(config.PGVectorConfig{}, db)
			expectTableColumns(mock, "t1", chunkSearchColumns()...)
			expectTableColumns(mock, "t1", chunkSearchColumns()...)
			expectLexemeProbe(mock, "hello", `'hello':1`)
			expectTx(mock, true)
			mock.ExpectQuery(`to_bm25query`).WillReturnRows(
				sqlmock.NewRows([]string{"id", "pagerank_fea", "_score", lexicalFlagField}).
					AddRow("kw", 0, 0.5, true))
			mock.ExpectCommit()
			req := hybridRequest("0.5,0.5", 10, 10, 10)
			req.MatchExprs[2].(*types.FusionExpr).FusionParams["weights"] = weights
			if weights == "" {
				req.MatchExprs[2].(*types.FusionExpr).FusionParams = map[string]interface{}{}
			}
			if _, err := engine.Search(context.Background(), req); err != nil {
				t.Fatal(err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestSearchNegativeVectorWeightDropsDenseLeg(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	engine := newEngineWithDB(config.PGVectorConfig{}, db)
	expectTableColumns(mock, "t1", chunkSearchColumns()...)
	expectLexemeProbe(mock, "hello", `'hello':1`)
	expectTx(mock, false)
	mock.ExpectQuery(`to_bm25query`).WillReturnRows(
		sqlmock.NewRows([]string{"id", "pagerank_fea", "_score"}).AddRow("kw", 0, 1.2))
	mock.ExpectCommit()
	if _, err := engine.Search(context.Background(), hybridRequest("0.5,-1", 10, 10, 10)); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestSearchEmptyTextQuerySkipsBM25(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	engine := newEngineWithDB(config.PGVectorConfig{}, db)
	expectTableColumns(mock, "t1", chunkSearchColumns()...)
	expectTx(mock, true)
	mock.ExpectQuery(`q_3_vec`).WillReturnRows(
		sqlmock.NewRows([]string{"id", "pagerank_fea", "_score"}).AddRow("v1", 0, 0.5))
	mock.ExpectCommit()
	req := hybridRequest("0.001,1", 10, 10, 10)
	req.MatchExprs[0].(*types.MatchTextExpr).MatchingText = ""
	if _, err := engine.Search(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestSearchBothLegsOffRunsFilterOnly(t *testing.T) {
	for _, weights := range []string{"0,0", "0,-1"} {
		t.Run(weights, func(t *testing.T) {
			db, mock, dump := newSQLCapture(t)
			engine := newEngineWithDB(config.PGVectorConfig{}, db)
			expectTableColumns(mock, "t1", chunkSearchColumns()...)
			mock.ExpectQuery(`SELECT COUNT`).WillReturnRows(
				sqlmock.NewRows([]string{"count"}).AddRow(1))
			expectTableColumns(mock, "t1", chunkSearchColumns()...)
			expectTx(mock, false)
			mock.ExpectQuery(`SELECT "id" FROM`).WillReturnRows(
				sqlmock.NewRows([]string{"id"}).AddRow("x"))
			mock.ExpectCommit()
			if _, err := engine.Search(context.Background(), hybridRequest(weights, 10, 10, 10)); err != nil {
				t.Fatal(err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
			assertSQLLacks(t, dump.String(), "<@>", "to_bm25query", "<=>")
		})
	}
}

func TestSearchFusionLegSQL(t *testing.T) {
	t.Run("0,1", func(t *testing.T) {
		db, mock, dump := newSQLCapture(t)
		engine := newEngineWithDB(config.PGVectorConfig{}, db)
		expectTableColumns(mock, "t1", chunkSearchColumns()...)
		expectTx(mock, true)
		mock.ExpectQuery(`q_3_vec`).WillReturnRows(
			sqlmock.NewRows([]string{"id", "pagerank_fea", "_score"}).AddRow("v1", 0, 0.9))
		mock.ExpectCommit()
		if _, err := engine.Search(context.Background(), hybridRequest("0,1", 10, 10, 10)); err != nil {
			t.Fatal(err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
		got := dump.String()
		assertSQLHas(t, got, "<=>")
		assertSQLLacks(t, got, "<@>", "to_bm25query")
	})
	t.Run("1,0", func(t *testing.T) {
		db, mock, dump := newSQLCapture(t)
		engine := newEngineWithDB(config.PGVectorConfig{}, db)
		expectTableColumns(mock, "t1", chunkSearchColumns()...)
		expectLexemeProbe(mock, "hello", `'hello':1`)
		expectTx(mock, false)
		mock.ExpectQuery(`to_bm25query`).WillReturnRows(
			sqlmock.NewRows([]string{"id", "pagerank_fea", "_score"}).AddRow("kw", 0, 1.2))
		mock.ExpectCommit()
		if _, err := engine.Search(context.Background(), hybridRequest("1,0", 10, 10, 10)); err != nil {
			t.Fatal(err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
		got := dump.String()
		assertSQLHas(t, got, "to_bm25query")
		assertSQLHas(t, got, "<@>")
		assertSQLLacks(t, got, "<=>")
	})
	t.Run("0.001,1", func(t *testing.T) {
		db, mock, dump := newSQLCapture(t)
		engine := newEngineWithDB(config.PGVectorConfig{}, db)
		expectTableColumns(mock, "t1", chunkSearchColumns()...)
		expectTableColumns(mock, "t1", chunkSearchColumns()...)
		expectLexemeProbe(mock, "hello", `'hello':1`)
		expectTx(mock, true)
		mock.ExpectQuery(`to_bm25query`).WillReturnRows(
			sqlmock.NewRows([]string{"id", "pagerank_fea", "_score", lexicalFlagField}).
				AddRow("kw", 0, 0, true))
		mock.ExpectCommit()
		if _, err := engine.Search(context.Background(), hybridRequest("0.001,1", 2, 10, 10)); err != nil {
			t.Fatal(err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
		got := dump.String()
		assertSQLHas(t, got, "to_bm25query")
		assertSQLHas(t, got, "<@>")
		assertSQLHas(t, got, "<=>")
		assertSQLHas(t, got, "NULLIF(b._score, 'NaN'::float8)")
		assertSQLHas(t, got, "NULLIF(1 - (")
		if regexp.MustCompile(`to_bm25query\([^)]*'[^']*'`).MatchString(got) {
			t.Fatalf("to_bm25query must not take a field-derived string literal:\n%s", got)
		}
	})
}

func TestSearchClampedVectorWeightMatchesUnitCap(t *testing.T) {
	sqlOf := func(t *testing.T, weights string) string {
		t.Helper()
		db, mock, dump := newSQLCapture(t)
		engine := newEngineWithDB(config.PGVectorConfig{}, db)
		expectTableColumns(mock, "t1", chunkSearchColumns()...)
		expectTableColumns(mock, "t1", chunkSearchColumns()...)
		expectLexemeProbe(mock, "hello", `'hello':1`)
		expectTx(mock, true)
		mock.ExpectQuery(`to_bm25query`).WillReturnRows(
			sqlmock.NewRows([]string{"id", "pagerank_fea", "_score", lexicalFlagField}).
				AddRow("kw", 0, 0, true))
		mock.ExpectCommit()
		if _, err := engine.Search(context.Background(), hybridRequest(weights, 2, 10, 10)); err != nil {
			t.Fatal(err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
		return dump.String()
	}
	over := sqlOf(t, "0.2,1.2")
	capped := sqlOf(t, "0.2,1")
	for _, sql := range []string{over, capped} {
		assertSQLHas(t, sql, "* 0 +")
		assertSQLHas(t, sql, "* 1)")
		assertSQLLacks(t, sql, "* 1.2")
		assertSQLLacks(t, sql, "* 0.2 +")
	}
}

func TestSearchNegativeVectorWeightZeroPointThreeIsTextOnly(t *testing.T) {
	db, mock, dump := newSQLCapture(t)
	engine := newEngineWithDB(config.PGVectorConfig{}, db)
	expectTableColumns(mock, "t1", chunkSearchColumns()...)
	expectLexemeProbe(mock, "hello", `'hello':1`)
	expectTx(mock, false)
	mock.ExpectQuery(`to_bm25query`).WillReturnRows(
		sqlmock.NewRows([]string{"id", "pagerank_fea", "_score"}).AddRow("kw", 0, 1.2))
	mock.ExpectCommit()
	if _, err := engine.Search(context.Background(), hybridRequest("0.5,-0.3", 10, 10, 10)); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	got := dump.String()
	assertSQLHas(t, got, "to_bm25query")
	assertSQLLacks(t, got, "<=>")
}

func TestSearchTextWeightAboveOneUsesComplementOfClampedVector(t *testing.T) {
	db, mock, dump := newSQLCapture(t)
	engine := newEngineWithDB(config.PGVectorConfig{}, db)
	expectTableColumns(mock, "t1", chunkSearchColumns()...)
	expectTableColumns(mock, "t1", chunkSearchColumns()...)
	expectLexemeProbe(mock, "hello", `'hello':1`)
	expectTx(mock, true)
	mock.ExpectQuery(`to_bm25query`).WillReturnRows(
		sqlmock.NewRows([]string{"id", "pagerank_fea", "_score", lexicalFlagField}).
			AddRow("kw", 0, 0.5, true))
	mock.ExpectCommit()
	if _, err := engine.Search(context.Background(), hybridRequest("1.5,0.5", 10, 10, 10)); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	got := dump.String()
	assertSQLHas(t, got, "* 0.5 +")
	assertSQLHas(t, got, "* 0.5)")
	assertSQLLacks(t, got, "* 1.5")
}

func TestSearchRejectsUnsafeFullTextField(t *testing.T) {
	for _, field := range []string{`content"ltks`, "content ltks", "content;ltks"} {
		t.Run(field, func(t *testing.T) {
			db, mock, dump := newSQLCapture(t)
			engine := newEngineWithDB(config.PGVectorConfig{}, db)
			expectTableColumns(mock, "t1", chunkSearchColumns()...)
			expectTableColumns(mock, "t1", chunkSearchColumns()...)
			req := hybridRequest("0.001,1", 10, 10, 10)
			req.MatchExprs[0].(*types.MatchTextExpr).Fields = []string{field}
			_, err := engine.Search(context.Background(), req)
			if err == nil {
				t.Fatal("expected invalid fulltext field error")
			}
			if !strings.Contains(err.Error(), "invalid fulltext field") {
				t.Fatalf("err = %v", err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
			got := dump.String()
			assertSQLLacks(t, got, "to_bm25query", "<@>", field)
		})
	}
}

func TestSearchNonFiniteWeightsAreMalformed(t *testing.T) {
	for _, weights := range []string{"0.001,+Inf", "0.001,Inf", "0.001,NaN", "NaN,1", "-Inf,0"} {
		t.Run(weights, func(t *testing.T) {
			db, mock, dump := newSQLCapture(t)
			engine := newEngineWithDB(config.PGVectorConfig{}, db)
			expectTableColumns(mock, "t1", chunkSearchColumns()...)
			expectTableColumns(mock, "t1", chunkSearchColumns()...)
			expectLexemeProbe(mock, "hello", `'hello':1`)
			expectTx(mock, true)
			mock.ExpectQuery(`to_bm25query`).WillReturnRows(
				sqlmock.NewRows([]string{"id", "pagerank_fea", "_score", lexicalFlagField}).
					AddRow("kw", 0, 0.5, true))
			mock.ExpectCommit()
			req := hybridRequest("0.5,0.5", 10, 10, 10)
			req.MatchExprs[2].(*types.FusionExpr).FusionParams["weights"] = weights
			if _, err := engine.Search(context.Background(), req); err != nil {
				t.Fatal(err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
			got := dump.String()
			assertSQLHas(t, got, "to_bm25query")
			assertSQLHas(t, got, "<@>")
			assertSQLHas(t, got, "<=>")
			assertSQLHas(t, got, "* 0.5 +")
			assertSQLHas(t, got, "* 0.5)")
			assertSQLLacks(t, got, "Inf")
			if strings.Contains(strings.ReplaceAll(got, "'NaN'::float8", ""), "NaN") {
				t.Fatalf("SQL must not contain NaN except the NULLIF sentinel:\n%s", got)
			}
		})
	}
}

func chunkSearchColumnsWithLexical() []string {
	return append(chunkSearchColumns(), "_lexical")
}

func fusedProjectionAndOrder(sql string) (proj, order string) {
	const mark = `) AS fused ORDER BY `
	idx := strings.Index(sql, mark)
	if idx < 0 {
		return sql, ""
	}
	return sql[:idx], sql[idx+len(") AS fused "):]
}

func TestSearchHybridKeepsUserLexicalColumn(t *testing.T) {
	db, mock, dump := newSQLCapture(t)
	engine := newEngineWithDB(config.PGVectorConfig{}, db)
	cols := chunkSearchColumnsWithLexical()
	expectTableColumns(mock, "t1", cols...)
	expectTableColumns(mock, "t1", cols...)
	expectLexemeProbe(mock, "hello", `'hello':1`)
	expectTx(mock, true)
	mock.ExpectQuery(`to_bm25query`).WillReturnRows(
		sqlmock.NewRows([]string{"id", "_lexical", "pagerank_fea", "_score", lexicalFlagField}).
			AddRow("kw", "keep-me", 0, 0, true))
	mock.ExpectCommit()
	req := hybridRequest("0.001,1", 2, 10, 10)
	req.SelectFields = []string{"id", "_lexical"}
	result, err := engine.Search(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	got := dump.String()
	proj, order := fusedProjectionAndOrder(got)
	if strings.Count(proj, `AS "_lexical"`) != 1 {
		t.Fatalf("want one user-field projection AS %q, got SQL:\n%s", "_lexical", got)
	}
	if strings.Count(proj, `AS "pgvector.lexical"`) != 1 {
		t.Fatalf("want one marker projection, got SQL:\n%s", got)
	}
	if strings.Contains(order, `ORDER BY "_lexical"`) {
		t.Fatalf("ORDER BY must not use the user field %q:\n%s", "_lexical", got)
	}
	if !strings.Contains(order, `ORDER BY "pgvector.lexical" DESC`) {
		t.Fatalf("ORDER BY missing marker:\n%s", got)
	}
	if len(result.Chunks) != 1 {
		t.Fatalf("chunks = %#v", result.Chunks)
	}
	if stringValue(result.Chunks[0]["_lexical"]) != "keep-me" {
		t.Fatalf("user _lexical = %#v, want keep-me", result.Chunks[0]["_lexical"])
	}
	if _, ok := result.Chunks[0][lexicalFlagField]; ok {
		t.Fatal("pgvector.lexical leaked to the caller")
	}
}

func TestSearchFilterOnlyAndUnscoredKeepUserLexicalColumn(t *testing.T) {
	run := func(t *testing.T, req *types.SearchRequest) {
		t.Helper()
		db, mock, dump := newSQLCapture(t)
		engine := newEngineWithDB(config.PGVectorConfig{}, db)
		cols := chunkSearchColumnsWithLexical()
		expectTableColumns(mock, "t1", cols...)
		mock.ExpectQuery(`SELECT COUNT`).WillReturnRows(
			sqlmock.NewRows([]string{"count"}).AddRow(1))
		expectTableColumns(mock, "t1", cols...)
		expectTx(mock, false)
		mock.ExpectQuery(`SELECT "id", "_lexical"`).WillReturnRows(
			sqlmock.NewRows([]string{"id", "_lexical"}).AddRow("x", "keep-me"))
		mock.ExpectCommit()
		result, err := engine.Search(context.Background(), req)
		if err != nil {
			t.Fatal(err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
		got := dump.String()
		assertSQLLacks(t, got, "pgvector.lexical")
		if len(result.Chunks) != 1 {
			t.Fatalf("chunks = %#v", result.Chunks)
		}
		if stringValue(result.Chunks[0]["_lexical"]) != "keep-me" {
			t.Fatalf("user _lexical = %#v, want keep-me", result.Chunks[0]["_lexical"])
		}
		if _, ok := result.Chunks[0][lexicalFlagField]; ok {
			t.Fatal("pgvector.lexical leaked to the caller")
		}
	}

	t.Run("filter-only", func(t *testing.T) {
		run(t, &types.SearchRequest{
			IndexNames:   []string{"t1"},
			KbIDs:        []string{"kb-1"},
			SelectFields: []string{"id", "_lexical"},
			Limit:        10,
		})
	})
	t.Run("unscored", func(t *testing.T) {
		req := hybridRequest("0,0", 10, 10, 10)
		req.SelectFields = []string{"id", "_lexical"}
		run(t, req)
	})
}

func TestSearchFusionSQLLexicalMarkerOnce(t *testing.T) {
	db, mock, dump := newSQLCapture(t)
	engine := newEngineWithDB(config.PGVectorConfig{}, db)
	expectTableColumns(mock, "t1", chunkSearchColumns()...)
	expectTableColumns(mock, "t1", chunkSearchColumns()...)
	expectLexemeProbe(mock, "hello", `'hello':1`)
	expectTx(mock, true)
	mock.ExpectQuery(`to_bm25query`).WillReturnRows(
		sqlmock.NewRows([]string{"id", "pagerank_fea", "_score", lexicalFlagField}).
			AddRow("kw", 0, 0, true))
	mock.ExpectCommit()
	if _, err := engine.Search(context.Background(), hybridRequest("0.001,1", 2, 10, 10)); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	got := dump.String()
	proj, order := fusedProjectionAndOrder(got)
	if order == "" {
		t.Fatalf("fused ORDER BY missing:\n%s", got)
	}
	if n := strings.Count(proj, `"pgvector.lexical"`); n != 1 {
		t.Fatalf("projection contains pgvector.lexical %d times, want 1:\n%s", n, got)
	}
	if n := strings.Count(order, `"pgvector.lexical"`); n != 1 {
		t.Fatalf("ORDER BY contains pgvector.lexical %d times, want 1:\n%s", n, got)
	}
	assertSQLHas(t, got, `COLLATE "C"`)
}
