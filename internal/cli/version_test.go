// Copyright 2026 Spectrum Labs LLC
// SPDX-License-Identifier: Apache-2.0

package cli

import "testing"

func TestVersionOr(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, set, module, want string
	}{
		{"a release build keeps the version it was given", "v0.5.0", "v0.4.0", "v0.5.0"},
		{"go install module@version reports the module version", "dev", "v0.5.0", "v0.5.0"},
		{"a build from a working copy with no version recorded", "dev", "(devel)", "dev"},
		{"a test binary records no module version", "dev", "", "dev"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := versionOr(tt.set, tt.module); got != tt.want {
				t.Errorf("versionOr(%q, %q) = %q, want %q", tt.set, tt.module, got, tt.want)
			}
		})
	}
}
