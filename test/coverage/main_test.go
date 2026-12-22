package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestInventory(t *testing.T) {
	const app = "vm/cmd/app/main.go"
	const tool = "vm/test/tool/main.go"
	packages := []string{"vm/cmd/app"}
	files := app + "\n" + tool + "\n"
	if err := checkInventory(files, packages, []string{tool}); err != nil {
		t.Fatal(err)
	}
	if checkInventory(files, packages, []string{app, tool}) == nil {
		t.Error("accepted an exclusion for runtime code")
	}
	if checkInventory(files+"vm/internal/lost/file.go\n", packages, []string{tool}) == nil {
		t.Error("missed an unaccounted file")
	}
}

func TestReport(t *testing.T) {
	const command = "vm/cmd/app/main.go:2.1,4.2 2 1\n"
	const dependency = "vm/internal/shared/file.go:3.1,3.8 1 "
	const hit = dependency + "1\n"
	const miss = dependency + "0\n"
	packages := []string{"vm/cmd/app", "vm/internal/shared"}
	for _, tc := range []struct {
		name, records string
		limit         int
		want, wantErr string
	}{
		{"union across tests", command + miss + hit + miss, 0, "Runtime: 3/3 covered", ""},
		{"untested dependency", command + miss, 1, "vm/internal/shared/file.go:3.1,3.8 (1)", ""},
		{"omitted dependency", command, 1, "", "no statement coverage data for vm/internal/shared"},
		{"rounded 100 percent", "vm/cmd/app/main.go:1.1,5000.1 4999 1\n" + miss, 0, "4999/5000 covered", "exceeds"},
		{"over allowance", command + miss, 0, "2/3 covered", "exceeds"},
		{"obsolete allowance", command + hit, 1, "3/3 covered", "lower -want-uncovered to 0"},
		{"inconsistent", command + hit + strings.Replace(miss, " 1 ", " 2 ", 1), 0, "", "conflicting"},
		{"unexpected package", command + hit + "vm/test/helper.go:1.1,2.1 1 1\n", 0, "", "unexpected package"},
		{"truncated", command + hit + dependency, 0, "", "invalid profile record"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var output bytes.Buffer
			err := report(strings.NewReader("mode: set\n"+tc.records), &output, packages, tc.limit)
			if (err == nil) != (tc.wantErr == "") || err != nil && !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("report error = %v, want %q", err, tc.wantErr)
			}
			if !strings.Contains(output.String(), tc.want) {
				t.Errorf("output = %q, want substring %q", output.String(), tc.want)
			}
		})
	}
}
