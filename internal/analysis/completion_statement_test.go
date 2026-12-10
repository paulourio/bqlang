package analysis_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/internal/analysis"
	"github.com/paulourio/bqlang/internal/syntax"
)

// completeAt opens src, with "|" marking the cursor, and returns the
// completion items.
func completeAt(t *testing.T, eng *analysis.Engine, uri, src string) []analysis.CompletionItem {
	t.Helper()

	off := strings.Index(src, "|")
	require.GreaterOrEqual(t, off, 0, src)

	sql := strings.Replace(src, "|", "", 1)
	eng.OpenDocument(uri, sql, 1, nil)

	list, err := eng.Complete(context.Background(), uri, syntax.NewLineIndex(sql).PositionAt(off))
	require.NoError(t, err, src)
	require.NotNil(t, list, src)

	return list.Items
}

func labelsOf(items []analysis.CompletionItem) []string {
	out := make([]string, len(items))
	for i, it := range items {
		out[i] = it.Label
	}

	return out
}

// TestCompleteStatementKeywords checks the statement keywords offered at a
// statement start and inside statement heads, and the controls inside
// queries. It is not parallel, since completion analyzes on the shared WASM
// runtime.
func TestCompleteStatementKeywords(t *testing.T) {
	eng := newShakespeareEngine(t)

	cases := []struct {
		name    string
		src     string
		want    []string // must be present
		notWant []string // must be absent
		only    bool     // want is the whole list, in order
	}{
		{name: "document start", src: "CR|", want: []string{"CREATE", "CREATE OR REPLACE", "CREATE TEMP TABLE", "SELECT", "INSERT INTO", "MERGE INTO", "DECLARE"}, notWant: []string{"ABS", "REPLACE"}},
		{name: "after a semicolon", src: "SELECT 1;\nCR|", want: []string{"CREATE", "SELECT"}, notWant: []string{"ABS"}},
		{name: "after a semicolon, nothing typed", src: "SELECT 1;\n|", want: []string{"CREATE", "DROP TABLE"}},
		{name: "CREATE", src: "CREATE |", want: []string{"OR REPLACE", "TEMP", "TEMPORARY", "TABLE", "VIEW", "MATERIALIZED VIEW", "TABLE FUNCTION", "FUNCTION", "AGGREGATE FUNCTION", "PROCEDURE", "SCHEMA", "MODEL", "SNAPSHOT TABLE"}, notWant: []string{"OR", "REPLACE", "AI.GENERATE_TABLE", "IF NOT EXISTS"}},
		{name: "half-typed OR", src: "CREATE OR |", want: []string{"REPLACE"}, only: true},
		{name: "CREATE OR REPLACE", src: "CREATE OR REPLACE |", want: []string{"TEMP", "TEMPORARY", "TABLE", "VIEW", "FUNCTION", "TABLE FUNCTION"}, notWant: []string{"SCHEMA", "SNAPSHOT TABLE", "SEARCH INDEX", "CONNECTION", "IF NOT EXISTS", "OR REPLACE"}},
		{name: "CREATE TEMP", src: "CREATE TEMP |", want: []string{"TABLE", "FUNCTION", "AGGREGATE FUNCTION", "TABLE FUNCTION"}, only: true},
		{name: "CREATE OR REPLACE TEMP", src: "CREATE OR REPLACE TEMP |", want: []string{"TABLE", "FUNCTION", "AGGREGATE FUNCTION", "TABLE FUNCTION"}, only: true},
		{name: "CREATE TEMPORARY", src: "create temporary |", want: []string{"TABLE", "FUNCTION", "AGGREGATE FUNCTION", "TABLE FUNCTION"}, only: true},
		{name: "CREATE MATERIALIZED", src: "CREATE MATERIALIZED |", want: []string{"VIEW"}, only: true},
		{name: "whole head keeps names", src: "CREATE TABLE |", want: []string{"IF NOT EXISTS", "FUNCTION"}},
		{name: "no IF NOT EXISTS after OR REPLACE", src: "CREATE OR REPLACE TABLE |", want: []string{"FUNCTION"}, notWant: []string{"IF NOT EXISTS"}},
		{name: "DROP", src: "DROP |", want: []string{"TABLE", "VIEW", "SCHEMA", "ALL ROW ACCESS POLICIES"}, notWant: []string{"OR REPLACE", "TEMP"}},
		{name: "ALTER TABLE", src: "ALTER TABLE |", want: []string{"IF EXISTS"}},
		{name: "INSERT", src: "INSERT |", want: []string{"INTO"}},
		{name: "script block body", src: "BEGIN\n  |", want: []string{"TRANSACTION", "SELECT", "DECLARE", "CREATE"}},
		{name: "statement in a block", src: "BEGIN\n  SELECT 1;\n  CR|\nEND;", want: []string{"CREATE", "SELECT"}, notWant: []string{"TRANSACTION"}},
		{name: "script IF body", src: "IF TRUE THEN\n  |\nEND IF;", want: []string{"SELECT", "CREATE"}},
		{name: "loop body", src: "LOOP\n  |\nEND LOOP;", want: []string{"SELECT", "CREATE"}},
		{name: "query WHERE", src: "SELECT word FROM `bigquery-public-data.samples.shakespeare` WHERE |", want: []string{"word"}, notWant: []string{"CREATE", "CREATE OR REPLACE", "INSERT INTO"}},
		{name: "CASE expression THEN", src: "SELECT CASE WHEN TRUE THEN | END", notWant: []string{"CREATE", "INSERT INTO", "DECLARE"}},
		{name: "after FROM", src: "SELECT word FROM |", notWant: []string{"CREATE", "INSERT INTO"}},
	}

	for i, tc := range cases {
		items := completeAt(t, eng, fmt.Sprintf("file:///statement_kw_%d.sql", i), tc.src)
		labels := labelsOf(items)

		if tc.only {
			assert.Equal(t, tc.want, labels, tc.name)

			continue
		}

		for _, w := range tc.want {
			assert.Contains(t, labels, w, tc.name)
		}

		for _, w := range tc.notWant {
			assert.NotContains(t, labels, w, tc.name)
		}
	}
}

// TestCompleteStatementKeywordsReplaceTheTypedWord checks that a keyword
// item replaces the half-typed word, so CREATE OR RE| becomes
// CREATE OR REPLACE rather than CREATE OR REREPLACE.
func TestCompleteStatementKeywordsReplaceTheTypedWord(t *testing.T) {
	eng := newShakespeareEngine(t)

	src := "CREATE OR RE|"
	items := completeAt(t, eng, "file:///statement_kw_edit.sql", src)
	require.Len(t, items, 1)
	require.NotNil(t, items[0].TextEdit)
	assert.Equal(t, "REPLACE", items[0].TextEdit.NewText)

	sql := strings.Replace(src, "|", "", 1)
	li := syntax.NewLineIndex(sql)
	assert.Equal(t, li.RangeAt(strings.LastIndex(sql, "RE"), len(sql)), items[0].TextEdit.Range)
}
