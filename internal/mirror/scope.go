// Copyright 2026 Spectrum Labs LLC
// SPDX-License-Identifier: Apache-2.0

package mirror

import (
	"errors"
	"fmt"
	"path"
	"strings"
)

// Patterns over repository keys: the pull-through allow list and the scope
// of an upstream use the same ones, matched here and nowhere else.
//
// A pattern is a glob (path.Match) over the whole key, for example
// "meta-llama/*" or "*/*-GGUF". The key of a dataset begins with
// "datasets/" and a glob's * never matches a slash, so those patterns name
// models only, and "datasets/meta-llama/*" or "datasets/*/*" name datasets.

// MatchAny reports whether the key matches one of the patterns. A pattern
// that is not valid matches nothing.
func MatchAny(patterns []string, key string) bool {
	for _, pattern := range patterns {
		if ok, _ := path.Match(pattern, key); ok {
			return true
		}
	}
	return false
}

// CheckPattern reports whether pattern is a valid glob.
func CheckPattern(pattern string) error {
	if _, err := path.Match(pattern, "a/b"); err != nil {
		return fmt.Errorf("%q is not a valid pattern", pattern)
	}
	return nil
}

// CheckScopePattern is CheckPattern for a pattern of an upstream's scope,
// which must also be able to match a repository: two parts for a model
// (namespace/name) or three for a dataset (datasets/namespace/name). A scope
// pattern that cannot match anything would leave the upstream asked for
// nothing at all, which is never what was meant, so it is refused.
func CheckScopePattern(pattern string) error {
	if err := CheckPattern(pattern); err != nil {
		return err
	}
	parts := strings.Split(pattern, "/")
	switch {
	case len(parts) == 2:
		return nil
	case len(parts) == 3:
		if ok, _ := path.Match(parts[0], "datasets"); ok {
			return nil
		}
	}
	return fmt.Errorf("%q cannot match any repository: a pattern is namespace/name for models or datasets/namespace/name for datasets", pattern)
}

// checkScope checks every pattern of a scope.
func checkScope(scope []string) error {
	var errs []error
	for _, pattern := range scope {
		if err := CheckScopePattern(pattern); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// eligible is the upstreams that may be asked about the repository with key
// key, in order: those whose scope matches it when any does, and otherwise
// those with no scope. With no scope configured, that is every upstream.
func (s *Upstreams) eligible(key string) []member {
	if !s.scoped {
		return s.members
	}
	var claimed, open []member
	for _, m := range s.members {
		switch {
		case len(m.up.Scope) == 0:
			open = append(open, m)
		case MatchAny(m.up.Scope, key):
			claimed = append(claimed, m)
		}
	}
	if len(claimed) > 0 {
		return claimed
	}
	return open
}
