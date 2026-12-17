package pgvector

import (
	"context"
	"regexp"
	"strconv"
	"testing"

	"ragflow/internal/server/config"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestPGVectorDimensionDDL(t *testing.T) {
	for _, tc := range []struct {
		dim      int
		typ, ops string
	}{
		{1536, "vector(1536)", "vector_cosine_ops"},
		{3000, "halfvec(3000)", "halfvec_cosine_ops"},
	} {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		e := newEngineWithDB(config.PGVectorConfig{}, db)
		column := "q_" + strconv.Itoa(tc.dim) + "_vec"
		index := regularIndexName("pgv_ddl", column+"_graph")
		columnProbe := "SELECT COUNT(*) FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = $1 AND column_name = $2"
		indexProbe := "SELECT COUNT(*) FROM pg_indexes WHERE schemaname = current_schema() AND tablename = $1 AND indexname = $2"
		mock.ExpectQuery(regexp.QuoteMeta(columnProbe)).WithArgs("pgv_ddl", column).
			WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
		mock.ExpectExec(regexp.QuoteMeta(`ALTER TABLE "pgv_ddl" ADD COLUMN "` + column + `" ` + tc.typ)).
			WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectQuery(regexp.QuoteMeta(columnProbe)).WithArgs("pgv_ddl", column).
			WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
		mock.ExpectQuery(regexp.QuoteMeta(indexProbe)).WithArgs("pgv_ddl", index).
			WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
		mock.ExpectExec(regexp.QuoteMeta(`CREATE INDEX IF NOT EXISTS "` + index + `" ON "pgv_ddl" USING hnsw ("` + column + `" ` + tc.ops + `) WITH (m=16, ef_construction=50)`)).
			WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectQuery(regexp.QuoteMeta(indexProbe)).WithArgs("pgv_ddl", index).
			WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
		if err := e.ensureVectorColumnAndIndex(context.Background(), "pgv_ddl", tc.dim); err != nil {
			t.Fatal(err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
		db.Close()
	}
	e := &Engine{}
	if err := e.ensureVectorColumnAndIndex(context.Background(), "pgv_ddl", 4001); err == nil {
		t.Fatal("expected dimension cap")
	}
}

func TestValidFieldNameRejectsLexicalMarker(t *testing.T) {
	if validFieldName("pgvector.lexical") {
		t.Fatal(`validFieldName("pgvector.lexical") = true, want false`)
	}
	if !validFieldName("_lexical") {
		t.Fatal(`validFieldName("_lexical") = false, want true`)
	}
}

func TestPGVectorBM25DDL(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	e := newEngineWithDB(config.PGVectorConfig{}, db)
	index := regularIndexName("pgv_bm25", "content_ltks_bm25")
	probe := "SELECT COUNT(*) FROM pg_indexes WHERE schemaname = current_schema() AND tablename = $1 AND indexname = $2"
	mock.ExpectQuery(regexp.QuoteMeta(probe)).WithArgs("pgv_bm25", index).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
	mock.ExpectExec(regexp.QuoteMeta(`CREATE INDEX IF NOT EXISTS "` + index + `" ON "pgv_bm25" USING bm25 ("content_ltks") WITH (text_config='simple')`)).
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery(regexp.QuoteMeta(probe)).WithArgs("pgv_bm25", index).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
	if err := e.ensureFullTextIndexes(context.Background(), "pgv_bm25", []string{"content_ltks"}); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
