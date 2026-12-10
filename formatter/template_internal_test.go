package formatter

import (
	"fmt"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/extensions"
	"github.com/paulourio/bqlang/extensions/ast"
)

func TestRevertAllInterveningComments(t *testing.T) {
	t.Parallel()

	t.Run("trailing comma with inline block comment before comma", func(t *testing.T) {
		t.Parallel()

		ph := newTemplatePlaceholders("")
		elem := extensions.NewTemplateElement(ast.TemplateIfBlock, 0, 22, "{% if a %}a, {% endif %}", "{% if a %}a, {% endif %}")
		info := ph.newWithInput(elem, "")
		info.Original = elem.Image

		formatted := "SELECT " + info.Token + " /* note */,\n       b\n  FROM t\n"
		got := ph.RevertAll(formatted)
		assert.Equal(t, "SELECT {% if a %}a, {% endif %} /* note */\n       b\n  FROM t\n", got)
		assert.NotContains(t, got, info.Token)
	})

	t.Run("multi-keyword GROUP BY with intervening comment", func(t *testing.T) {
		t.Parallel()

		ph := newTemplatePlaceholders("")
		orig := "{% if grp %} GROUP BY a {% endif %}"
		elem := extensions.NewTemplateElement(ast.TemplateIfBlock, 0, len(orig), orig, orig)
		info := ph.newWithInput(elem, "")
		info.Original = orig
		require.Equal(t, revertPrefixKeywords, info.RevertKind)

		formatted := "SELECT a\n  FROM t\n GROUP -- keep\n    BY " + info.Token + "\n"
		got := ph.RevertAll(formatted)
		assert.Contains(t, got, "-- keep")
		assert.Contains(t, got, orig)
		assert.NotContains(t, got, info.Token)
		assert.NotContains(t, got, "GROUP -- keep")
	})

	t.Run("UNION ALL SELECT with intervening line comment", func(t *testing.T) {
		t.Parallel()

		ph := newTemplatePlaceholders("")
		orig := "{% if more %} UNION ALL SELECT b FROM t2 {% endif %}"
		elem := extensions.NewTemplateElement(ast.TemplateIfBlock, 0, len(orig), orig, orig)
		info := ph.newWithInput(elem, "")
		info.Original = orig
		require.Equal(t, revertPrefixKeywords, info.RevertKind)

		formatted := "SELECT a\n  FROM t\n UNION ALL -- keep\nSELECT " + info.Token + "\n"
		got := ph.RevertAll(formatted)
		assert.Contains(t, got, "-- keep")
		assert.Contains(t, got, orig)
		assert.NotContains(t, got, info.Token)
	})

	t.Run("WHEN THEN with intervening comment", func(t *testing.T) {
		t.Parallel()

		ph := newTemplatePlaceholders("")
		orig := "{% if flag %} WHEN x = 1 THEN 'y' {% endif %}"
		elem := extensions.NewTemplateElement(ast.TemplateIfBlock, 0, len(orig), orig, orig)
		info := ph.newWithInput(elem, "")
		info.Original = orig
		require.Equal(t, revertWhenThen, info.RevertKind)

		formatted := "SELECT CASE\n         WHEN " + info.Token + " /* note */ THEN " + info.Token + "\n       END\n"
		got := ph.RevertAll(formatted)
		assert.Contains(t, got, "/* note */")
		assert.Contains(t, got, orig)
		assert.NotContains(t, got, info.Token)
	})
}

func TestValidationFixes_V3_1_TemplateBlockNestingBounds(t *testing.T) {
	buildNested := func(depth int) string {
		var sb strings.Builder
		for range depth {
			sb.WriteString("{% if c %}")
		}
		sb.WriteString("SELECT 1")
		for range depth {
			sb.WriteString("{% endif %}")
		}

		return sb.String()
	}

	t.Run("control_at_exact_bound_unwraps", func(t *testing.T) {
		img := buildNested(maxTemplateBlockNestingDepth)
		assert.Equal(t, "SELECT 1", extractTemplateBlockBody(img))
	})

	t.Run("crossing_bound_falls_back_to_opaque_placeholder", func(t *testing.T) {
		img := buildNested(maxTemplateBlockNestingDepth + 1)
		assert.Empty(t, extractTemplateBlockBody(img))

		// Standalone slot falls back to an opaque SELECT placeholder so Format succeeds.
		phStandalone := newTemplatePlaceholders(img)
		elemStandalone := extensions.NewTemplateElement(ast.TemplateIfBlock, 0, len(img), img, img)
		infoStandalone := phStandalone.newWithInput(elemStandalone, img)
		assert.Equal(t, revertSelectStmt, infoStandalone.RevertKind)

		// Inline expression slot falls back to an opaque inline placeholder.
		inlineSQL := "SELECT " + img + " FROM tbl"
		start := len("SELECT ")
		phInline := newTemplatePlaceholders(inlineSQL)
		elemInline := extensions.NewTemplateElement(ast.TemplateIfBlock, start, start+len(img), img, inlineSQL)
		infoInline := phInline.newWithInput(elemInline, inlineSQL)
		assert.Equal(t, revertInline, infoInline.RevertKind)
	})

	t.Run("depth_5000_bounded_allocations", func(t *testing.T) {
		img := buildNested(5000)

		var m0, m1 runtime.MemStats
		runtime.ReadMemStats(&m0)
		got := extractTemplateBlockBody(img)
		runtime.ReadMemStats(&m1)

		assert.Empty(t, got)
		allocBytes := m1.TotalAlloc - m0.TotalAlloc
		assert.Less(t, allocBytes, uint64(16*1024*1024),
			"depth=5000 extractTemplateBlockBody should stay bounded (< 16 MiB, was 12.31 GiB), got %d B", allocBytes)
	})

	t.Run("empty_binary_tree_bounded_work", func(t *testing.T) {
		var buildTree func(d int) string
		buildTree = func(d int) string {
			if d == 0 {
				return ""
			}
			sub := buildTree(d - 1)

			return "{% if c %}" + sub + "{% else %}" + sub + "{% endif %}"
		}
		img := buildTree(10) // 1024 empty leaves if unbounded
		assert.Empty(t, extractTemplateBlockBody(img))
	})
}

func TestValidationFixes_V3_3_ApplyAllScaling(t *testing.T) {
	measureApplyAll := func(sql string) (uint64, uint64) {
		comms, elems, err := extensions.ExtractAll(sql)
		require.NoError(t, err)
		ph := newTemplatePlaceholders(sql)
		_ = ph.ApplyAll(sql, elems, comms)

		var m0, m1 runtime.MemStats
		const runs = 3
		runtime.ReadMemStats(&m0)
		for range runs {
			c, e, err := extensions.ExtractAll(sql)
			require.NoError(t, err)
			p := newTemplatePlaceholders(sql)
			_ = p.ApplyAll(sql, e, c)
		}
		runtime.ReadMemStats(&m1)

		return (m1.TotalAlloc - m0.TotalAlloc) / runs, (m1.Mallocs - m0.Mallocs) / runs
	}

	t.Run("1000_control_blocks_bounded", func(t *testing.T) {
		var sb strings.Builder
		sb.WriteString("SELECT id")
		for i := range 1000 {
			fmt.Fprintf(&sb, "\n  {%% if cond_%d %%}, col_%d{%% endif %%}", i, i)
		}
		sb.WriteString("\nFROM analytics.events\n")

		bytesPerOp, allocsPerOp := measureApplyAll(sb.String())
		assert.Less(t, bytesPerOp, uint64(8*1024*1024), "ApplyAll N=1000 control blocks bytes=%d", bytesPerOp)
		assert.Less(t, allocsPerOp, uint64(15000), "ApplyAll N=1000 control blocks allocs=%d", allocsPerOp)
	})

	t.Run("1000_standalone_tags_bounded", func(t *testing.T) {
		var sb strings.Builder
		for i := range 1000 {
			fmt.Fprintf(&sb, "{{ render_step(%d) }};\n{%% set v_%d = %d %%}\nSELECT %d AS x;\n", i, i, i, i)
		}

		bytesPerOp, allocsPerOp := measureApplyAll(sb.String())
		assert.Less(t, bytesPerOp, uint64(16*1024*1024), "ApplyAll N=1000 standalone tags bytes=%d (was 2.43 GiB)", bytesPerOp)
		assert.Less(t, allocsPerOp, uint64(25000), "ApplyAll N=1000 standalone tags allocs=%d", allocsPerOp)
	})
}

func TestValidationFixes_V3_5_RevertAllFastRejectAllocs(t *testing.T) {
	var sb strings.Builder
	sb.WriteString("SELECT\n")
	for i := range 2000 {
		if i > 0 {
			sb.WriteString(",\n")
		}
		fmt.Fprintf(&sb, "  CASE WHEN col_%d IS NOT NULL THEN CAST(col_%d AS STRING) ELSE 'NONE' END AS out_%d", i, i, i)
	}
	sb.WriteString("\nFROM {{ ref('orders') }}\nWHERE status IN ('PAID', 'SHIPPED')\n")
	sql := sb.String()

	comms, elems, err := extensions.ExtractAll(sql)
	require.NoError(t, err)
	ph := newTemplatePlaceholders(sql)
	pre := ph.ApplyAll(sql, elems, comms)
	formattedPre, err := Format(pre, DefaultPrintOptions())
	require.NoError(t, err)

	// Warm up once, then verify RevertAll does not allocate per uppercase SQL token.
	got := ph.RevertAll(formattedPre)
	assert.Contains(t, got, "{{ ref('orders') }}")
	assert.NotContains(t, strings.ToLower(got), ph.prefix)

	var m0, m1 runtime.MemStats
	const runs = 5
	runtime.ReadMemStats(&m0)
	for range runs {
		_ = ph.RevertAll(formattedPre)
	}
	runtime.ReadMemStats(&m1)
	allocsPerOp := (m1.Mallocs - m0.Mallocs) / runs
	assert.Less(t, allocsPerOp, uint64(50),
		"RevertAll on 2000 SQL CASE expressions + 1 Jinja tag should stay O(1) allocs (was 24,012), got %d", allocsPerOp)
}

func TestValidationFixes_V3_7_RangeHasLineCommentBinarySearch(t *testing.T) {
	t.Parallel()

	src := "SELECT 1 /* b1 */ + 2 -- l1\n + 3 /* b2 */ + 4 // l2\n + 5"
	comms, _, err := extensions.ExtractAll(src)
	require.NoError(t, err)
	require.Len(t, comms, 4)

	p := &printer{
		fmt: &formatterState{
			comments: &commentsQueue{comments: comms},
		},
	}

	assert.False(t, p.rangeHasLineComment(0, comms[0].End), "block comment only")
	assert.True(t, p.rangeHasLineComment(comms[1].Start, comms[1].End), "exact -- line comment")
	assert.True(t, p.rangeHasLineComment(0, comms[1].Start+1), "range overlapping -- line comment")
	assert.False(t, p.rangeHasLineComment(comms[1].End, comms[3].Start), "gap with only block comment")
	assert.True(t, p.rangeHasLineComment(comms[2].Start, len(src)), "range covering // line comment")
	assert.False(t, p.rangeHasLineComment(comms[3].End, len(src)), "past last comment")
}
