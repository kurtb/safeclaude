package main

import "testing"

func TestNextTag(t *testing.T) {
	for _, tc := range []struct{ name, latest, bump, override, want string }{
		{"first", "", "patch", "", "v0.0.1"},
		{"patch", "v1.2.9", "patch", "", "v1.2.10"},
		{"minor", "v1.2.9", "minor", "", "v1.3.0"},
		{"major", "v1.2.9", "major", "", "v2.0.0"},
		{"override", "error", "ignored", "3.0.0", "v3.0.0"},
		{"prefixed", "error", "", "v3.0.0", "v3.0.0"},
		{"bad bump", "v1.2.3", "next", "", ""},
		{"bad latest", "v1.2.3-alpha", "patch", "", ""},
		{"overflow", "v1.2.18446744073709551615", "patch", "", ""},
		{"leading zero", "", "", "v1.02.3", ""},
		{"double prefix", "", "", "vv1.2.3", ""},
		{"newline", "", "", "v1.2.3\ntag=v2.0.0", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := nextTag(tc.latest, tc.bump, tc.override)
			if got != tc.want || (err != nil) != (tc.want == "") {
				t.Fatalf("nextTag = %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}
