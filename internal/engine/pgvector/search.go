//
//  Copyright 2026 The InfiniFlow Authors. All Rights Reserved.
//
//  Licensed under the Apache License, Version 2.0 (the "License");
//  you may not use this file except in compliance with the License.
//  You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
//  Unless required by applicable law or agreed to in writing, software
//  distributed under the License is distributed on an "AS IS" BASIS,
//  WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
//  See the License for the specific language governing permissions and
//  limitations under the License.
//

package pgvector

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"ragflow/internal/common"
	"ragflow/internal/engine/types"
)

type searchPlan struct {
	text   *types.MatchTextExpr
	dense  *types.MatchDenseExpr
	fusion *types.FusionExpr
}

var (
	boostSuffixRegex = regexp.MustCompile(`[~^]\d+(?:\.\d+)?`)
	fieldSpecRegex   = regexp.MustCompile(`^(.+?)(?:\^(\d+(?:\.\d+)?))?$`)
	// fullTextFieldNameRegex is the allowlist for MatchTextExpr field names
	// after an optional ^boost is stripped. Anything else is rejected before
	// BM25 SQL is built (F5).
	fullTextFieldNameRegex = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	// tsvectorLexemeRegex captures the lexemes of a tsvector's text rendering:
	// each lexeme is single-quoted with embedded quotes doubled, positions and
	// weights trail the closing quote ('lex':2,4A 'don''t':1).
	tsvectorLexemeRegex = regexp.MustCompile(`'((?:[^']|'')*)'`)
)

// sqlArgs accumulates bound arguments while their $n placeholders are embedded
// in the SQL text, keeping numbering and order in lockstep. Sub-clauses built
// standalone (filters, CTEs) are spliced in through embedFilter, which shifts
// their placeholders past everything already consumed.
type sqlArgs struct {
	values []interface{}
}

// add appends values and returns the 1-based placeholder index of the last
// one appended.
func (s *sqlArgs) add(values ...interface{}) int {
	s.values = append(s.values, values...)
	return len(s.values)
}

// embedFilter splices a standalone filter fragment into this statement:
// its $n placeholders are shifted past the arguments already consumed, and
// its arguments are appended in matching order.
func (s *sqlArgs) embedFilter(filterSQL string, filterArgs []interface{}) string {
	shifted := shiftPlaceholders(filterSQL, len(s.values))
	s.values = append(s.values, filterArgs...)
	return shifted
}

// Search executes filter, full-text, vector, or hybrid search. Chunk and skill
// tables use pg_textsearch BM25 indexes; memory tables use PostgreSQL
// to_tsquery/ts_rank over tokenized content. The vector scan keeps a bare
// distance ORDER BY so HNSW remains eligible.
func (e *Engine) Search(ctx context.Context, req *types.SearchRequest) (*types.SearchResult, error) {
	if req == nil || len(req.IndexNames) == 0 {
		return nil, fmt.Errorf("index names cannot be empty")
	}
	types.LogSearchRequest("PGVector", req)
	plan := parseSearchPlan(req.MatchExprs)
	if plan.fusion != nil {
		textW, vectorW, ok := parseFusionWeights(plan.fusion)
		if ok {
			// Evaluate both gates before clearing anything. A malformed pair
			// (ok=false) keeps both legs, matching fusionVectorWeight's 0.5
			// fallback. Valid "0,0" / "0,-1" turn both off and take
			// searchTable's default: searchFilterOnly (search.go:209-210).
			textOn := plan.text != nil && textW > 0
			vecOn := plan.dense != nil && vectorW > 0
			if !textOn {
				plan.text = nil
			}
			if !vecOn {
				plan.dense = nil
			}
			if !textOn || !vecOn {
				plan.fusion = nil
			}
		}
	}

	tableNames := uniqueStrings(req.IndexNames)
	mergeTables := len(tableNames) > 1
	candidateLimit := globalSearchCandidateLimit(req)
	effectivePlan := plan
	if mergeTables {
		effectivePlan = expandSearchPlan(plan, candidateLimit)
	}
	hiddenSortFields := searchHiddenSortFields(req, mergeTables)
	scored := effectivePlan.text != nil || effectivePlan.dense != nil

	// Single-table searches page inside each SQL statement. Multi-table
	// searches window only once, on the merged set: every table returns the
	// whole candidate range (LIMIT offset+limit OFFSET 0) and
	// mergeSearchChunks applies req's page window after merging — a
	// per-table OFFSET would skip rows that belong in the global window.
	tableOffset := max(req.Offset, 0)
	tableLimit := positiveOr(req.Limit, 30)
	if mergeTables {
		tableLimit = tableOffset + tableLimit
		tableOffset = 0
	}

	result := &types.SearchResult{Chunks: []map[string]interface{}{}}
	for _, tableName := range tableNames {
		if err := validateIdentifier(tableName); err != nil {
			return nil, err
		}
		columns, err := e.listTableColumns(ctx, tableName)
		if err != nil {
			return nil, err
		}
		if len(columns) == 0 {
			continue
		}
		kind := tableKind(tableName, req.KbIDs...)
		output := buildSearchOutput(req.SelectFields, kind, columns, scored, hiddenSortFields)
		if len(output) == 0 {
			continue
		}
		if kind == "memory" && effectivePlan.dense != nil {
			// Memory fusion computes the vector score on the CTE rows, so the
			// vector column must be selected even when not requested.
			column := effectivePlan.dense.VectorColumnName
			if _, exists := columns[column]; exists && !containsString(output, column) {
				output = append(output, column)
			}
		}
		condition := copyMap(req.Filter)
		if kind == "memory" {
			if len(req.KbIDs) > 0 {
				condition["memory_id"] = req.KbIDs
			}
			if _, present := condition["must_not"]; !present {
				condition["must_not"] = map[string]interface{}{"exists": "forget_at"}
			}
		} else if kind == "chunk" && len(req.KbIDs) > 0 {
			condition["kb_id"] = req.KbIDs
		}
		chunks, total, err := e.searchTable(ctx, tableName, kind, columns, output, condition, req, tableOffset, tableLimit, effectivePlan)
		if err != nil {
			return nil, err
		}
		result.Chunks = append(result.Chunks, chunks...)
		result.Total += total
	}
	if result.Total == 0 {
		result.Total = int64(len(result.Chunks))
	}
	if mergeTables {
		result.Chunks = mergeSearchChunks(result.Chunks, req, scored)
		for _, chunk := range result.Chunks {
			for _, field := range hiddenSortFields {
				delete(chunk, field)
			}
		}
	} else if scored {
		// Python connector post-processing: every scored result is re-sorted by
		// score + pagerank (the ES rescore equivalent) and cut to the limit.
		sortScoredChunks(result.Chunks)
	}
	stripLexicalFlags(result.Chunks)
	return result, nil
}

// searchTable runs one table's query. offset/limit form the per-table SQL
// window: req's page in single-table mode, the whole candidate range in merge
// mode, where mergeSearchChunks applies the page window after merging.
func (e *Engine) searchTable(ctx context.Context, tableName, kind string, columns map[string]columnMeta, output []string, condition map[string]interface{}, req *types.SearchRequest, offset, limit int, plan searchPlan) ([]map[string]interface{}, int64, error) {
	filterSQL, filterArgs, err := buildFilter(condition, kind, columns)
	if err != nil {
		return nil, 0, err
	}

	switch {
	case plan.text != nil && plan.dense != nil:
		if kind == "memory" {
			return e.searchMemoryFusion(ctx, tableName, kind, output, filterSQL, filterArgs, offset, limit, plan)
		}
		return e.searchFusion(ctx, tableName, kind, output, filterSQL, filterArgs, offset, limit, plan)
	case plan.dense != nil:
		return e.searchVector(ctx, tableName, kind, output, filterSQL, filterArgs, offset, limit, plan.dense)
	case plan.text != nil:
		if kind == "memory" {
			return e.searchMemoryFullText(ctx, tableName, kind, output, filterSQL, filterArgs, offset, limit, plan.text)
		}
		return e.searchFullText(ctx, tableName, kind, output, filterSQL, filterArgs, offset, limit, plan)
	default:
		return e.searchFilterOnly(ctx, tableName, kind, output, filterSQL, filterArgs, req, offset, limit)
	}
}

// buildSearchOutput projects requested fields onto the table's live columns,
// keeping only what exists (get_fields fills the gaps with nil on read),
// always selecting the row identifier, and adding pagerank_fea for scored
// chunk searches so the post-sort can fold it into the score.
func buildSearchOutput(selectFields []string, kind string, columns map[string]columnMeta, scored bool, hiddenSortFields []string) []string {
	allColumns := false
	fields := make([]string, 0, len(selectFields)+3)
	for _, field := range selectFields {
		switch field {
		case "_score":
			continue
		case "*":
			allColumns = true
		default:
			fields = append(fields, field)
		}
	}
	if allColumns {
		return []string{"*"}
	}
	if kind == "memory" {
		for i, field := range fields {
			if field == "content_embed" {
				fields[i] = memoryVectorColumn(columns)
				continue
			}
			fields[i] = mapMemoryField(field)
		}
	}
	fields = append(fields, identifierColumn(kind))
	if scored && kind == "chunk" {
		fields = append(fields, "pagerank_fea")
	}
	fields = append(fields, hiddenSortFields...)
	output := make([]string, 0, len(fields))
	for _, field := range fields {
		if field == "" {
			continue
		}
		if _, exists := columns[field]; exists && !containsString(output, field) {
			output = append(output, field)
		}
	}
	return output
}

// selectFieldsSQL renders the SELECT list, quoting every field and passing
// "*" through untouched.
func selectFieldsSQL(output []string) string {
	quoted := make([]string, len(output))
	for i, field := range output {
		if field == "*" {
			quoted[i] = "*"
			continue
		}
		quoted[i] = quoteIdent(field)
	}
	return strings.Join(quoted, ", ")
}

// expandOutputIfStar materializes a "*" selection into the live column list
// for queries that must enumerate fields (the fusion COALESCE projection).
func expandOutputIfStar(output []string, columns map[string]columnMeta) []string {
	if len(output) != 1 || output[0] != "*" {
		return output
	}
	names := make([]string, 0, len(columns))
	for column := range columns {
		names = append(names, column)
	}
	sort.Strings(names)
	return names
}

// searchFullText runs the keyword path: a ranked full-text CTE wrapped in a
// query that applies the SQL window over the ranking order.
func (e *Engine) searchFullText(ctx context.Context, tableName, kind string, output []string, filterSQL string, filterArgs []interface{}, offset, limit int, plan searchPlan) ([]map[string]interface{}, int64, error) {
	fulltextLimit := fullTextLimit(plan, limit)
	args := &sqlArgs{}
	cte, err := e.fullTextCTE(ctx, tableName, kind, output, filterSQL, filterArgs, plan.text, fulltextLimit, args)
	if err != nil {
		return nil, 0, err
	}
	query := fmt.Sprintf("SELECT * FROM (%s) AS ranked ORDER BY _score DESC LIMIT %d OFFSET %d", cte, limit, offset)
	rows, err := e.queryRows(ctx, query, args.values...)
	if err != nil {
		return nil, 0, fmt.Errorf("pgvector: fulltext search %s: %w", tableName, err)
	}
	chunks := decodeRows(rows, kind)
	return chunks, int64(len(chunks)), nil
}

// fullTextCTE builds the BM25 candidate scan for chunk and skill tables.
// Separate field scans are combined and deduplicated by row identifier.
func (e *Engine) fullTextCTE(ctx context.Context, tableName, kind string, output []string, filterSQL string, filterArgs []interface{}, text *types.MatchTextExpr, fulltextLimit int, args *sqlArgs) (string, error) {
	fields, weights := parseFullTextFields(text)
	if len(fields) == 0 {
		return "", fmt.Errorf("pgvector: fulltext expression carries no fields")
	}
	if err := validateFullTextFields(fields); err != nil {
		return "", err
	}
	fieldsExpr := selectFieldsSQL(output)
	query := fullTextQuery(text)
	minimumShouldMatch := formatMinimumShouldMatch(text)
	idColumn := identifierColumn(kind)

	return e.pgFullTextCTE(ctx, tableName, idColumn, fieldsExpr, fields, weights, filterSQL, filterArgs, query, minimumShouldMatch, fulltextLimit, args)
}

// pgFullTextCTE ranks each field with its explicitly named BM25 index.
// Boolean filtering retains the existing all-terms-at-100%, any-term-otherwise rule.
func (e *Engine) pgFullTextCTE(ctx context.Context, tableName, idColumn, fieldsExpr string, fields, weights []string, filterSQL string, filterArgs []interface{}, query, minimumShouldMatch string, fulltextLimit int, args *sqlArgs) (string, error) {
	terms, err := e.pgQueryLexemes(ctx, query)
	if err != nil {
		return "", err
	}
	if len(terms) == 0 {
		terms = fullTextTerms(query)
	}
	if len(terms) == 0 {
		terms = []string{query}
	}
	joiner := " OR "
	if minimumShouldMatchCoversAllTerms(minimumShouldMatch, len(terms)) {
		joiner = " AND "
	}
	branches := make([]string, 0, len(fields))
	perColumnLimit := fulltextLimit
	if len(fields) > 1 {
		perColumnLimit = max(fulltextLimit*2, 1)
	}
	for i, field := range fields {
		filterPart := args.embedFilter(filterSQL, filterArgs)
		matches := make([]string, 0, len(terms))
		for _, term := range terms {
			n := args.add(term)
			matches = append(matches, fmt.Sprintf("%s @@ plainto_tsquery('simple', $%d)", quoteIdent(field), n))
		}
		indexName := regularIndexName(tableName, field+"_bm25")
		queryN := args.add(query)
		indexN := args.add(indexName)
		distance := fmt.Sprintf("%s <@> to_bm25query($%d, $%d)", quoteIdent(field), queryN, indexN)
		branches = append(branches, fmt.Sprintf("(SELECT %s, (-1 * (%s) * %s) AS _score FROM %s WHERE (%s) AND (%s) ORDER BY %s ASC LIMIT %d)",
			fieldsExpr, distance, weights[i], quoteIdent(tableName), filterPart, strings.Join(matches, joiner), distance, perColumnLimit))
	}
	if len(branches) == 1 {
		return strings.TrimPrefix(strings.TrimSuffix(branches[0], ")"), "("), nil
	}
	return fmt.Sprintf(`SELECT %s, _score FROM (SELECT DISTINCT ON (%s) %s, _score FROM (%s) AS unioned ORDER BY %s, _score DESC) AS deduped ORDER BY _score DESC LIMIT %d`,
		fieldsExpr, quoteIdent(idColumn), fieldsExpr, strings.Join(branches, " UNION ALL "), quoteIdent(idColumn), fulltextLimit), nil
}

// pgQueryLexemes derives the query's terms from the server's own
// cn_tokenizer parse — the same parse the GIN index applies to the columns —
// by rendering the query's tsvector and reading its lexemes back. Whitespace
// splitting cannot stand in: a CJK query typically carries no spaces, so all
// of its lexemes would stay AND-joined inside one plainto_tsquery and the OR
// relaxation below 100% minimum_should_match would never engage.
func (e *Engine) pgQueryLexemes(ctx context.Context, query string) ([]string, error) {
	rows, err := e.queryRows(ctx, "SELECT to_tsvector('simple', $1)::text AS lexemes", query)
	if err != nil {
		return nil, fmt.Errorf("pgvector: parse fulltext query: %w", err)
	}
	if len(rows) == 0 {
		return nil, nil
	}
	return parseTSVectorLexemes(stringValue(rows[0]["lexemes"])), nil
}

// parseTSVectorLexemes extracts the lexemes from a tsvector's text rendering,
// unescaping doubled single quotes; the positions and weights trailing each
// closing quote are skipped.
func parseTSVectorLexemes(rendered string) []string {
	matches := tsvectorLexemeRegex.FindAllStringSubmatch(rendered, -1)
	lexemes := make([]string, 0, len(matches))
	for _, match := range matches {
		lexeme := strings.TrimSpace(strings.ReplaceAll(match[1], "''", "'"))
		if lexeme != "" && !containsString(lexemes, lexeme) {
			lexemes = append(lexemes, lexeme)
		}
	}
	return lexemes
}

// fullTextTerms splits the stripped full-text query into plaintext terms. It
// is only the fallback for a server parse that yields nothing (stopword-only
// queries); the primary term derivation is pgQueryLexemes, and each term is
// bound through plainto_tsquery verbatim either way.
func fullTextTerms(query string) []string {
	return strings.Fields(query)
}

// minimumShouldMatchCoversAllTerms reports whether the minimum_should_match
// option demands every query term — the one case a tsquery can express
// exactly (terms AND-joined). Lower percentages and lower counts degrade to
// OR: PostgreSQL text search has no partial minimum.
func minimumShouldMatchCoversAllTerms(minimumShouldMatch string, terms int) bool {
	value := strings.TrimSpace(minimumShouldMatch)
	if strings.HasSuffix(value, "%") {
		percent, err := strconv.ParseFloat(strings.TrimSuffix(value, "%"), 64)
		return err == nil && percent >= 100
	}
	count, err := strconv.Atoi(value)
	return err == nil && terms > 0 && count >= terms
}

// fullTextLimit scales the bm25 recall up to the fusion topn: the text expr's
// own topn (100, fixed by FulltextQueryer) starves the weighted sum when the
// request topk is large.
func fullTextLimit(plan searchPlan, limit int) int {
	fulltextLimit := positiveOr(plan.text.TopN, limit)
	if plan.fusion != nil {
		fulltextLimit = max(fulltextLimit, positiveOr(plan.fusion.TopN, limit))
	}
	return fulltextLimit
}

// searchVector runs the dense path over the expression's q_N_vec column,
// ordered by distance-derived similarity.
func (e *Engine) searchVector(ctx context.Context, tableName, kind string, output []string, filterSQL string, filterArgs []interface{}, offset, limit int, dense *types.MatchDenseExpr) ([]map[string]interface{}, int64, error) {
	if err := validateVectorExpr(dense); err != nil {
		return nil, 0, err
	}
	vector, err := encodeVector(dense.EmbeddingData)
	if err != nil {
		return nil, 0, err
	}
	args := &sqlArgs{}
	cte, err := e.vectorCTE(tableName, output, filterSQL, filterArgs, dense, positiveOr(dense.TopN, limit), denseSimilarity(dense), vector, args)
	if err != nil {
		return nil, 0, err
	}
	query := fmt.Sprintf("SELECT * FROM (%s) AS candidates ORDER BY _score DESC LIMIT %d OFFSET %d", cte, limit, offset)
	rows, err := e.queryRowsKNN(ctx, query, args.values...)
	if err != nil {
		return nil, 0, fmt.Errorf("pgvector: vector search %s: %w", tableName, err)
	}
	chunks := decodeRows(rows, kind)
	return chunks, int64(len(chunks)), nil
}

// vectorCTE builds the pure KNN scan. The distance expression never enters an
// inner WHERE and the inner ORDER BY is the bare column: either would make the
// planner fall back to a sequential scan and bypass HNSW.
// The similarity threshold is applied outside the KNN scan.
func (e *Engine) vectorCTE(tableName string, output []string, filterSQL string, filterArgs []interface{}, dense *types.MatchDenseExpr, topn int, threshold float64, vector string, args *sqlArgs) (string, error) {
	if err := validateVectorExpr(dense); err != nil {
		return "", err
	}
	filterPart := args.embedFilter(filterSQL, filterArgs)
	first := args.add(vector)
	second := args.add(vector)
	column := quoteIdent(dense.VectorColumnName)
	scoreExpr := fmt.Sprintf("(1 - (%s %s $%d))", column, e.distanceOp(), first)
	inner := fmt.Sprintf("SELECT %s, %s AS _score FROM %s WHERE %s ORDER BY %s %s $%d LIMIT %d",
		selectFieldsSQL(output), scoreExpr, quoteIdent(tableName), filterPart, column, e.distanceOp(), second, topn)
	thresholdPlaceholder := args.add(threshold)
	return fmt.Sprintf("SELECT * FROM (%s) AS knn WHERE _score >= $%d", inner, thresholdPlaceholder), nil
}

// searchFusion runs the hybrid path: full-text and vector candidates scored
// and combined by the weighted-fusion formula.
func (e *Engine) searchFusion(ctx context.Context, tableName, kind string, output []string, filterSQL string, filterArgs []interface{}, offset, limit int, plan searchPlan) ([]map[string]interface{}, int64, error) {
	if err := validateVectorExpr(plan.dense); err != nil {
		return nil, 0, err
	}
	vector, err := encodeVector(plan.dense.EmbeddingData)
	if err != nil {
		return nil, 0, err
	}
	columns, err := e.listTableColumns(ctx, tableName)
	if err != nil {
		return nil, 0, err
	}
	output = expandOutputIfStar(output, columns)
	args := &sqlArgs{}
	fulltextSQL, err := e.fullTextCTE(ctx, tableName, kind, output, filterSQL, filterArgs, plan.text, fullTextLimit(plan, limit), args)
	if err != nil {
		return nil, 0, err
	}
	vectorSQL, err := e.vectorCTE(tableName, output, filterSQL, filterArgs, plan.dense, positiveOr(plan.dense.TopN, limit), denseSimilarity(plan.dense), vector, args)
	if err != nil {
		return nil, 0, err
	}

	query := e.buildFusionSQL(tableName, kind, output, fulltextSQL, vectorSQL, vector, plan, offset, limit, args)
	rows, err := e.queryRowsKNN(ctx, query, args.values...)
	if err != nil {
		return nil, 0, fmt.Errorf("pgvector: fusion search %s: %w", tableName, err)
	}
	chunks := decodeRows(rows, kind)
	return chunks, int64(len(chunks)), nil
}

const lexicalFlagField = "pgvector.lexical"

// buildFusionSQL is the hybrid SELECT: independent BM25 and KNN CTEs, a
// FULL OUTER JOIN on id, and a point lookup on the chunk table for the
// cosine of text-CTE rows the vector CTE missed. That lookup is never an
// ORDER BY over the table, so it cannot change the vector CTE's HNSW plan.
// When both legs ran, lexical matches (strictly positive BM25) sort first.
func (e *Engine) buildFusionSQL(tableName, kind string, output []string, fulltextSQL, vectorSQL, vector string, plan searchPlan, offset, limit int, args *sqlArgs) string {
	textWeight, vectorWeight := fusionScoringWeights(plan.fusion)
	threshold := denseSimilarity(plan.dense)
	idColumn := quoteIdent(identifierColumn(kind))
	vectorCol := quoteIdent(plan.dense.VectorColumnName)
	txt := "(COALESCE(a._score, 0) / COALESCE(NULLIF((SELECT MAX(_score) FROM filter_fulltext), 0), 1))"
	fallbackN := args.add(vector)
	threshN := args.add(threshold)
	// Correlated pkey lookup, not a LEFT JOIN of the chunk table: Postgres
	// would otherwise Merge-join every fused row against the whole heap
	// (F-2). The subquery is bound to a.id, so it runs only for text-CTE
	// rows; vector-only rows keep b._score.
	// Undefined cosine (zero-vector placeholder) is NaN; NULLIF maps it to
	// NULL so the threshold CASE contributes 0 instead of ranking it first.
	fallbackSim := fmt.Sprintf("(SELECT NULLIF(1 - (t.%s %s $%d), 'NaN'::float8) FROM %s t WHERE t.%s = a.%s)",
		vectorCol, e.distanceOp(), fallbackN, quoteIdent(tableName), idColumn, idColumn)
	knnScore := "NULLIF(b._score, 'NaN'::float8)"
	vecRaw := fmt.Sprintf("COALESCE(%s, CASE WHEN a.%s IS NOT NULL THEN %s END)", knnScore, idColumn, fallbackSim)
	vec := fmt.Sprintf("(CASE WHEN %s >= $%d THEN %s ELSE 0 END)", vecRaw, threshN, vecRaw)
	fused := fmt.Sprintf("COALESCE(NULLIF((%s * %s + %s * %s), 'NaN'::float8), 0)", txt, formatFloat(textWeight), vec, formatFloat(vectorWeight))
	lexical := "(a._score IS NOT NULL AND a._score > 0)"
	projection := make([]string, 0, len(output)+2)
	for _, field := range output {
		projection = append(projection, fmt.Sprintf("COALESCE(a.%s, b.%s) AS %s", quoteIdent(field), quoteIdent(field), quoteIdent(field)))
	}
	projection = append(projection, fused+" AS _score", lexical+" AS "+quoteIdent(lexicalFlagField))
	fusionTopN := 0
	if plan.fusion != nil {
		fusionTopN = plan.fusion.TopN
	}
	rankTerm := "0"
	if containsString(output, "pagerank_fea") {
		rankTerm = fmt.Sprintf("COALESCE(%s, 0)", quoteIdent("pagerank_fea"))
	}
	// ORDER BY must use the fused projection, not a._score/b._score: a bare
	// `_score` in an expression is ambiguous across the FULL OUTER JOIN.
	return fmt.Sprintf(
		"WITH filter_fulltext AS (%s), filter_vector AS (%s) SELECT * FROM (SELECT %s FROM filter_fulltext a FULL OUTER JOIN filter_vector b ON a.%s = b.%s) AS fused ORDER BY %s DESC, (_score + %s) DESC, %s COLLATE \"C\" ASC LIMIT %d OFFSET %d",
		fulltextSQL, vectorSQL, strings.Join(projection, ", "),
		idColumn, idColumn,
		quoteIdent(lexicalFlagField), rankTerm, idColumn,
		minPositive(limit, fusionTopN), offset)
}

// searchMemoryFullText matches memory content with the built-in tsvector
// machinery ('simple' dictionary) over tokenized_content_ltks — the
// fine-grained token column, the ES engine's memory search field — the path
// memory tables use since they carry no full-text index; ts_rank is naturally
// ~[0,1].
func (e *Engine) searchMemoryFullText(ctx context.Context, tableName, kind string, output []string, filterSQL string, filterArgs []interface{}, offset, limit int, text *types.MatchTextExpr) ([]map[string]interface{}, int64, error) {
	tsquery := memoryTSQuery(text)
	if tsquery == "" {
		return []map[string]interface{}{}, 0, nil
	}
	args := &sqlArgs{}
	filterPart := args.embedFilter(filterSQL, filterArgs)
	match := fmt.Sprintf("to_tsvector('simple', COALESCE(tokenized_content_ltks, '')) @@ to_tsquery('simple', $%d)", args.add(tsquery))
	score := fmt.Sprintf("ts_rank(to_tsvector('simple', COALESCE(tokenized_content_ltks, '')), to_tsquery('simple', $%d))", args.add(tsquery))
	query := fmt.Sprintf("SELECT %s, %s AS _score FROM %s WHERE %s AND %s ORDER BY _score DESC LIMIT %d OFFSET %d",
		selectFieldsSQL(output), score, quoteIdent(tableName), filterPart, match, limit, offset)
	rows, err := e.queryRows(ctx, query, args.values...)
	if err != nil {
		return nil, 0, fmt.Errorf("pgvector: memory fulltext search %s: %w", tableName, err)
	}
	chunks := decodeRows(rows, kind)
	return chunks, int64(len(chunks)), nil
}

// searchMemoryFusion computes both signals on the same candidate rows (the
// Python memory connector contract): text-matching rows are scored with
// ts_rank * textWeight + similarity * vectorWeight, then filtered by the
// vector threshold. No bm25 normalization — ts_rank is already ~[0,1].
func (e *Engine) searchMemoryFusion(ctx context.Context, tableName, kind string, output []string, filterSQL string, filterArgs []interface{}, offset, limit int, plan searchPlan) ([]map[string]interface{}, int64, error) {
	if err := validateVectorExpr(plan.dense); err != nil {
		return nil, 0, err
	}
	tsquery := memoryTSQuery(plan.text)
	if tsquery == "" {
		return []map[string]interface{}{}, 0, nil
	}
	vector, err := encodeVector(plan.dense.EmbeddingData)
	if err != nil {
		return nil, 0, err
	}
	textWeight, vectorWeight := fusionScoringWeights(plan.fusion)
	threshold := denseSimilarity(plan.dense)
	column := quoteIdent(plan.dense.VectorColumnName)
	numCandidates := positiveOr(plan.dense.TopN, limit) + positiveOr(plan.text.TopN, limit)

	args := &sqlArgs{}
	filterPart := args.embedFilter(filterSQL, filterArgs)
	match := fmt.Sprintf("to_tsvector('simple', COALESCE(tokenized_content_ltks, '')) @@ to_tsquery('simple', $%d)", args.add(tsquery))
	score := fmt.Sprintf("(ts_rank(to_tsvector('simple', COALESCE(tokenized_content_ltks, '')), to_tsquery('simple', $%d)) * %s + (1 - (%s %s $%d)) * %s)",
		args.add(tsquery), formatFloat(textWeight), column, e.distanceOp(), args.add(vector), formatFloat(vectorWeight))
	inner := fmt.Sprintf("SELECT %s, %s AS _score FROM %s WHERE %s AND %s LIMIT %d",
		selectFieldsSQL(output), score, quoteIdent(tableName), filterPart, match, numCandidates)
	outerVector := fmt.Sprintf("(1 - (%s %s $%d))", column, e.distanceOp(), args.add(vector))
	thresholdPlaceholder := args.add(threshold)
	query := fmt.Sprintf("SELECT * FROM (%s) AS candidates WHERE %s >= $%d ORDER BY _score DESC LIMIT %d OFFSET %d",
		inner, outerVector, thresholdPlaceholder, limit, offset)
	rows, err := e.queryRows(ctx, query, args.values...)
	if err != nil {
		return nil, 0, fmt.Errorf("pgvector: memory fusion search %s: %w", tableName, err)
	}
	chunks := decodeRows(rows, kind)
	return chunks, int64(len(chunks)), nil
}

// searchFilterOnly serves requests with no text or vector expression: one
// COUNT for the total plus one filtered, ordered select for the page.
func (e *Engine) searchFilterOnly(ctx context.Context, tableName, kind string, output []string, filterSQL string, filterArgs []interface{}, req *types.SearchRequest, offset, limit int) ([]map[string]interface{}, int64, error) {
	identifier := quoteIdent(identifierColumn(kind))
	var count int64
	if err := e.db.QueryRowContext(ctx,
		fmt.Sprintf("SELECT COUNT(%s) FROM %s WHERE %s", identifier, quoteIdent(tableName), filterSQL),
		filterArgs...).Scan(&count); err != nil {
		return nil, 0, fmt.Errorf("pgvector: count %s: %w", tableName, err)
	}
	if count == 0 {
		return []map[string]interface{}{}, 0, nil
	}
	columns, err := e.listTableColumns(ctx, tableName)
	if err != nil {
		return nil, 0, err
	}
	orderSQL, err := buildOrderBy(req.OrderBy, kind, columns)
	if err != nil {
		return nil, 0, err
	}
	query := fmt.Sprintf("SELECT %s FROM %s WHERE %s%s LIMIT %d OFFSET %d",
		selectFieldsSQL(output), quoteIdent(tableName), filterSQL, orderSQL, limit, offset)
	rows, err := e.queryRows(ctx, query, filterArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("pgvector: filter search %s: %w", tableName, err)
	}
	return decodeRows(rows, kind), count, nil
}

// buildSearchOutput helper: memory content_embed maps to whatever vector
// column the table actually carries.
func memoryVectorColumn(columns map[string]columnMeta) string {
	best := ""
	for column := range columns {
		if vectorDimRegex.MatchString(column) && (best == "" || column < best) {
			best = column
		}
	}
	return best
}

// buildOrderBy renders the ORDER BY clause, mapping memory field names to
// columns and rejecting sort fields the table does not carry.
func buildOrderBy(orderBy *types.OrderByExpr, kind string, columns map[string]columnMeta) (string, error) {
	if orderBy == nil || len(orderBy.Fields) == 0 {
		return "", nil
	}
	parts := make([]string, 0, len(orderBy.Fields))
	for _, order := range orderBy.Fields {
		column := order.Field
		if kind == "memory" {
			column = mapMemoryField(column)
		}
		if _, exists := columns[column]; !exists {
			return "", fmt.Errorf("pgvector: unknown order field: %s", order.Field)
		}
		expression := quoteIdent(column)
		if integerArrayColumns[column] {
			expression = fmt.Sprintf("(SELECT AVG(element) FROM unnest(%s) AS element)", expression)
		}
		direction := "ASC"
		if order.Type == types.SortDesc {
			direction = "DESC"
		}
		parts = append(parts, expression+" "+direction)
	}
	return " ORDER BY " + strings.Join(parts, ", "), nil
}

// fullTextQuery strips the ~N/^N boost suffixes the query builder appends for
// Elasticsearch. Field weights are applied when BM25 scores are combined.
func fullTextQuery(text *types.MatchTextExpr) string {
	return boostSuffixRegex.ReplaceAllString(text.MatchingText, "")
}

// parseFullTextFields splits "name^weight" field specifications into field
// names and weight strings, skipping entries that carry no name.
func parseFullTextFields(text *types.MatchTextExpr) ([]string, []string) {
	if len(text.Fields) == 0 {
		return nil, nil
	}
	fields := make([]string, 0, len(text.Fields))
	weights := make([]string, 0, len(text.Fields))
	for _, specification := range text.Fields {
		match := fieldSpecRegex.FindStringSubmatch(specification)
		if match == nil || match[1] == "" {
			continue
		}
		weight := match[2]
		if weight == "" {
			weight = "1"
		}
		fields = append(fields, match[1])
		weights = append(weights, weight)
	}
	return fields, weights
}

// validateFullTextFields rejects field names that are not a plain SQL
// identifier after ^boost is stripped, before any BM25 SQL is built.
func validateFullTextFields(fields []string) error {
	for _, field := range fields {
		if !fullTextFieldNameRegex.MatchString(field) {
			return fmt.Errorf("pgvector: invalid fulltext field %q", field)
		}
	}
	return nil
}

// formatMinimumShouldMatch renders the minimum_should_match option in the
// percent form the SQL full-text rank formula expects.
func formatMinimumShouldMatch(text *types.MatchTextExpr) string {
	if text.ExtraOptions == nil {
		return "0%"
	}
	switch value := text.ExtraOptions["minimum_should_match"].(type) {
	case float64:
		return common.FormatMinimumShouldMatchPercent(value)
	case float32:
		return common.FormatMinimumShouldMatchPercent(float64(value))
	case int:
		return common.FormatMinimumShouldMatchPercent(float64(value))
	case string:
		if value != "" {
			return value
		}
	}
	return "0%"
}

// memoryTSQuery builds the 'simple' to_tsquery operand. The query runs
// through the same tokenize/fine-grain pipeline as the
// tokenized_content_ltks column it is matched against (gracefully degrading
// to the raw text when the tokenizer is unavailable), so multi-word and CJK
// queries split on the same boundaries the stored content did; tsquery
// operator characters are then stripped per token and the tokens AND-joined.
func memoryTSQuery(text *types.MatchTextExpr) string {
	query := ""
	if text.ExtraOptions != nil {
		query = strings.TrimSpace(stringValue(text.ExtraOptions["original_query"]))
	}
	if query == "" {
		query = boostSuffixRegex.ReplaceAllString(text.MatchingText, "")
	}
	tokenized := tokenizeMemoryContent(query)
	words := strings.FieldsFunc(tokenized, func(r rune) bool { return r == ' ' || r == '\t' || r == '\n' })
	operands := make([]string, 0, len(words))
	for _, word := range words {
		word = strings.Map(func(r rune) rune {
			switch r {
			case '&', '|', '!', '(', ')', ':', '*', '\\', '\'', '"':
				return -1
			}
			return r
		}, word)
		if word != "" {
			operands = append(operands, word)
		}
	}
	return strings.Join(operands, " & ")
}

// parseSearchPlan flattens the match expression list into the text, dense,
// and fusion expressions the SQL search paths consume.
func parseSearchPlan(expressions []interface{}) searchPlan {
	var plan searchPlan
	for _, expression := range expressions {
		switch value := expression.(type) {
		case string:
			if value != "" {
				plan.text = &types.MatchTextExpr{MatchingText: value}
			}
		case *types.MatchTextExpr:
			if value != nil && value.MatchingText != "" {
				plan.text = value
			}
		case *types.MatchDenseExpr:
			if value != nil && len(value.EmbeddingData) > 0 {
				plan.dense = value
			}
		case *types.FusionExpr:
			plan.fusion = value
		}
	}
	return plan
}

// validateVectorExpr rejects empty, non-float, or malformed vector
// expressions before any SQL is built from them.
func validateVectorExpr(dense *types.MatchDenseExpr) error {
	if dense == nil || len(dense.EmbeddingData) == 0 {
		return fmt.Errorf("vector expression is empty")
	}
	if dense.EmbeddingDataType != "" && dense.EmbeddingDataType != "float" {
		return fmt.Errorf("embedding data type %q is not float", dense.EmbeddingDataType)
	}
	if !vectorDimRegex.MatchString(dense.VectorColumnName) {
		return fmt.Errorf("invalid vector column: %s", dense.VectorColumnName)
	}
	return nil
}

// denseSimilarity extracts the similarity threshold from the expression's
// extra options.
func denseSimilarity(dense *types.MatchDenseExpr) float64 {
	if dense.ExtraOptions != nil {
		switch value := dense.ExtraOptions["similarity"].(type) {
		case float64:
			return value
		case float32:
			return float64(value)
		case int:
			return float64(value)
		}
	}
	return 0
}

// parseFusionWeights reads a "text,vector" pair. ok is true only when there
// are exactly two tokens and both parse as finite floats. NaN and ±Inf are
// malformed so they never reach formatFloat or the SQL text.
func parseFusionWeights(fusion *types.FusionExpr) (textW, vectorW float64, ok bool) {
	if fusion == nil || fusion.FusionParams == nil {
		return 0, 0, false
	}
	parts := strings.Split(stringValue(fusion.FusionParams["weights"]), ",")
	if len(parts) != 2 {
		return 0, 0, false
	}
	textW, err1 := strconv.ParseFloat(strings.TrimSpace(parts[0]), 64)
	vectorW, err2 := strconv.ParseFloat(strings.TrimSpace(parts[1]), 64)
	if err1 != nil || err2 != nil {
		return 0, 0, false
	}
	if math.IsNaN(textW) || math.IsInf(textW, 0) || math.IsNaN(vectorW) || math.IsInf(vectorW, 0) {
		return 0, 0, false
	}
	return textW, vectorW, true
}

// fusionVectorWeight reads the vector side of a "text,vector" fusion weight
// pair, defaulting to an even split on any malformed input.
func fusionVectorWeight(fusion *types.FusionExpr) float64 {
	_, vectorW, ok := parseFusionWeights(fusion)
	if !ok {
		return 0.5
	}
	return vectorW
}

// clampFusionVectorWeight bounds a parsed vector weight to [0, 1] for the
// scoring formula. Gates still use the unclamped parsed values.
func clampFusionVectorWeight(vectorW float64) float64 {
	switch {
	case vectorW < 0:
		return 0
	case vectorW > 1:
		return 1
	default:
		return vectorW
	}
}

// fusionScoringWeights is the (text, vector) pair used in the fused score:
// vector weight clamped to [0, 1], text weight 1 minus that clamp.
func fusionScoringWeights(fusion *types.FusionExpr) (textWeight, vectorWeight float64) {
	vectorWeight = clampFusionVectorWeight(fusionVectorWeight(fusion))
	return 1 - vectorWeight, vectorWeight
}

// sortScoredChunks orders scored chunks by lexical match first (so pagerank
// cannot promote a vector-only row over a BM25 hit), then score+pagerank
// descending, then id ascending.
func sortScoredChunks(chunks []map[string]interface{}) {
	sort.SliceStable(chunks, func(i, j int) bool {
		li, lj := lexicalFlag(chunks[i]), lexicalFlag(chunks[j])
		if li != lj {
			return li && !lj
		}
		si, sj := scoredChunkSortKey(chunks[i]), scoredChunkSortKey(chunks[j])
		if si != sj {
			return si > sj
		}
		return chunkSortID(chunks[i]) < chunkSortID(chunks[j])
	})
}

func lexicalFlag(chunk map[string]interface{}) bool {
	value, ok := chunk[lexicalFlagField]
	if !ok {
		return false
	}
	switch flag := value.(type) {
	case bool:
		return flag
	case int:
		return flag != 0
	case int64:
		return flag != 0
	case float64:
		return flag != 0
	default:
		return false
	}
}

func chunkSortID(chunk map[string]interface{}) string {
	if id := stringValue(chunk["id"]); id != "" {
		return id
	}
	return stringValue(chunk["skill_id"])
}

func stripLexicalFlags(chunks []map[string]interface{}) {
	for _, chunk := range chunks {
		delete(chunk, lexicalFlagField)
	}
}

// scoredChunkSortKey is a chunk's merged ranking key: _score plus
// pagerank_fea.
func scoredChunkSortKey(chunk map[string]interface{}) float64 {
	score, _ := numberToFloat(chunk["_score"])
	pagerank, _ := numberToFloat(chunk["pagerank_fea"])
	return score + pagerank
}

// decodeRows decodes each physical row into logical field names.
func decodeRows(rows []map[string]interface{}, kind string) []map[string]interface{} {
	result := make([]map[string]interface{}, len(rows))
	for i, row := range rows {
		result[i] = decodeLogicalRow(row, kind)
	}
	return result
}

// mergeSearchChunks sorts the merged multi-table result — by ranking key when
// scored, otherwise by the request's ORDER BY — then applies the page window.
func mergeSearchChunks(chunks []map[string]interface{}, req *types.SearchRequest, scored bool) []map[string]interface{} {
	if scored {
		sortScoredChunks(chunks)
	} else if req.OrderBy != nil && len(req.OrderBy.Fields) > 0 {
		sort.SliceStable(chunks, func(i, j int) bool {
			for _, order := range req.OrderBy.Fields {
				comparison := compareSearchValues(chunks[i][order.Field], chunks[j][order.Field], order.Field)
				if comparison == 0 {
					continue
				}
				if order.Type == types.SortDesc {
					return comparison > 0
				}
				return comparison < 0
			}
			return false
		})
	}
	offset := min(max(req.Offset, 0), len(chunks))
	limit := positiveOr(req.Limit, 30)
	end := min(offset+limit, len(chunks))
	return chunks[offset:end]
}

// compareSearchValues orders two sort-field values, with nil sorting first;
// zero means equal or unordered.
func compareSearchValues(left, right interface{}, field string) int {
	if left == nil {
		if right == nil {
			return 0
		}
		return -1
	}
	if right == nil {
		return 1
	}
	leftNumber, leftNumeric := searchSortNumber(left, field)
	rightNumber, rightNumeric := searchSortNumber(right, field)
	if leftNumeric && rightNumeric {
		switch {
		case leftNumber < rightNumber:
			return -1
		case leftNumber > rightNumber:
			return 1
		default:
			return 0
		}
	}
	return strings.Compare(fmt.Sprint(left), fmt.Sprint(right))
}

// searchSortNumber coerces a sort value to a number, summing the elements of
// multi-value fields the way the Python engines sort them.
func searchSortNumber(value interface{}, field string) (float64, bool) {
	if values, ok := interfaceSlice(value); ok {
		if len(values) == 0 {
			return 0, false
		}
		var total float64
		for _, item := range values {
			number, ok := searchSortNumber(item, field)
			if !ok {
				return 0, false
			}
			total += number
		}
		return total / float64(len(values)), true
	}
	if number, ok := numberToFloat(value); ok {
		return number, true
	}
	if number, ok := value.(json.Number); ok {
		parsed, err := number.Float64()
		return parsed, err == nil
	}
	if strings.HasSuffix(field, "_int") || strings.HasSuffix(field, "_flt") || field == "_score" {
		parsed, err := strconv.ParseFloat(fmt.Sprint(value), 64)
		return parsed, err == nil
	}
	return 0, false
}

// formatFloat renders a float as a minimal SQL literal.
func formatFloat(value float64) string { return strconv.FormatFloat(value, 'g', -1, 64) }

// minPositive returns the smaller positive value, falling back to the other
// one when either is non-positive.
func minPositive(first, second int) int {
	if first <= 0 {
		return second
	}
	if second <= 0 || first < second {
		return first
	}
	return second
}

// positiveOr returns value when positive, otherwise fallback.
func positiveOr(value, fallback int) int {
	if value > 0 {
		return value
	}
	return fallback
}

// uniqueStrings deduplicates while preserving first-seen order.
func uniqueStrings(values []string) []string {
	seen := make(map[string]bool, len(values))
	result := make([]string, 0, len(values))
	for _, value := range values {
		if !seen[value] {
			seen[value] = true
			result = append(result, value)
		}
	}
	return result
}

// globalSearchCandidateLimit is the candidate range a merged search fetches
// from every table: the page offset plus limit (default page size 30).
func globalSearchCandidateLimit(req *types.SearchRequest) int {
	return max(req.Offset, 0) + positiveOr(req.Limit, 30)
}

// expandSearchPlan raises the text and dense TopNs to at least the candidate
// limit so merged searches do not under-fetch from any table.
func expandSearchPlan(plan searchPlan, candidateLimit int) searchPlan {
	expanded := plan
	if plan.text != nil {
		text := *plan.text
		text.TopN = max(text.TopN, candidateLimit)
		expanded.text = &text
	}
	if plan.dense != nil {
		dense := *plan.dense
		dense.TopN = max(dense.TopN, candidateLimit)
		expanded.dense = &dense
	}
	return expanded
}

// searchHiddenSortFields lists ORDER BY fields missing from SelectFields, so
// merged SQL can still sort by them before the page window drops rows.
func searchHiddenSortFields(req *types.SearchRequest, mergeTables bool) []string {
	if !mergeTables || req.OrderBy == nil || len(req.OrderBy.Fields) == 0 || len(req.SelectFields) == 0 || containsString(req.SelectFields, "*") {
		return nil
	}
	fields := make([]string, 0, len(req.OrderBy.Fields))
	for _, order := range req.OrderBy.Fields {
		if order.Field == "_score" || containsString(req.SelectFields, order.Field) || containsString(fields, order.Field) {
			continue
		}
		fields = append(fields, order.Field)
	}
	return fields
}
