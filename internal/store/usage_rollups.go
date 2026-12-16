package store

import (
	"fmt"
	"strings"
)

// The unfiltered dashboard summaries (per-model totals and per-account identity
// counts) are materialized so overview reads never rescan usage_ledger. Triggers
// on usage_ledger apply each row's contribution inside the writing transaction,
// so inserts, identity and cost corrections, deletes, and the migration backfill
// all keep the rollups exact. Every trigger touches only primary-key rows.
//
// Float TPS sums are never decremented. Routine token and cost updates change only
// exact integer columns. Deletes, TPS corrections, and model moves recompute the
// affected models' TPS aggregate from ledger rows through a covering partial index,
// so a large sample cannot leave float residue behind.

// rollupTerm is one ledger row's contribution to a usage_model_rollup column.
type rollupTerm struct {
	column string
	expr   string
}

// usageModelRollupTerms uses the same expressions as the filtered per-model
// summary so rollup totals equal SummarizeUsageByModelFiltered by construction.
func usageModelRollupTerms(prefix string) []rollupTerm {
	return []rollupTerm{
		{"request_count", "1"},
		{"cost_micro_usd", prefix + "cost_micro_usd"},
		{"input_tokens", prefix + "input_tokens"},
		{"output_tokens", prefix + "output_tokens"},
		{"total_tokens", usageReportedTotalSQL(prefix)},
		{"cache_read_tokens", prefix + "cache_read_tokens"},
		{"cache_related_tokens", usageCacheRelatedSQL(prefix)},
		{"tps_sum", fmt.Sprintf("CASE WHEN %[1]stokens_per_second > 0 THEN %[1]stokens_per_second ELSE 0 END", prefix)},
		{"tps_count", fmt.Sprintf("CASE WHEN %[1]stokens_per_second > 0 THEN 1 ELSE 0 END", prefix)},
	}
}

// usageModelCounterTerms are the exact integer contributions. TPS is excluded.
func usageModelCounterTerms(prefix string) []rollupTerm {
	terms := usageModelRollupTerms(prefix)
	return terms[:len(terms)-2]
}

// usageModelPositiveTPSWhere selects one model's positive-TPS ledger rows; it is
// served by usage_ledger_model_tps_idx as a covering scan.
func usageModelPositiveTPSWhere(modelExpr string) string {
	return "l.model = " + modelExpr + " AND l.tokens_per_second > 0"
}

func usageModelRollupUpsert(prefix string) string {
	terms := usageModelRollupTerms(prefix)
	columns := make([]string, 0, len(terms))
	values := make([]string, 0, len(terms))
	sets := make([]string, 0, len(terms))
	for _, term := range terms {
		columns = append(columns, term.column)
		values = append(values, term.expr)
		sets = append(sets, fmt.Sprintf("%[1]s = usage_model_rollup.%[1]s + excluded.%[1]s", term.column))
	}
	return fmt.Sprintf("INSERT INTO usage_model_rollup(model, %s) VALUES (%smodel, %s) ON CONFLICT(model) DO UPDATE SET %s;",
		strings.Join(columns, ", "), prefix, strings.Join(values, ", "), strings.Join(sets, ", "))
}

// usageModelCounterRemove subtracts one row's exact integer contribution and
// deletes the model row once its request count reaches zero. TPS is handled by
// usageModelTPSRecompute.
func usageModelCounterRemove(prefix string) string {
	terms := usageModelCounterTerms(prefix)
	sets := make([]string, 0, len(terms))
	for _, term := range terms {
		sets = append(sets, fmt.Sprintf("%[1]s = %[1]s - (%[2]s)", term.column, term.expr))
	}
	return fmt.Sprintf("UPDATE usage_model_rollup SET %s WHERE model = %[2]smodel; DELETE FROM usage_model_rollup WHERE model = %[2]smodel AND request_count <= 0;",
		strings.Join(sets, ", "), prefix)
}

// usageModelCounterAdd adds a row's exact integer contribution, creating the model
// row with zero TPS when needed. TPS is handled by usageModelTPSRecompute.
func usageModelCounterAdd(prefix string) string {
	terms := usageModelCounterTerms(prefix)
	columns := make([]string, 0, len(terms))
	values := make([]string, 0, len(terms))
	sets := make([]string, 0, len(terms))
	for _, term := range terms {
		columns = append(columns, term.column)
		values = append(values, term.expr)
		sets = append(sets, fmt.Sprintf("%[1]s = usage_model_rollup.%[1]s + excluded.%[1]s", term.column))
	}
	return fmt.Sprintf("INSERT INTO usage_model_rollup(model, %s, tps_sum, tps_count) VALUES (%smodel, %s, 0, 0) ON CONFLICT(model) DO UPDATE SET %s;",
		strings.Join(columns, ", "), prefix, strings.Join(values, ", "), strings.Join(sets, ", "))
}

// usageModelCounterDelta applies a same-model update of the integer columns as a
// single exact difference. TPS is untouched because the trigger only fires when
// tokens_per_second is unchanged.
func usageModelCounterDelta() string {
	oldTerms := usageModelCounterTerms("OLD.")
	newTerms := usageModelCounterTerms("NEW.")
	sets := make([]string, 0, len(oldTerms))
	for i, term := range oldTerms {
		if term.column == "request_count" {
			continue
		}
		sets = append(sets, fmt.Sprintf("%[1]s = %[1]s - (%[2]s) + (%[3]s)", term.column, term.expr, newTerms[i].expr))
	}
	return fmt.Sprintf("UPDATE usage_model_rollup SET %s WHERE model = NEW.model;", strings.Join(sets, ", "))
}

// usageModelTPSRecompute rebuilds the TPS sum and count of the named models from
// the ledger. Only correction paths call it, and each call reads one model's
// positive-TPS rows through usage_ledger_model_tps_idx.
func usageModelTPSRecompute(models string) string {
	where := usageModelPositiveTPSWhere("usage_model_rollup.model")
	scope := ""
	if models != "" {
		scope = " WHERE model IN (" + models + ")"
	}
	return fmt.Sprintf("UPDATE usage_model_rollup SET tps_sum = (SELECT COALESCE(SUM(l.tokens_per_second), 0) FROM usage_ledger l WHERE %[1]s), "+
		"tps_count = (SELECT COUNT(1) FROM usage_ledger l WHERE %[1]s)%[2]s;", where, scope)
}

// usageAuthCatalogKeyColumns is the identity tuple. Rows with the same account
// share a catalog row per distinct tuple, so MAX over tuples equals MAX over rows.
var usageAuthCatalogKeyColumns = []string{"account", "auth_index", "auth_provider", "auth_name", "auth_label", "auth_email"}

// usageAuthCatalogUpdateColumns lists every ledger column that shapes account membership or labels.
var usageAuthCatalogUpdateColumns = []string{"auth_id", "auth_index", "auth_name", "auth_label", "auth_provider", "auth_email"}

// usageModelCounterUpdateColumns lists the ledger columns that feed exact integer model counters.
var usageModelCounterUpdateColumns = []string{
	"input_tokens", "output_tokens", "reasoning_tokens", "cached_tokens",
	"cache_read_tokens", "cache_creation_tokens", "total_tokens", "cost_micro_usd",
}

// usageAuthCatalogKeyValues are the raw identity values of one ledger row, using
// the canonical account expression and COALESCE so NULL and ” group together.
func usageAuthCatalogKeyValues(prefix string) []string {
	return []string{
		usageAuthAccountSQL(prefix),
		fmt.Sprintf("COALESCE(%sauth_index, '')", prefix),
		fmt.Sprintf("COALESCE(%sauth_provider, '')", prefix),
		fmt.Sprintf("COALESCE(%sauth_name, '')", prefix),
		fmt.Sprintf("COALESCE(%sauth_label, '')", prefix),
		fmt.Sprintf("COALESCE(%sauth_email, '')", prefix),
	}
}

// usageAuthCatalogFilter selects rows that belong to an account, matching the
// attribution rule of the full-scan ListUsedAuths oracle.
func usageAuthCatalogFilter(prefix string) string {
	return fmt.Sprintf("(COALESCE(TRIM(%[1]sauth_id), '') != '' OR COALESCE(TRIM(%[1]sauth_index), '') != '' OR COALESCE(TRIM(%[1]sauth_name), '') != '')", prefix)
}

func usageAuthCatalogUpsert(prefix string) string {
	return fmt.Sprintf("INSERT INTO usage_auth_catalog(%s, row_count) VALUES (%s, 1) ON CONFLICT(%s) DO UPDATE SET row_count = usage_auth_catalog.row_count + 1;",
		strings.Join(usageAuthCatalogKeyColumns, ", "), strings.Join(usageAuthCatalogKeyValues(prefix), ", "),
		strings.Join(usageAuthCatalogKeyColumns, ", "))
}

func usageAuthCatalogRemove(prefix string) string {
	values := usageAuthCatalogKeyValues(prefix)
	match := make([]string, 0, len(values))
	for i, column := range usageAuthCatalogKeyColumns {
		match = append(match, column+" = "+values[i])
	}
	where := strings.Join(match, " AND ")
	return fmt.Sprintf("UPDATE usage_auth_catalog SET row_count = row_count - 1 WHERE %[1]s; DELETE FROM usage_auth_catalog WHERE %[1]s AND row_count <= 0;", where)
}

func usageRollupTableStatements() []string {
	return []string{
		`CREATE TABLE IF NOT EXISTS usage_model_rollup (
			model TEXT PRIMARY KEY,
			request_count INTEGER NOT NULL,
			cost_micro_usd INTEGER NOT NULL,
			input_tokens INTEGER NOT NULL,
			output_tokens INTEGER NOT NULL,
			total_tokens INTEGER NOT NULL,
			cache_read_tokens INTEGER NOT NULL,
			cache_related_tokens INTEGER NOT NULL,
			tps_sum REAL NOT NULL,
			tps_count INTEGER NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS usage_auth_catalog (
			account TEXT NOT NULL,
			auth_index TEXT NOT NULL,
			auth_provider TEXT NOT NULL,
			auth_name TEXT NOT NULL,
			auth_label TEXT NOT NULL,
			auth_email TEXT NOT NULL,
			row_count INTEGER NOT NULL,
			PRIMARY KEY (account, auth_index, auth_provider, auth_name, auth_label, auth_email)
		)`,
	}
}

// usageModelRollupTriggerStatements create the model rollup triggers. Routine
// integer updates take the delta path; model or TPS changes, deletes, and inserts
// are the only paths that recompute TPS.
func usageModelRollupTriggerStatements() []string {
	counterColumns := strings.Join(usageModelCounterUpdateColumns, ", ")
	return []string{
		"CREATE TRIGGER usage_ledger_model_rollup_insert AFTER INSERT ON usage_ledger BEGIN " +
			usageModelRollupUpsert("NEW.") + " END",
		"CREATE TRIGGER usage_ledger_model_rollup_counts_update AFTER UPDATE OF " + counterColumns + " ON usage_ledger " +
			"WHEN OLD.model = NEW.model AND OLD.tokens_per_second IS NEW.tokens_per_second BEGIN " +
			usageModelCounterDelta() + " END",
		"CREATE TRIGGER usage_ledger_model_rollup_model_update AFTER UPDATE OF model, tokens_per_second, " + counterColumns +
			" ON usage_ledger WHEN OLD.model IS NOT NEW.model OR OLD.tokens_per_second IS NOT NEW.tokens_per_second BEGIN " +
			usageModelCounterRemove("OLD.") + " " + usageModelCounterAdd("NEW.") + " " +
			usageModelTPSRecompute("OLD.model, NEW.model") + " END",
		"CREATE TRIGGER usage_ledger_model_rollup_delete AFTER DELETE ON usage_ledger BEGIN " +
			usageModelCounterRemove("OLD.") + " " + usageModelTPSRecompute("OLD.model") + " END",
	}
}

func usageRollupTriggerStatements() []string {
	authColumns := strings.Join(usageAuthCatalogUpdateColumns, ", ")
	statements := usageModelRollupTriggerStatements()
	return append(statements,
		"CREATE TRIGGER usage_ledger_auth_catalog_insert AFTER INSERT ON usage_ledger WHEN "+usageAuthCatalogFilter("NEW.")+
			" BEGIN "+usageAuthCatalogUpsert("NEW.")+" END",
		"CREATE TRIGGER usage_ledger_auth_catalog_update_old AFTER UPDATE OF "+authColumns+" ON usage_ledger WHEN "+
			usageAuthCatalogFilter("OLD.")+" BEGIN "+usageAuthCatalogRemove("OLD.")+" END",
		"CREATE TRIGGER usage_ledger_auth_catalog_update_new AFTER UPDATE OF "+authColumns+" ON usage_ledger WHEN "+
			usageAuthCatalogFilter("NEW.")+" BEGIN "+usageAuthCatalogUpsert("NEW.")+" END",
		"CREATE TRIGGER usage_ledger_auth_catalog_delete AFTER DELETE ON usage_ledger WHEN "+usageAuthCatalogFilter("OLD.")+
			" BEGIN "+usageAuthCatalogRemove("OLD.")+" END",
	)
}

// usageRollupBackfillStatements populates both rollups from existing ledger rows
// in the migration transaction. They use the same expressions as the triggers.
func usageRollupBackfillStatements() []string {
	terms := usageModelRollupTerms("")
	columns := make([]string, 0, len(terms))
	aggregates := make([]string, 0, len(terms))
	for _, term := range terms {
		columns = append(columns, term.column)
		aggregates = append(aggregates, "COALESCE(SUM("+term.expr+"), 0)")
	}
	modelBackfill := fmt.Sprintf("INSERT INTO usage_model_rollup(model, %s) SELECT model, %s FROM usage_ledger GROUP BY model;",
		strings.Join(columns, ", "), strings.Join(aggregates, ", "))

	keyValues := usageAuthCatalogKeyValues("")
	aliased := make([]string, 0, len(keyValues))
	for i, column := range usageAuthCatalogKeyColumns {
		aliased = append(aliased, keyValues[i]+" AS "+column)
	}
	authBackfill := fmt.Sprintf("INSERT INTO usage_auth_catalog(%[1]s, row_count) SELECT %[1]s, COUNT(1) FROM (SELECT %[2]s FROM usage_ledger WHERE %[3]s) GROUP BY %[1]s;",
		strings.Join(usageAuthCatalogKeyColumns, ", "), strings.Join(aliased, ", "), usageAuthCatalogFilter(""))
	return []string{modelBackfill, authBackfill}
}

// usageRollupMigrationStatements creates both rollups, their triggers, and the backfill.
func usageRollupMigrationStatements() []string {
	statements := usageRollupTableStatements()
	statements = append(statements, usageRollupTriggerStatements()...)
	return append(statements, usageRollupBackfillStatements()...)
}
