package lintcli

// sqlfluffRule is one entry of the SQLFluff (3.x stable) rule catalog: its
// code, dotted name, and legacy Lxxx aliases.
type sqlfluffRule struct {
	code    string
	name    string
	aliases []string
}

// sqlfluffRuleCatalog lists every SQLFluff rule. Whether bqlint implements,
// delegates, or excludes a rule is derived from the bqlint registry and
// sqlfluffDisposition, not stored here.
var sqlfluffRuleCatalog = []sqlfluffRule{
	{"AL01", "aliasing.table", []string{"L011"}},
	{"AL02", "aliasing.column", []string{"L012"}},
	{"AL03", "aliasing.expression", []string{"L013"}},
	{"AL04", "aliasing.unique.table", []string{"L020"}},
	{"AL05", "aliasing.unused", []string{"L025"}},
	{"AL06", "aliasing.length", []string{"L066"}},
	{"AL07", "aliasing.forbid", []string{"L031"}},
	{"AL08", "aliasing.unique.column", nil},
	{"AL09", "aliasing.self_alias.column", nil},
	{"AL10", "aliasing.required", nil},
	{"AM01", "ambiguous.distinct", []string{"L021"}},
	{"AM02", "ambiguous.union", []string{"L033"}},
	{"AM03", "ambiguous.order_by", []string{"L037"}},
	{"AM04", "ambiguous.column_count", []string{"L044"}},
	{"AM05", "ambiguous.join", []string{"L051"}},
	{"AM06", "ambiguous.column_references", []string{"L054"}},
	{"AM07", "ambiguous.set_columns", []string{"L068"}},
	{"AM08", "ambiguous.join_condition", nil},
	{"AM09", "ambiguous.order_by_limit", nil},
	{"CP01", "capitalisation.keywords", []string{"L010"}},
	{"CP02", "capitalisation.identifiers", []string{"L014"}},
	{"CP03", "capitalisation.functions", []string{"L030"}},
	{"CP04", "capitalisation.literals", []string{"L040"}},
	{"CP05", "capitalisation.types", []string{"L063"}},
	{"CV01", "convention.not_equal", []string{"L061"}},
	{"CV02", "convention.coalesce", []string{"L060"}},
	{"CV03", "convention.select_trailing_comma", []string{"L038"}},
	{"CV04", "convention.count_rows", []string{"L047"}},
	{"CV05", "convention.is_null", []string{"L049"}},
	{"CV06", "convention.terminator", []string{"L052"}},
	{"CV07", "convention.statement_brackets", []string{"L053"}},
	{"CV08", "convention.left_join", []string{"L055"}},
	{"CV09", "convention.blocked_words", []string{"L062"}},
	{"CV10", "convention.quoted_literals", []string{"L064"}},
	{"CV11", "convention.casting_style", []string{"L067"}},
	{"CV12", "convention.join_condition", nil},
	{"CV13", "convention.last_select_star", nil},
	{"JJ01", "jinja.padding", []string{"L046"}},
	{"LT01", "layout.spacing", []string{"L001", "L005", "L006", "L008", "L023", "L024", "L039", "L048", "L071"}},
	{"LT02", "layout.indent", []string{"L002", "L003", "L004"}},
	{"LT03", "layout.operators", []string{"L007"}},
	{"LT04", "layout.commas", []string{"L019"}},
	{"LT05", "layout.long_lines", []string{"L016"}},
	{"LT06", "layout.functions", []string{"L017"}},
	{"LT07", "layout.cte_bracket", []string{"L018"}},
	{"LT08", "layout.cte_newline", []string{"L022"}},
	{"LT09", "layout.select_targets", []string{"L036"}},
	{"LT10", "layout.select_modifiers", []string{"L041"}},
	{"LT11", "layout.set_operators", []string{"L065"}},
	{"LT12", "layout.end_of_file", []string{"L009", "layout.end-of-file"}},
	{"LT13", "layout.start_of_file", []string{"L050"}},
	{"LT14", "layout.keyword_newline", nil},
	{"LT15", "layout.newlines", nil},
	{"OR01", "oracle.empty_batch", nil},
	{"PG01", "postgres.excessive_locks", nil},
	{"PG02", "postgres.not_valid_foreign_key", nil},
	{"RF01", "references.from", []string{"L026"}},
	{"RF02", "references.qualification", []string{"L027"}},
	{"RF03", "references.consistent", []string{"L028"}},
	{"RF04", "references.keywords", []string{"L029"}},
	{"RF05", "references.special_chars", []string{"L057"}},
	{"RF06", "references.quoting", []string{"L059"}},
	{"RF07", "references.window_alias", nil},
	{"ST01", "structure.else_null", []string{"L035"}},
	{"ST02", "structure.simple_case", []string{"L043"}},
	{"ST03", "structure.unused_cte", []string{"L045"}},
	{"ST04", "structure.nested_case", []string{"L058"}},
	{"ST05", "structure.subquery", []string{"L042"}},
	{"ST06", "structure.column_order", []string{"L034"}},
	{"ST07", "structure.using", []string{"L032"}},
	{"ST08", "structure.distinct", []string{"L015"}},
	{"ST09", "structure.join_condition_order", nil},
	{"ST10", "structure.constant_expression", nil},
	{"ST11", "structure.unused_join", nil},
	{"ST12", "structure.consecutive_semicolons", nil},
	{"TQ01", "tsql.sp_prefix", []string{"L056"}},
	{"TQ02", "tsql.procedure_begin_end", nil},
	{"TQ03", "tsql.empty_batch", nil},
	{"TQ04", "tsql.prefer_as_alias", nil},
}

// optKind is the TOML type a translated SQLFluff option takes in bqlint.
type optKind uint8

const (
	optBool optKind = iota
	optInt
	optString
	optList
)

// sqlfluffOption maps one SQLFluff rule option onto the identically named
// bqlint [lint.rules.<code>] option. allowed restricts enum values where the
// two tools' value sets differ or bqlint validates them.
type sqlfluffOption struct {
	kind    optKind
	allowed []string
}

// sqlfluffRuleOptions lists, per bqlint rule code, the SQLFluff options bqlint
// accepts with the same meaning. Options absent here produce a warning.
var sqlfluffRuleOptions = map[string]map[string]sqlfluffOption{
	"AL01": {"aliasing": {kind: optString, allowed: []string{"explicit", "implicit"}}},
	"AL02": {"aliasing": {kind: optString, allowed: []string{"explicit", "implicit"}}},
	"AL03": {"allow_scalar": {kind: optBool}},
	"AL05": {"alias_case_check": {kind: optString, allowed: []string{"dialect", "case_insensitive", "quoted_cs_sensitive"}}},
	"AL06": {
		"min_alias_length": {kind: optInt},
		"max_alias_length": {kind: optInt},
	},
	"AM05": {"fully_qualify_join_types": {kind: optString, allowed: []string{"inner", "outer", "both"}}},
	"AM06": {"group_by_and_order_by_style": {kind: optString, allowed: []string{"consistent", "explicit", "implicit"}}},
	"CV01": {"preferred_not_equal_style": {kind: optString, allowed: []string{"consistent", "c_style", "ansi"}}},
	"CV04": {
		"prefer_count_0": {kind: optBool},
		"prefer_count_1": {kind: optBool},
	},
	"CV09": {
		"blocked_words": {kind: optList},
		"blocked_regex": {kind: optString},
		"match_source":  {kind: optBool},
	},
	"CV13": {"force_enable": {kind: optBool}},
	"RF01": {"force_enable": {kind: optBool}},
	"RF02": {
		"ignore_words":                          {kind: optList},
		"ignore_words_regex":                    {kind: optString},
		"subqueries_ignore_external_references": {kind: optBool},
	},
	"RF03": {
		"single_table_references": {kind: optString, allowed: []string{"consistent", "qualified", "unqualified"}},
		"force_enable":            {kind: optBool},
	},
	"RF04": {
		"unquoted_identifiers_policy": {kind: optString, allowed: []string{"all", "aliases", "column_aliases", "none"}},
		"quoted_identifiers_policy":   {kind: optString, allowed: []string{"all", "aliases", "column_aliases", "none"}},
		"ignore_words":                {kind: optList},
		"ignore_words_regex":          {kind: optString},
	},
	"RF05": {
		"allow_space_in_identifier":     {kind: optBool},
		"additional_allowed_characters": {kind: optString},
		"ignore_words":                  {kind: optList},
		"ignore_words_regex":            {kind: optString},
	},
	"RF06": {
		"case_sensitive": {kind: optBool},
		"ignore_words":   {kind: optList},
	},
	"RF07": {"force_enable": {kind: optBool}},
	"ST05": {"forbid_subquery_in": {kind: optString, allowed: []string{"both", "from", "join"}}},
	"ST09": {"preferred_first_table_in_join_clause": {kind: optString, allowed: []string{"earlier", "later"}}},
}

// sqlfluffDivergentDefaults lists options whose bqlint default differs from
// SQLFluff's, keyed by bqlint code, with the SQLFluff default as value. A
// migrated config pins these explicitly when the .sqlfluff leaves them unset,
// so the translated rule keeps SQLFluff behavior.
var sqlfluffDivergentDefaults = map[string]map[string]string{
	// bqlint CV01 defaults to "c_style"; SQLFluff accepts either style as
	// long as a file is consistent.
	"CV01": {"preferred_not_equal_style": "consistent"},
	// bqlint ST05 defaults to "both"; SQLFluff only flags JOIN subqueries.
	"ST05": {"forbid_subquery_in": "join"},
}

// sqlfluffSharedRuleOptions maps keys of the shared [sqlfluff:rules] section
// onto the bqlint rule that consumes them.
var sqlfluffSharedRuleOptions = map[string]string{
	"allow_scalar":                "AL03",
	"single_table_references":     "RF03",
	"unquoted_identifiers_policy": "RF04",
}

// sqlfluffFormatterKeys are shared or core keys whose behavior bqfmt owns.
var sqlfluffFormatterKeys = map[string]string{
	"max_line_length": "soft_max_cols",
	"indent_unit":     "indentation",
	"tab_space_size":  "indentation",
	"comma_style":     "column_list_trailing_comma / layout",
}
