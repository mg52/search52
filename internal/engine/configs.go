package engine

import (
	"os"
	"strconv"
)

var (
	// MaxPrefixTerms caps how many terms are stored per prefix key (first seen
	// wins). At query time the whole bucket is ranked by document frequency;
	// single-term search keeps the top SingleTermMaxPrefixTokens (all of them if
	// a filter leaves the page short), multi-term search the top
	// MultiTermMaxPrefixTokens for the last token (all of them if the page is short).
	MaxPrefixTerms = 200
	// MaxFuzzyTerms caps how many SymSpell candidates are collected per query
	// token before they are ranked by document frequency; single-term search
	// keeps the top SingleTermMaxFuzzyTokens, multi-term keeps all of them.
	MaxFuzzyTerms             = 30
	ExactMatchBoost           = 10
	SingleTermMaxPrefixTokens = 3
	SingleTermMaxFuzzyTokens  = 2
	// MultiTermMaxPrefixTokens caps the ranked completions used for the last
	// token of a multi-term query; each one is probed per scanned document. The
	// rest of the bucket is used only when these leave the page short.
	MultiTermMaxPrefixTokens = 50
	SingleTermSkipWholeScan  = false
	MultiTermSkipWholeScan   = false
)

func init() {
	if v := os.Getenv("SEARCH52_MAX_PREFIX_TERMS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			MaxPrefixTerms = n
		}
	}
	if v := os.Getenv("SEARCH52_MAX_FUZZY_TERMS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			MaxFuzzyTerms = n
		}
	}
	if v := os.Getenv("SEARCH52_EXACT_MATCH_BOOST"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			ExactMatchBoost = n
		}
	}
	if v := os.Getenv("SEARCH52_SINGLE_TERM_MAX_PREFIX_TOKENS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			SingleTermMaxPrefixTokens = n
		}
	}
	if v := os.Getenv("SEARCH52_SINGLE_TERM_MAX_FUZZY_TOKENS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			SingleTermMaxFuzzyTokens = n
		}
	}
	if v := os.Getenv("SEARCH52_MULTI_TERM_MAX_PREFIX_TOKENS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			MultiTermMaxPrefixTokens = n
		}
	}
	if v := os.Getenv("SEARCH52_SINGLE_TERM_SKIP_WHOLE_SCAN"); v != "" {
		SingleTermSkipWholeScan = v == "true" || v == "1"
	}
	if v := os.Getenv("SEARCH52_MULTI_TERM_SKIP_WHOLE_SCAN"); v != "" {
		MultiTermSkipWholeScan = v == "true" || v == "1"
	}
}
