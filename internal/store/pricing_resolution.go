package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/yuluo688/credit-manager/internal/money"
)

// Pricing basis names the rule that priced a ledger row.
const (
	BasisRequested = "requested"
	BasisBackend   = "backend"
	BasisDefault   = "default"
	BasisNone      = "none"
)

const (
	ResolutionPriced   = "priced"
	ResolutionUnpriced = "unpriced"
	// ResolutionRuleLost marks a name billed before install whose rule was
	// deleted before any copy was kept; stored amounts must not change.
	ResolutionRuleLost = "rule_lost"
)

const (
	pricingBasisMigration     = 37
	lostPricingNamesFilledKey = "pricing_lost_names_filled"
	// No model can have these names, so only a catch-all matches them.
	catchAllProbe      = "cm-no-such-model-7f3a9c"
	catchAllSlashProbe = "cm-no-such/model-7f3a9c"
)

type Resolution struct {
	Status      string
	Basis       string
	RuleID      *string
	PricedModel string
	Price       money.PricePerMTok
	Tiers       []money.PriceTier
}

// Cost bills usage with the resolved card. An empty accounting mode follows the
// name whose rule was used, never the auth provider, which can be stale.
func (r Resolution) Cost(usage money.TokenUsage, serviceTier string) (money.MicroUSD, error) {
	return money.CostFor(usage, money.SelectPrice(r.Price, r.Tiers, usage, serviceTier), r.PricedModel, "")
}

type pricingRuleVersion struct {
	rule    PricingRule
	retired int64
}

// Rulebook is the price rules as loaded at one moment. With history it answers
// for any time; without, only for the present.
type Rulebook struct {
	current   []PricingRule
	versions  []pricingRuleVersion
	installAt int64
	lost      map[string]bool
	regexps   map[string]*regexp.Regexp
	at        map[int64][]PricingRule
}

func newRulebook(current []PricingRule) *Rulebook {
	book := &Rulebook{current: current, lost: map[string]bool{}, regexps: map[string]*regexp.Regexp{}, at: map[int64][]PricingRule{}}
	book.compile(current)
	return book
}

func (b *Rulebook) compile(rules []PricingRule) {
	for _, rule := range rules {
		if rule.MatchKind != MatchRegexp {
			continue
		}
		// An invalid pattern is reported by match, only if resolution reaches it.
		if compiled, err := regexp.Compile(rule.Pattern); err == nil {
			b.regexps[rule.Pattern] = compiled
		}
	}
}

func (b *Rulebook) match(rule PricingRule, model string) (bool, error) {
	if rule.MatchKind == MatchRegexp {
		if compiled := b.regexps[rule.Pattern]; compiled != nil {
			return compiled.MatchString(model), nil
		}
	}
	return ruleMatches(rule, model)
}

// BeforeInstall reports whether a request reserved at this time was billed by
// requested name only.
func (b *Rulebook) BeforeInstall(unixMilli int64) bool { return unixMilli < b.installAt }

func (b *Rulebook) rulesAt(unixMilli int64) []PricingRule {
	if b.installAt == 0 {
		return b.current
	}
	unixMilli = max(unixMilli, b.installAt)
	if rules, ok := b.at[unixMilli]; ok {
		return rules
	}
	var rules []PricingRule
	for _, rule := range b.current {
		if rule.UpdatedAt.UnixMilli() <= unixMilli {
			rules = append(rules, rule)
		}
	}
	for _, version := range b.versions {
		if version.rule.UpdatedAt.UnixMilli() <= unixMilli && unixMilli < version.retired {
			rules = append(rules, version.rule)
		}
	}
	sortPricingRules(rules)
	b.at[unixMilli] = rules
	return rules
}

// winner returns the winning rule for a name and whether it is the name's own,
// that is, not a catch-all.
func (b *Rulebook) winner(rules []PricingRule, model string) (rule PricingRule, found, own bool, err error) {
	if model == "" {
		return PricingRule{}, false, false, nil
	}
	rule, err = firstMatchingRule(rules, model, b.match)
	if errors.Is(err, ErrPricingRuleNotFound) {
		return PricingRule{}, false, false, nil
	}
	if err != nil {
		return PricingRule{}, false, false, err
	}
	catchAll, err := b.isCatchAll(rule)
	if err != nil {
		return PricingRule{}, false, false, err
	}
	return rule, true, !catchAll, nil
}

// Winner is the winning rule among the present rules.
func (b *Rulebook) Winner(model string) (rule PricingRule, found, own bool, err error) {
	return b.winner(b.current, strings.TrimSpace(model))
}

// HasOwnRule reports whether any present rule is more than a catch-all.
func (b *Rulebook) HasOwnRule() (bool, error) {
	for _, rule := range b.current {
		catchAll, err := b.isCatchAll(rule)
		if err != nil || !catchAll {
			return !catchAll, err
		}
	}
	return false, nil
}

func (b *Rulebook) isCatchAll(rule PricingRule) (bool, error) {
	for _, probe := range []string{catchAllProbe, catchAllSlashProbe} {
		matched, err := b.match(rule, probe)
		if err != nil || matched {
			return matched, err
		}
	}
	return false, nil
}

// BackendRule is the present rule that would price an alias served by backend.
func (b *Rulebook) BackendRule(backend string) (PricingRule, bool, error) {
	return b.backendRule(b.current, strings.TrimSpace(backend))
}

// A disabled rule with a price still prices a served request; a disabled rule
// at zero is how the console marks an unpriced model, so it counts as none.
func (b *Rulebook) backendRule(rules []PricingRule, backend string) (PricingRule, bool, error) {
	rule, _, own, err := b.winner(rules, backend)
	if err != nil || !own || switchedOff(rule) {
		return PricingRule{}, false, err
	}
	return rule, true, nil
}

// switchedOff is a disabled rule at zero, which the console creates for an
// unpriced model; it counts as no price.
func switchedOff(rule PricingRule) bool {
	return !rule.Enabled && !hasPrice(rule.Price, rule.Tiers)
}

func hasPrice(price money.PricePerMTok, tiers []money.PriceTier) bool {
	if price.IsPerImage() {
		return price.PerImage > 0
	}
	cards := []money.PricePerMTok{price}
	for _, tier := range tiers {
		cards = append(cards, tier.Price)
	}
	for _, card := range cards {
		if card.Input > 0 || card.Output > 0 || card.Reasoning > 0 || card.Cached > 0 || card.CacheRead > 0 || card.CacheCreation > 0 {
			return true
		}
	}
	return false
}

func ruleResolution(basis string, rule PricingRule, priced string) Resolution {
	id := rule.ID
	return Resolution{Status: ResolutionPriced, Basis: basis, RuleID: &id, PricedModel: priced, Price: rule.Price, Tiers: rule.Tiers}
}

// Resolve prices a request reserved at unixMilli. This is the one definition of
// the pricing order.
func (b *Rulebook) Resolve(unixMilli int64, requested, backend string, policy UnknownPricingPolicyInput) (Resolution, error) {
	requested, backend = strings.TrimSpace(requested), strings.TrimSpace(backend)
	rules := b.rulesAt(unixMilli)
	rule, found, own, err := b.winner(rules, requested)
	if err != nil {
		return Resolution{}, err
	}
	// A switched-off unpriced model says nothing about what a lost name was
	// billed before install.
	if own && !(switchedOff(rule) && b.BeforeInstall(unixMilli) && b.lost[requested]) {
		return ruleResolution(BasisRequested, rule, requested), nil
	}
	if b.BeforeInstall(unixMilli) {
		if b.lost[requested] {
			return b.restored(requested)
		}
	} else {
		backendRule, ok, err := b.backendRule(rules, backend)
		if err != nil {
			return Resolution{}, err
		}
		if ok {
			return ruleResolution(BasisBackend, backendRule, backend), nil
		}
	}
	switch {
	case found && hasPrice(rule.Price, rule.Tiers):
		return ruleResolution(BasisDefault, rule, requested), nil
	case found:
		id := rule.ID
		return Resolution{Status: ResolutionUnpriced, Basis: BasisNone, RuleID: &id}, nil
	case policy.Policy == "default" && policy.Default != nil && hasPrice(*policy.Default, nil):
		return Resolution{Status: ResolutionPriced, Basis: BasisDefault, PricedModel: requested, Price: *policy.Default}, nil
	default:
		return Resolution{Status: ResolutionUnpriced, Basis: BasisNone}, nil
	}
}

// restored fills the gap of a lost name with the first own rule created for it
// after install.
func (b *Rulebook) restored(requested string) (Resolution, error) {
	for _, boundary := range b.boundaries() {
		rule, _, own, err := b.winner(b.rulesAt(boundary), requested)
		if err != nil {
			return Resolution{}, err
		}
		if own && !switchedOff(rule) {
			return ruleResolution(BasisRequested, rule, requested), nil
		}
	}
	return Resolution{Status: ResolutionRuleLost, Basis: BasisNone}, nil
}

// boundaries lists, ascending, install time and every later moment the rules
// changed.
func (b *Rulebook) boundaries() []int64 {
	out := []int64{b.installAt}
	add := func(value int64) {
		if value > b.installAt {
			out = append(out, value)
		}
	}
	for _, rule := range b.current {
		add(rule.UpdatedAt.UnixMilli())
	}
	for _, version := range b.versions {
		add(version.rule.UpdatedAt.UnixMilli())
		add(version.retired)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// PricingSegment is one stretch of time with a constant price for a pair. It
// covers times before UntilUnixMS; the last segment has none.
type PricingSegment struct {
	UntilUnixMS *int64              `json:"until_unix_ms,omitempty"`
	Status      string              `json:"status"`
	Basis       string              `json:"basis"`
	RuleID      *string             `json:"rule_id"`
	PricedModel string              `json:"priced_model,omitempty"`
	Price       *money.PricePerMTok `json:"price,omitempty"`
	Tiers       []money.PriceTier   `json:"tiers,omitempty"`
}

func (b *Rulebook) segments(requested, backend string, policy UnknownPricingPolicyInput) ([]PricingSegment, error) {
	var out []PricingSegment
	var previous string
	for _, from := range append([]int64{b.installAt - 1}, b.boundaries()...) {
		resolution, err := b.Resolve(from, requested, backend, policy)
		if err != nil {
			return nil, err
		}
		segment := PricingSegment{Status: resolution.Status, Basis: resolution.Basis, RuleID: resolution.RuleID}
		if resolution.Status == ResolutionPriced {
			price := resolution.Price
			segment.PricedModel, segment.Price, segment.Tiers = resolution.PricedModel, &price, resolution.Tiers
		}
		encoded, err := json.Marshal(segment)
		if err != nil {
			return nil, fmt.Errorf("encode pricing segment: %w", err)
		}
		if string(encoded) == previous {
			continue
		}
		previous = string(encoded)
		if len(out) > 0 {
			until := from
			out[len(out)-1].UntilUnixMS = &until
		}
		out = append(out, segment)
	}
	return out, nil
}

// CurrentRulebook loads the present rules only.
func (s *Store) CurrentRulebook(ctx context.Context) (*Rulebook, error) {
	rules, err := s.ListPricingRules(ctx)
	if err != nil {
		return nil, fmt.Errorf("list pricing rules: %w", err)
	}
	return newRulebook(rules), nil
}

// PricingHistory loads the present rules with every earlier version.
func (s *Store) PricingHistory(ctx context.Context) (*Rulebook, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("begin pricing history read: %w", err)
	}
	defer tx.Rollback()
	rules, err := listPricingRulesTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	book := newRulebook(rules)
	if err := book.loadHistory(ctx, tx); err != nil {
		return nil, err
	}
	return book, tx.Commit()
}

func (b *Rulebook) loadHistory(ctx context.Context, tx *sql.Tx) error {
	if err := tx.QueryRowContext(ctx, `SELECT CAST(applied_at_unix_ms AS INTEGER) FROM schema_migrations WHERE version = ?`,
		pricingBasisMigration).Scan(&b.installAt); err != nil {
		return fmt.Errorf("read pricing install time: %w", err)
	}
	rows, err := tx.QueryContext(ctx, `SELECT `+pricingRuleColumns+`, retired_at_unix_ms FROM pricing_rule_versions`)
	if err != nil {
		return fmt.Errorf("list pricing rule versions: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var version pricingRuleVersion
		rule, err := scanPricingRule(extraColumns{rows, []any{&version.retired}})
		if err != nil {
			return err
		}
		version.rule = rule
		b.versions = append(b.versions, version)
		b.compile([]PricingRule{rule})
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	names, err := queryStrings(ctx, tx, `SELECT model FROM pricing_lost_names`)
	if err != nil {
		return fmt.Errorf("list lost pricing names: %w", err)
	}
	for _, name := range names {
		b.lost[name] = true
	}
	return nil
}

type extraColumns struct {
	row   rowScanner
	extra []any
}

func (e extraColumns) Scan(dest ...any) error { return e.row.Scan(append(dest, e.extra...)...) }

type rowsQuerier interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func queryStrings(ctx context.Context, db rowsQuerier, query string, args ...any) ([]string, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			return nil, err
		}
		out = append(out, value)
	}
	return out, rows.Err()
}

// FillLostPricingNames records, once, the billed names whose price can no
// longer be derived: no own rule and no default price.
func (s *Store) FillLostPricingNames(ctx context.Context, policy UnknownPricingPolicyInput) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var filled int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(1) FROM plugin_settings WHERE key = ?`, lostPricingNamesFilledKey).Scan(&filled); err != nil {
		return fmt.Errorf("read lost pricing names marker: %w", err)
	}
	if filled > 0 {
		return nil
	}
	rules, err := listPricingRulesTx(ctx, tx)
	if err != nil {
		return err
	}
	book := newRulebook(rules)
	names, err := queryStrings(ctx, tx, `SELECT DISTINCT model FROM usage_ledger WHERE cost_micro_usd > 0`)
	if err != nil {
		return fmt.Errorf("list billed models: %w", err)
	}
	for _, name := range names {
		resolution, err := book.Resolve(0, name, "", policy)
		if err != nil {
			return err
		}
		rule, _, own, err := book.Winner(name)
		if err != nil {
			return err
		}
		if resolution.Status == ResolutionPriced && !(own && switchedOff(rule)) {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO pricing_lost_names(model) VALUES (?)`, strings.TrimSpace(name)); err != nil {
			return fmt.Errorf("record lost pricing name: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO plugin_settings(key, value) VALUES (?, '1')`, lostPricingNamesFilledKey); err != nil {
		return fmt.Errorf("mark lost pricing names: %w", err)
	}
	return tx.Commit()
}

// RecentBackendModels lists the models that served a requested name since then.
func (s *Store) RecentBackendModels(ctx context.Context, model string, sinceUnixMilli int64) ([]string, error) {
	return queryStrings(ctx, s.db, `SELECT DISTINCT upstream_response_model FROM usage_ledger INDEXED BY usage_ledger_created_idx
		WHERE created_at_unix_ms >= ? AND model = ? AND upstream_response_model <> ''`, sinceUnixMilli, model)
}
