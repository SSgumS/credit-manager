package store

import "testing"

// Only a rule written to match any name is a catch-all; a broad rule keeps its
// price for the names it matches.
func TestOnlyARuleForAnyNameIsACatchAll(t *testing.T) {
	for _, tc := range []struct {
		kind     MatchKind
		catchAll []string
		own      []string
	}{
		{MatchGlob, []string{"*", "**"}, []string{"c*", "*-*", "*/*", "*model*", "?*", "[a-z]*", "claude-*", "claude/model-1"}},
		{MatchRegexp, []string{".*", "^.*$", ".+", "^.+$", "(?i).*", "(?s)^(.*)$", ".*?", "."},
			[]string{"model", "-", "^[a-z]", "^c", "a*", "^claude.*", ".*-1$", "(claude)?.*", "^[^ ]+$", "claude|.*", `[\s\S]*`}},
		{MatchExact, nil, []string{"*"}},
	} {
		for want, patterns := range map[bool][]string{false: tc.catchAll, true: tc.own} {
			for _, pattern := range patterns {
				rule := PricingRule{ID: "rule", MatchKind: tc.kind, Pattern: pattern}
				matched := false
				for _, name := range []string{"claude-model-1", "claude/model-1", "*"} {
					if ok, err := ruleMatches(rule, name); err != nil || !ok {
						continue
					}
					matched = true
					if own, err := HasOwnPricingRule([]PricingRule{rule}, name); err != nil || own != want {
						t.Errorf("%s %q for %q: own = %v, want %v (err=%v)", tc.kind, pattern, name, own, want, err)
					}
				}
				if !matched {
					t.Errorf("%s %q matches no name of the test", tc.kind, pattern)
				}
			}
		}
	}
}
