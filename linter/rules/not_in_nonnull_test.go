package rules_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/paulourio/bqlang/catalog"
)

func TestBQC001NonNullPredicatesAndCTEPropagation(t *testing.T) {
	t.Parallel()

	t.Run("reported CTE and equality filter patterns suppress BQC001", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			name string
			sql  string
		}{
			{
				name: "CTE IS NOT NULL with GROUP BY and inner equality filter",
				sql: `WITH cte AS (
  SELECT abc, COUNT(*) AS cnt
  FROM src
  WHERE abc IS NOT NULL
  GROUP BY abc
)
SELECT identifier
FROM main_tbl
WHERE active = TRUE
  AND identifier NOT IN (
    SELECT abc
    FROM cte
    WHERE abc = '2026-01-01'
  );`,
			},
			{
				name: "CTE IS NOT NULL without GROUP BY and inner equality filter",
				sql: `WITH cte AS (
  SELECT abc
  FROM src
  WHERE abc IS NOT NULL
)
SELECT identifier
FROM main_tbl
WHERE identifier NOT IN (SELECT abc FROM cte WHERE abc = '2026-01-01');`,
			},
			{
				name: "CTE IS NOT NULL with GROUP BY and no inner WHERE",
				sql: `WITH cte AS (
  SELECT abc, COUNT(*) AS cnt
  FROM src
  WHERE abc IS NOT NULL
  GROUP BY abc
)
SELECT identifier
FROM main_tbl
WHERE identifier NOT IN (SELECT abc FROM cte);`,
			},
			{
				name: "CTE IS NOT NULL with GROUP BY 1 and no inner WHERE",
				sql: `WITH cte AS (
  SELECT abc, COUNT(*) AS cnt
  FROM src
  WHERE abc IS NOT NULL
  GROUP BY 1
)
SELECT identifier
FROM main_tbl
WHERE identifier NOT IN (SELECT abc FROM cte);`,
			},
			{
				name: "CTE IS NOT NULL with GROUP BY ALL and no inner WHERE",
				sql: `WITH cte AS (
  SELECT abc, COUNT(*) AS cnt
  FROM src
  WHERE abc IS NOT NULL
  GROUP BY ALL
)
SELECT identifier
FROM main_tbl
WHERE identifier NOT IN (SELECT abc FROM cte);`,
			},
			{
				name: "direct equality filter without CTE",
				sql:  `SELECT id FROM main_tbl WHERE id NOT IN (SELECT abc FROM src WHERE abc = '2026-01-01');`,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				assert.Empty(t, runSingleRuleOnSQL(t, "BQC001", tc.sql, nil, nil, nil))
			})
		}
	})

	t.Run("null-rejecting predicates suppress BQC001", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			name string
			sql  string
		}{
			{"equality RHS target", "SELECT id FROM t WHERE id NOT IN (SELECT abc FROM s WHERE '2026-01-01' = abc);"},
			{"equality with column", "SELECT id FROM t WHERE id NOT IN (SELECT abc FROM s WHERE abc = other_col);"},
			{"not equal !=", "SELECT id FROM t WHERE id NOT IN (SELECT abc FROM s WHERE abc != 'x');"},
			{"not equal <>", "SELECT id FROM t WHERE id NOT IN (SELECT abc FROM s WHERE abc <> 'x');"},
			{"less than", "SELECT id FROM t WHERE id NOT IN (SELECT abc FROM s WHERE abc < '2026-01-01');"},
			{"less or equal", "SELECT id FROM t WHERE id NOT IN (SELECT abc FROM s WHERE abc <= '2026-01-01');"},
			{"greater than", "SELECT id FROM t WHERE id NOT IN (SELECT abc FROM s WHERE abc > '2026-01-01');"},
			{"greater or equal", "SELECT id FROM t WHERE id NOT IN (SELECT abc FROM s WHERE abc >= '2026-01-01');"},
			{"LIKE", "SELECT id FROM t WHERE id NOT IN (SELECT abc FROM s WHERE abc LIKE '2026%');"},
			{"NOT LIKE", "SELECT id FROM t WHERE id NOT IN (SELECT abc FROM s WHERE abc NOT LIKE '2026%');"},
			{"LIKE ANY literal list", "SELECT id FROM t WHERE id NOT IN (SELECT abc FROM s WHERE abc LIKE ANY ('a%', 'b%'));"},
			{"NOT LIKE ANY literal list", "SELECT id FROM t WHERE id NOT IN (SELECT abc FROM s WHERE abc NOT LIKE ANY ('a%', 'b%'));"},
			{"LIKE ALL literal list", "SELECT id FROM t WHERE id NOT IN (SELECT abc FROM s WHERE abc LIKE ALL ('a%', 'b%'));"},
			{"LIKE ANY UNNEST", "SELECT id FROM t WHERE id NOT IN (SELECT abc FROM s WHERE abc LIKE ANY UNNEST(patterns));"},
			{"BETWEEN target", "SELECT id FROM t WHERE id NOT IN (SELECT abc FROM s WHERE abc BETWEEN '2026-01-01' AND '2026-12-31');"},
			{"NOT BETWEEN target", "SELECT id FROM t WHERE id NOT IN (SELECT abc FROM s WHERE abc NOT BETWEEN '2026-01-01' AND '2026-12-31');"},
			{"BETWEEN low bound target", "SELECT id FROM t WHERE id NOT IN (SELECT abc FROM s WHERE y BETWEEN abc AND '2026-12-31');"},
			{"IN literal list", "SELECT id FROM t WHERE id NOT IN (SELECT abc FROM s WHERE abc IN ('a', 'b'));"},
			{"NOT IN literal list", "SELECT id FROM t WHERE id NOT IN (SELECT abc FROM s WHERE abc NOT IN ('a', 'b'));"},
			{"IN subquery", "SELECT id FROM t WHERE id NOT IN (SELECT abc FROM s WHERE abc IN (SELECT z FROM other));"},
			{"IN UNNEST", "SELECT id FROM t WHERE id NOT IN (SELECT abc FROM s WHERE abc IN UNNEST(arr));"},
			{"IS TRUE", "SELECT id FROM t WHERE id NOT IN (SELECT flag FROM s WHERE flag IS TRUE);"},
			{"IS FALSE", "SELECT id FROM t WHERE id NOT IN (SELECT flag FROM s WHERE flag IS FALSE);"},
			{"IS NOT UNKNOWN", "SELECT id FROM t WHERE id NOT IN (SELECT flag FROM s WHERE flag IS NOT UNKNOWN);"},
			{"NOT IS NULL", "SELECT id FROM t WHERE id NOT IN (SELECT abc FROM s WHERE NOT (abc IS NULL));"},
			{"NOT IS UNKNOWN", "SELECT id FROM t WHERE id NOT IN (SELECT flag FROM s WHERE NOT (flag IS UNKNOWN));"},
			{"IS NOT DISTINCT FROM non-null literal", "SELECT id FROM t WHERE id NOT IN (SELECT abc FROM s WHERE abc IS NOT DISTINCT FROM '2026-01-01');"},
			{"bare boolean col", "SELECT id FROM t WHERE id NOT IN (SELECT flag FROM s WHERE flag);"},
			{"NOT bare boolean col", "SELECT id FROM t WHERE id NOT IN (SELECT flag FROM s WHERE NOT flag);"},
			{"OR both branches reject null", "SELECT id FROM t WHERE id NOT IN (SELECT abc FROM s WHERE abc = 'a' OR abc = 'b');"},
			{"NOT equality", "SELECT id FROM t WHERE id NOT IN (SELECT abc FROM s WHERE NOT (abc = 'a'));"},
			{"NOT of OR (De Morgan AND)", "SELECT id FROM t WHERE id NOT IN (SELECT abc FROM s WHERE NOT (abc = 'a' OR status = 'ok'));"},
			{"comparison IS TRUE", "SELECT id FROM t WHERE id NOT IN (SELECT abc FROM s WHERE (abc = 'a') IS TRUE);"},
			{"comparison IS FALSE", "SELECT id FROM t WHERE id NOT IN (SELECT abc FROM s WHERE (abc = 'a') IS FALSE);"},
			{"strict LOWER wrapper", "SELECT id FROM t WHERE id NOT IN (SELECT abc FROM s WHERE LOWER(abc) = 'foo');"},
			{"strict TRIM wrapper", "SELECT id FROM t WHERE id NOT IN (SELECT abc FROM s WHERE TRIM(abc) != '');"},
			{"strict CAST wrapper", "SELECT id FROM t WHERE id NOT IN (SELECT abc FROM s WHERE CAST(abc AS DATE) >= DATE '2026-01-01');"},
			{"strict SAFE_CAST IS NOT NULL", "SELECT id FROM t WHERE id NOT IN (SELECT abc FROM s WHERE SAFE_CAST(abc AS INT64) IS NOT NULL);"},
			{"strict EXTRACT wrapper", "SELECT id FROM t WHERE id NOT IN (SELECT abc FROM s WHERE EXTRACT(YEAR FROM abc) = 2026);"},
			{"strict REGEXP_CONTAINS", "SELECT id FROM t WHERE id NOT IN (SELECT abc FROM s WHERE REGEXP_CONTAINS(abc, r'^2026'));"},
			{"strict STARTS_WITH", "SELECT id FROM t WHERE id NOT IN (SELECT abc FROM s WHERE STARTS_WITH(abc, '2026'));"},
			{"strict arithmetic", "SELECT id FROM t WHERE id NOT IN (SELECT abc FROM s WHERE abc + 1 > 0);"},
			{"strict NULLIF first arg", "SELECT id FROM t WHERE id NOT IN (SELECT abc FROM s WHERE NULLIF(abc, '') IS NOT NULL);"},
			{"HAVING after ROLLUP", "SELECT id FROM t WHERE id NOT IN (SELECT abc FROM s GROUP BY ROLLUP(abc) HAVING abc IS NOT NULL);"},
			{"QUALIFY equality", "SELECT id FROM t WHERE id NOT IN (SELECT abc FROM s QUALIFY abc = '2026-01-01' AND ROW_NUMBER() OVER (ORDER BY abc) = 1);"},
			{"partial ROLLUP outside target", "SELECT id FROM t WHERE id NOT IN (SELECT abc FROM s WHERE abc IS NOT NULL GROUP BY abc, ROLLUP(def));"},
			{"INNER JOIN ON equality", "SELECT id FROM t WHERE id NOT IN (SELECT a.abc FROM a INNER JOIN b ON a.abc = b.abc);"},
			{"INNER JOIN USING", "SELECT id FROM t WHERE id NOT IN (SELECT a.abc FROM a INNER JOIN b USING (abc));"},
			{"INNER JOIN USING unqualified", "SELECT id FROM t WHERE id NOT IN (SELECT abc FROM a INNER JOIN b USING (abc));"},
			{"qualified WHERE matching unqualified SELECT via local alias", "SELECT id FROM t WHERE id NOT IN (SELECT abc FROM s AS x WHERE x.abc = '2026-01-01');"},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				assert.Empty(t, runSingleRuleOnSQL(t, "BQC001", tc.sql, nil, nil, nil))
			})
		}
	})

	t.Run("non-null projected expressions suppress BQC001", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			name string
			sql  string
		}{
			{"COUNT star", "SELECT id FROM t WHERE id NOT IN (SELECT COUNT(*) FROM s);"},
			{"COUNT col", "SELECT id FROM t WHERE id NOT IN (SELECT COUNT(abc) FROM s);"},
			{"COUNTIF", "SELECT id FROM t WHERE id NOT IN (SELECT COUNTIF(flag) FROM s);"},
			{"ROW_NUMBER window", "SELECT id FROM t WHERE id NOT IN (SELECT ROW_NUMBER() OVER (ORDER BY abc) FROM s);"},
			{"IF both branches non-null", "SELECT id FROM t WHERE id NOT IN (SELECT IF(flag, 'a', 'b') FROM s);"},
			{"CASE with non-null branches and ELSE", "SELECT id FROM t WHERE id NOT IN (SELECT CASE WHEN flag THEN 'a' ELSE 'b' END FROM s);"},
			{"CASE value with non-null branches and ELSE", "SELECT id FROM t WHERE id NOT IN (SELECT CASE kind WHEN 1 THEN 'a' ELSE 'b' END FROM s);"},
			{"CURRENT_DATE", "SELECT id FROM t WHERE id NOT IN (SELECT CURRENT_DATE() FROM s);"},
			{"non-safe CAST of literal", "SELECT id FROM t WHERE id NOT IN (SELECT CAST('2026-01-01' AS DATE) FROM s);"},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				assert.Empty(t, runSingleRuleOnSQL(t, "BQC001", tc.sql, nil, nil, nil))
			})
		}
	})

	t.Run("CTE, derived table, set operation, and pipe propagation suppress BQC001", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			name string
			sql  string
		}{
			{
				name: "chained CTEs",
				sql: `WITH
  c1 AS (SELECT abc FROM src WHERE abc IS NOT NULL),
  c2 AS (SELECT abc FROM c1 GROUP BY abc)
SELECT id FROM t WHERE id NOT IN (SELECT abc FROM c2);`,
			},
			{
				name: "CTE with explicit alias",
				sql: `WITH cte AS (SELECT raw_dt AS abc FROM src WHERE raw_dt IS NOT NULL)
SELECT id FROM t WHERE id NOT IN (SELECT c.abc FROM cte AS c);`,
			},
			{
				name: "CTE with SELECT star",
				sql: `WITH cte AS (SELECT * FROM src WHERE abc IS NOT NULL)
SELECT id FROM t WHERE id NOT IN (SELECT abc FROM cte);`,
			},
			{
				name: "CTE with SELECT t.*",
				sql: `WITH cte AS (SELECT s.* FROM src AS s WHERE s.abc IS NOT NULL)
SELECT id FROM t WHERE id NOT IN (SELECT abc FROM cte);`,
			},
			{
				name: "CTE with SELECT * REPLACE non-null",
				sql: `WITH cte AS (SELECT * REPLACE (COALESCE(abc, 'fallback') AS abc) FROM src)
SELECT id FROM t WHERE id NOT IN (SELECT abc FROM cte);`,
			},
			{
				name: "CTE with SELECT * EXCEPT other",
				sql: `WITH cte AS (SELECT * EXCEPT (other) FROM src WHERE abc IS NOT NULL)
SELECT id FROM t WHERE id NOT IN (SELECT abc FROM cte);`,
			},
			{
				name: "CTE on preserved left side of LEFT JOIN",
				sql: `WITH cte AS (SELECT abc FROM src WHERE abc IS NOT NULL)
SELECT id FROM t WHERE id NOT IN (SELECT c.abc FROM cte AS c LEFT JOIN other AS o ON c.abc = o.id);`,
			},
			{
				name: "CTE on preserved right side of RIGHT JOIN",
				sql: `WITH cte AS (SELECT abc FROM src WHERE abc IS NOT NULL)
SELECT id FROM t WHERE id NOT IN (SELECT c.abc FROM other AS o RIGHT JOIN cte AS c ON c.abc = o.id);`,
			},
			{
				name: "derived table subquery",
				sql: `SELECT id FROM t WHERE id NOT IN (
  SELECT d.abc FROM (SELECT abc FROM src WHERE abc IS NOT NULL GROUP BY abc) AS d
);`,
			},
			{
				name: "UNION ALL both branches non-null",
				sql: `SELECT id FROM t WHERE id NOT IN (
  SELECT a FROM t1 WHERE a IS NOT NULL
  UNION ALL
  SELECT b FROM t2 WHERE b = '2026-01-01'
);`,
			},
			{
				name: "CTE with positional UNION ALL",
				sql: `WITH cte AS (
  SELECT x AS abc FROM t1 WHERE x IS NOT NULL
  UNION ALL
  SELECT y FROM t2 WHERE y IS NOT NULL
)
SELECT id FROM t WHERE id NOT IN (SELECT abc FROM cte);`,
			},
			{
				name: "EXCEPT DISTINCT first branch non-null",
				sql: `SELECT id FROM t WHERE id NOT IN (
  SELECT a FROM t1 WHERE a IS NOT NULL
  EXCEPT DISTINCT
  SELECT b FROM t2
);`,
			},
			{
				name: "INTERSECT DISTINCT one branch non-null",
				sql: `SELECT id FROM t WHERE id NOT IN (
  SELECT a FROM t1
  INTERSECT DISTINCT
  SELECT b FROM t2 WHERE b IS NOT NULL
);`,
			},
			{
				name: "pipe subquery with WHERE equality",
				sql:  `SELECT id FROM t WHERE id NOT IN (FROM src |> WHERE abc = '2026-01-01' |> SELECT abc);`,
			},
			{
				name: "pipe subquery reading non-null CTE",
				sql: `WITH cte AS (SELECT abc FROM src WHERE abc IS NOT NULL)
SELECT id FROM t WHERE id NOT IN (FROM cte |> SELECT abc);`,
			},
			{
				name: "classic SELECT with trailing pipe WHERE and LIMIT",
				sql:  `SELECT id FROM t WHERE id NOT IN (SELECT abc FROM src |> WHERE abc = '2026-01-01' |> LIMIT 10);`,
			},
			{
				name: "pipe CTE referenced by classic subquery",
				sql: `WITH cte AS (FROM src |> WHERE abc IS NOT NULL |> SELECT abc)
SELECT id FROM t WHERE id NOT IN (SELECT abc FROM cte);`,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				assert.Empty(t, runSingleRuleOnSQL(t, "BQC001", tc.sql, nil, nil, nil))
			})
		}
	})

	t.Run("negative controls still fire BQC001 when NULL remains possible", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			name string
			sql  string
		}{
			{"OR with unfiltered branch", "SELECT id FROM t WHERE id NOT IN (SELECT abc FROM s WHERE abc = 'a' OR status = 'ok');"},
			{"IS NULL", "SELECT id FROM t WHERE id NOT IN (SELECT abc FROM s WHERE abc IS NULL);"},
			{"IS UNKNOWN", "SELECT id FROM t WHERE id NOT IN (SELECT flag FROM s WHERE flag IS UNKNOWN);"},
			{"IS NOT TRUE", "SELECT id FROM t WHERE id NOT IN (SELECT flag FROM s WHERE flag IS NOT TRUE);"},
			{"IS NOT FALSE", "SELECT id FROM t WHERE id NOT IN (SELECT flag FROM s WHERE flag IS NOT FALSE);"},
			{"comparison IS NOT TRUE", "SELECT id FROM t WHERE id NOT IN (SELECT abc FROM s WHERE (abc = 'a') IS NOT TRUE);"},
			{"NOT of AND (De Morgan OR)", "SELECT id FROM t WHERE id NOT IN (SELECT abc FROM s WHERE NOT (abc = 'a' AND status = 'ok'));"},
			{"NOT IS NOT NULL", "SELECT id FROM t WHERE id NOT IN (SELECT abc FROM s WHERE NOT (abc IS NOT NULL));"},
			{"NOT IS TRUE", "SELECT id FROM t WHERE id NOT IN (SELECT flag FROM s WHERE NOT (flag IS TRUE));"},
			{"IS DISTINCT FROM", "SELECT id FROM t WHERE id NOT IN (SELECT abc FROM s WHERE abc IS DISTINCT FROM '2026-01-01');"},
			{"IS NOT DISTINCT FROM nullable col", "SELECT id FROM t WHERE id NOT IN (SELECT abc FROM s WHERE abc IS NOT DISTINCT FROM other_col);"},
			{"NOT IN subquery (empty yields TRUE)", "SELECT id FROM t WHERE id NOT IN (SELECT abc FROM s WHERE abc NOT IN (SELECT z FROM other WHERE z IS NOT NULL));"},
			{"NOT IN UNNEST (empty yields TRUE)", "SELECT id FROM t WHERE id NOT IN (SELECT abc FROM s WHERE abc NOT IN UNNEST(arr));"},
			{"NOT BETWEEN bound target", "SELECT id FROM t WHERE id NOT IN (SELECT abc FROM s WHERE y NOT BETWEEN abc AND '2026-12-31');"},
			{"NOT LIKE ANY UNNEST (empty yields TRUE)", "SELECT id FROM t WHERE id NOT IN (SELECT abc FROM s WHERE abc NOT LIKE ANY UNNEST(arr));"},
			{"LIKE ALL UNNEST (empty yields TRUE)", "SELECT id FROM t WHERE id NOT IN (SELECT abc FROM s WHERE abc LIKE ALL UNNEST(arr));"},
			{"COALESCE hides NULL", "SELECT id FROM t WHERE id NOT IN (SELECT abc FROM s WHERE COALESCE(abc, 'x') = 'x');"},
			{"NULLIF second arg is not strict", "SELECT id FROM t WHERE id NOT IN (SELECT abc FROM s WHERE NULLIF(other, abc) IS NOT NULL);"},
			{"SAFE_CAST IS NULL", "SELECT id FROM t WHERE id NOT IN (SELECT abc FROM s WHERE SAFE_CAST(abc AS INT64) IS NULL);"},
			{"correlated outer filter does not guard inner col", "SELECT o.abc FROM outer_tbl AS o WHERE o.abc NOT IN (SELECT abc FROM inner_tbl AS i WHERE o.abc = '2026-01-01');"},
			{"struct field filter does not guard top-level col", "SELECT id FROM t WHERE id NOT IN (SELECT abc FROM inner_tbl AS i WHERE s.abc = '2026-01-01');"},
			{"GROUP BY ROLLUP inline", "SELECT id FROM t WHERE id NOT IN (SELECT abc FROM s WHERE abc IS NOT NULL GROUP BY ROLLUP(abc));"},
			{"GROUP BY CUBE inline", "SELECT id FROM t WHERE id NOT IN (SELECT abc FROM s WHERE abc IS NOT NULL GROUP BY CUBE(abc));"},
			{"GROUP BY GROUPING SETS inline", "SELECT id FROM t WHERE id NOT IN (SELECT abc FROM s WHERE abc IS NOT NULL GROUP BY GROUPING SETS ((abc), ()));"},
			{"GROUP BY ROLLUP positional", "SELECT id FROM t WHERE id NOT IN (SELECT abc FROM s WHERE abc IS NOT NULL GROUP BY ROLLUP(1));"},
			{
				name: "CTE with GROUP BY ROLLUP",
				sql: `WITH cte AS (SELECT abc FROM s WHERE abc IS NOT NULL GROUP BY ROLLUP(abc))
SELECT id FROM t WHERE id NOT IN (SELECT abc FROM cte);`,
			},
			{
				name: "CTE on nullable right side of LEFT JOIN",
				sql: `WITH cte AS (SELECT abc FROM s WHERE abc IS NOT NULL)
SELECT id FROM t WHERE id NOT IN (SELECT c.abc FROM other AS o LEFT JOIN cte AS c ON o.id = c.abc);`,
			},
			{
				name: "CTE on nullable left side of RIGHT JOIN",
				sql: `WITH cte AS (SELECT abc FROM s WHERE abc IS NOT NULL)
SELECT id FROM t WHERE id NOT IN (SELECT c.abc FROM cte AS c RIGHT JOIN other AS o ON o.id = c.abc);`,
			},
			{
				name: "CTE on FULL JOIN",
				sql: `WITH cte AS (SELECT abc FROM s WHERE abc IS NOT NULL)
SELECT id FROM t WHERE id NOT IN (SELECT c.abc FROM cte AS c FULL JOIN other AS o ON o.id = c.abc);`,
			},
			{
				name: "INNER JOIN inside nullable side of LEFT JOIN",
				sql: `SELECT id FROM t WHERE id NOT IN (
  SELECT a.abc FROM x LEFT JOIN (a INNER JOIN b ON a.abc = b.abc) ON x.id = a.id
);`,
			},
			{
				name: "INNER JOIN USING does not guard unrelated LEFT JOIN alias",
				sql: `SELECT id FROM t WHERE id NOT IN (
  SELECT c.abc FROM (a INNER JOIN b USING (abc)) LEFT JOIN c ON a.x = c.x
);`,
			},
			{"LEFT JOIN ON does not reject NULL", "SELECT id FROM t WHERE id NOT IN (SELECT a.abc FROM a LEFT JOIN b ON a.abc = b.abc);"},
			{"LEFT JOIN USING does not reject NULL", "SELECT id FROM t WHERE id NOT IN (SELECT abc FROM a LEFT JOIN b USING (abc));"},
			{
				name: "CTE with SELECT * REPLACE NULL",
				sql: `WITH cte AS (SELECT * REPLACE (NULL AS abc) FROM s WHERE abc IS NOT NULL)
SELECT id FROM t WHERE id NOT IN (SELECT abc FROM cte);`,
			},
			{
				name: "CTE with UNION ALL second branch nullable",
				sql: `WITH cte AS (
  SELECT abc FROM t1 WHERE abc IS NOT NULL
  UNION ALL
  SELECT abc FROM t2
)
SELECT id FROM t WHERE id NOT IN (SELECT abc FROM cte);`,
			},
			{
				name: "CTE with PIVOT modifier",
				sql: `WITH cte AS (SELECT abc, k, v FROM s WHERE abc IS NOT NULL)
SELECT id FROM t WHERE id NOT IN (SELECT a FROM cte PIVOT (SUM(v) FOR k IN ('a')));`,
			},
			{
				name: "recursive CTE with nullable recursive term",
				sql: `WITH RECURSIVE cte AS (
  SELECT abc FROM s WHERE abc IS NOT NULL
  UNION ALL
  SELECT next_abc FROM cte JOIN s2 ON cte.abc = s2.id
)
SELECT id FROM t WHERE id NOT IN (SELECT abc FROM cte);`,
			},
			{
				name: "trailing pipe SET invalidates SELECT WHERE",
				sql:  `SELECT id FROM t WHERE id NOT IN (SELECT abc FROM s WHERE abc IS NOT NULL |> SET abc = NULL);`,
			},
			{
				name: "trailing pipe LEFT JOIN invalidates SELECT WHERE",
				sql:  `SELECT id FROM t WHERE id NOT IN (SELECT abc FROM s WHERE abc IS NOT NULL |> LEFT JOIN other ON TRUE);`,
			},
			{"ungrouped MAX aggregate", "SELECT id FROM t WHERE id NOT IN (SELECT MAX(abc) FROM s WHERE abc IS NOT NULL);"},
			{"REGEXP_EXTRACT can return NULL even when arg is non-null", "SELECT id FROM t WHERE id NOT IN (SELECT REGEXP_EXTRACT(abc, 'x') FROM s WHERE abc IS NOT NULL);"},
			{"SAFE_CAST can return NULL", "SELECT id FROM t WHERE id NOT IN (SELECT SAFE_CAST('abc' AS INT64) FROM s);"},
			{"CASE missing ELSE", "SELECT id FROM t WHERE id NOT IN (SELECT CASE WHEN flag THEN 'a' END FROM s);"},
			{"SELECT AS STRUCT may have nullable fields", "SELECT id FROM t WHERE id NOT IN (SELECT AS STRUCT a, b FROM s);"},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				assert.Len(t, runSingleRuleOnSQL(t, "BQC001", tc.sql, nil, nil, nil), 1, "SQL: %s", tc.sql)
			})
		}
	})

	t.Run("CTE chain depth bound degrades safely", func(t *testing.T) {
		t.Parallel()

		buildChain := func(depth int) string {
			var b strings.Builder
			b.WriteString("WITH c0 AS (SELECT abc FROM src WHERE abc IS NOT NULL)")
			for i := 1; i < depth; i++ {
				fmt.Fprintf(&b, ", c%d AS (SELECT abc FROM c%d)", i, i-1)
			}
			fmt.Fprintf(&b, " SELECT id FROM t WHERE id NOT IN (SELECT abc FROM c%d);", depth-1)

			return b.String()
		}

		// Under bound (depth 10): propagates non-nullability.
		assert.Empty(t, runSingleRuleOnSQL(t, "BQC001", buildChain(10), nil, nil, nil))
		// Over bound (depth 20 > maxNonNullTraceDepth=16): stops tracing and conservatively reports BQC001.
		assert.Len(t, runSingleRuleOnSQL(t, "BQC001", buildChain(20), nil, nil, nil), 1)
	})

	t.Run("resolved mode agrees with AST suppression on nullable schema columns", func(t *testing.T) {
		t.Parallel()

		store := setupM1TestStore(t)
		srcMeta := &catalog.TableMeta{
			Ref: catalog.TableRef{Project: "proj", Dataset: "ds", Table: "src"},
			Schema: []catalog.ColumnMeta{
				{Name: "abc", Type: "STRING", Mode: catalog.ModeNullable},
			},
		}
		srcMeta.Normalize(srcMeta.Ref)
		store.PutTable(srcMeta)

		mainMeta := &catalog.TableMeta{
			Ref: catalog.TableRef{Project: "proj", Dataset: "ds", Table: "main_tbl"},
			Schema: []catalog.ColumnMeta{
				{Name: "identifier", Type: "STRING", Mode: catalog.ModeRequired},
			},
		}
		mainMeta.Normalize(mainMeta.Ref)
		store.PutTable(mainMeta)

		safeSQL := `WITH cte AS (
  SELECT abc, COUNT(*) AS cnt
  FROM src
  WHERE abc IS NOT NULL
  GROUP BY abc
)
SELECT identifier
FROM main_tbl
WHERE identifier NOT IN (
  SELECT abc
  FROM cte
  WHERE abc = '2026-01-01'
);`
		assert.Empty(t, runSingleRuleOnSQL(t, "BQC001", safeSQL, nil, nil, nil))
		assert.Empty(t, runSingleRuleOnSQL(t, "BQC001", safeSQL, store, nil, nil))

		unsafeSQL := `WITH cte AS (
  SELECT abc
  FROM src
  WHERE abc IS NOT NULL
  GROUP BY ROLLUP(abc)
)
SELECT identifier
FROM main_tbl
WHERE identifier NOT IN (SELECT abc FROM cte);`
		assert.Len(t, runSingleRuleOnSQL(t, "BQC001", unsafeSQL, nil, nil, nil), 1)
		assert.Len(t, runSingleRuleOnSQL(t, "BQC001", unsafeSQL, store, nil, nil), 1)
	})
}
