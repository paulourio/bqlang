package rulegen

import (
	"bytes"
	"fmt"
	"strings"

	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/linter"
)

// writeDocSections renders a rule's rationale and examples.
func writeDocSections(b *bytes.Buffer, m linter.RuleMeta, page RuleDocPage) {
	fmt.Fprintf(b, "## Rationale\n\n%s\n\n", page.Rationale)

	b.WriteString("## Examples\n\n")

	for i, ex := range page.Examples {
		switch {
		case ex.Title != "":
			fmt.Fprintf(b, "### %s\n\n", ex.Title)
		case len(page.Examples) > 1:
			fmt.Fprintf(b, "### Example %d\n\n", i+1)
		}

		writeExampleContext(b, m, ex)

		b.WriteString("Reported:\n\n")
		writeSQLBlock(b, ex.Bad)

		if ex.BadUnformatted {
			b.WriteString("This SQL is not bqfmt output, because bqfmt rewrites the pattern this rule reports.\n\n")
		}

		if ex.BadSyntaxError {
			b.WriteString("This SQL does not parse as GoogleSQL. The rule still reports it, so the syntax error comes with its cause.\n\n")
		}
		b.WriteString("Accepted:\n\n")
		writeSQLBlock(b, ex.Good)

		if ex.GoodUnformatted {
			b.WriteString("This SQL is not bqfmt output, because bqfmt rewrites it to a form this configuration reports.\n\n")
		}

		if ex.Fixed != "" {
			cmd := "bqlint --fix"
			if ex.FixUnsafe {
				cmd += " --unsafe-fixes"
			}

			if ex.Fixed == ex.Good {
				fmt.Fprintf(b, "Running `%s` rewrites the reported SQL to the accepted SQL.\n\n", cmd)

				continue
			}

			fmt.Fprintf(b, "Running `%s` rewrites the reported SQL to:\n\n", cmd)
			writeSQLBlock(b, ex.Fixed)
		}
	}
}

// writeExampleContext states what the example needs beyond its SQL: the
// file name, the configuration, and the catalog it resolves against.
func writeExampleContext(b *bytes.Buffer, m linter.RuleMeta, ex CheckedExample) {
	if ex.Filename != "" {
		fmt.Fprintf(b, "Linted as `%s`.\n\n", ex.Filename)
	}

	if ex.Config != "" || len(ex.Select) > 0 {
		b.WriteString("With this configuration:\n\n")
		fmt.Fprintf(b, "```toml\n%s```\n\n", exampleConfig(m.Code, ex.RuleExample))
	}

	if !ex.Resolve {
		return
	}

	if len(ex.Tables) == 0 {
		b.WriteString("With catalog resolution active.\n\n")

		return
	}

	b.WriteString("With catalog resolution against these tables:\n\n")

	for _, t := range ex.Tables {
		fmt.Fprintf(b, "- %s\n", describeTable(t))
	}

	b.WriteString("\n")
}

func writeSQLBlock(b *bytes.Buffer, sql string) {
	fmt.Fprintf(b, "```sql\n%s```\n\n", sql)
}

// describeTable renders a table as its name, columns, and storage layout.
func describeTable(t *catalog.TableMeta) string {
	cols := make([]string, len(t.Schema))
	for i, c := range t.Schema {
		col := c.Name + " " + columnType(c)
		if c.Mode == catalog.ModeRequired {
			col += " NOT NULL"
		}

		cols[i] = "`" + col + "`"
	}

	name := fmt.Sprintf("`%s.%s.%s`", t.Ref.Project, t.Ref.Dataset, t.Ref.Table)
	if t.Type != "" && t.Type != catalog.TableTypeTable {
		name += fmt.Sprintf(" (%s)", strings.ToLower(strings.ReplaceAll(string(t.Type), "_", " ")))
	}

	out := name + ": " + strings.Join(cols, ", ")
	if layout := tableLayout(t); layout != "" {
		out += "; " + layout
	}

	return out
}

func tableLayout(t *catalog.TableMeta) string {
	var parts []string

	switch {
	case t.TimePartitioning != nil && t.TimePartitioning.Field != "":
		parts = append(parts, fmt.Sprintf("partitioned by %s on `%s`", t.TimePartitioning.Type, t.TimePartitioning.Field))
	case t.TimePartitioning != nil:
		parts = append(parts, fmt.Sprintf("partitioned by %s on ingestion time (`_PARTITIONTIME`)", t.TimePartitioning.Type))
	case t.RangePartitioning != nil:
		parts = append(parts, fmt.Sprintf("integer-range partitioned on `%s`", t.RangePartitioning.Field))
	}

	if t.Clustering != nil && len(t.Clustering.Fields) > 0 {
		parts = append(parts, "clustered by "+strings.Join(quoteAll(t.Clustering.Fields), ", "))
	}

	if t.RequirePartitionFilter || (t.TimePartitioning != nil && t.TimePartitioning.RequirePartitionFilter) {
		parts = append(parts, "partition filter required")
	}

	return strings.Join(parts, ", ")
}

// columnType spells a column's type in GoogleSQL: REPEATED fields become
// ARRAY and RECORD fields STRUCT.
func columnType(c catalog.ColumnMeta) string {
	typ := c.Type
	if typ == "RECORD" || typ == "STRUCT" {
		fields := make([]string, len(c.Fields))
		for i, f := range c.Fields {
			fields[i] = f.Name + " " + columnType(f)
		}

		typ = "STRUCT<" + strings.Join(fields, ", ") + ">"
	}

	switch typ {
	case "INTEGER":
		typ = "INT64"
	case "FLOAT":
		typ = "FLOAT64"
	case "BOOLEAN":
		typ = "BOOL"
	}

	if c.Mode == catalog.ModeRepeated {
		typ = "ARRAY<" + typ + ">"
	}

	return typ
}
