// Command coverage measures offline statement coverage of the shipped commands
// and their first-party dependencies. Run from the vm module root.
package main

import (
	"bufio"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

func main() {
	limit := flag.Int("want-uncovered", 0, "expected number of uncovered runtime statements")
	flag.Parse()
	if err := run(*limit); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// Only standalone test tools may be left out. A new file outside the command
// dependency graph needs an explicit decision, even in a new package.
var excluded = []string{
	"github.com/kurtb/safeclaude/vm/test/coverage/main.go",
	"github.com/kurtb/safeclaude/vm/test/release-scan/main.go",
	"github.com/kurtb/safeclaude/vm/test/release-version/main.go",
}

func checkInventory(files string, packages, exclusions []string) error {
	var omitted []string
	for line := range strings.Lines(files) {
		file := strings.TrimSuffix(line, "\n")
		if !slices.Contains(packages, path.Dir(file)) {
			omitted = append(omitted, file)
		}
	}
	slices.Sort(omitted)
	if !slices.Equal(omitted, exclusions) {
		return fmt.Errorf("files outside the runtime %v differ from expected exclusions %v", omitted, exclusions)
	}
	return nil
}

func run(limit int) error {
	// Select the same packages for instrumentation and testing. In particular,
	// a package without its own tests must still contribute to the denominator.
	list := exec.Command("go", "list", "-deps", "-f", "{{if and .Module .Module.Main}}{{.ImportPath}}{{end}}", "./cmd/...")
	list.Stderr = os.Stderr
	output, err := list.Output()
	if err != nil {
		return fmt.Errorf("list runtime packages: %w", err)
	}
	packages := strings.Fields(string(output))
	if len(packages) == 0 {
		return fmt.Errorf("no runtime packages found")
	}
	slices.Sort(packages)
	inventory := exec.Command("go", "list", "-f", `{{range .GoFiles}}{{$.ImportPath}}/{{.}}{{"\n"}}{{end}}`, "./...")
	inventory.Stderr = os.Stderr
	files, err := inventory.Output()
	if err != nil {
		return fmt.Errorf("list source files: %w", err)
	}
	if err := checkInventory(string(files), packages, excluded); err != nil {
		return err
	}
	for _, file := range excluded {
		fmt.Println("Excluded test tool:", file)
	}
	dir, err := os.MkdirTemp("", "devvm-coverage-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	profile := path.Join(dir, "runtime.out")
	args := []string{"test", "-count=1", "-covermode=set", "-coverpkg=" + strings.Join(packages, ","), "-coverprofile=" + profile}
	test := exec.Command("go", append(args, packages...)...)
	test.Stdout, test.Stderr = os.Stdout, os.Stderr
	if err := test.Run(); err != nil {
		return fmt.Errorf("test runtime: %w", err)
	}
	file, err := os.Open(profile)
	if err != nil {
		return err
	}
	defer file.Close()
	return report(file, os.Stdout, packages, limit)
}

type block struct {
	statements int
	covered    bool
}

// A set profile records file:startLine.startCol,endLine.endCol statements hit.
var record = regexp.MustCompile(`^(.+\.go:[0-9]+\.[0-9]+,[0-9]+\.[0-9]+) ([0-9]+) ([01])$`)

func report(profile io.Reader, out io.Writer, packages []string, limit int) error {
	blocks := make(map[string]map[string]block)
	for _, pkg := range packages {
		blocks[pkg] = make(map[string]block)
	}
	scanner := bufio.NewScanner(profile)
	if !scanner.Scan() || scanner.Text() != "mode: set" {
		return fmt.Errorf("expected a set coverage profile")
	}
	for scanner.Scan() {
		line := scanner.Text()
		fields := record.FindStringSubmatch(line)
		if fields == nil {
			return fmt.Errorf("invalid profile record %q", line)
		}
		location := fields[1]
		pkg := path.Dir(location)
		if blocks[pkg] == nil {
			return fmt.Errorf("unexpected package %s", pkg)
		}
		n, err := strconv.Atoi(fields[2])
		if err != nil {
			return err
		}
		// Each test binary can contribute the same dependency block.
		old, found := blocks[pkg][location]
		if found && old.statements != n {
			return fmt.Errorf("conflicting statement counts for %s", location)
		}
		blocks[pkg][location] = block{n, old.covered || fields[3] == "1"}
	}
	if err := scanner.Err(); err != nil {
		return err
	}

	var total, missing int
	for _, pkg := range packages {
		var statements, uncovered int
		var gaps []string
		for location, b := range blocks[pkg] {
			statements += b.statements
			if !b.covered && b.statements > 0 {
				uncovered += b.statements
				gaps = append(gaps, fmt.Sprintf("  %s (%d)", location, b.statements))
			}
		}
		if statements == 0 {
			return fmt.Errorf("no statement coverage data for %s", pkg)
		}
		fmt.Fprintf(out, "%s: %d/%d covered\n", pkg, statements-uncovered, statements)
		slices.Sort(gaps)
		for _, gap := range gaps {
			fmt.Fprintln(out, gap)
		}
		total += statements
		missing += uncovered
	}
	fmt.Fprintf(out, "Runtime: %d/%d covered, %d uncovered (expected %d)\n", total-missing, total, missing, limit)
	if missing > limit {
		return fmt.Errorf("runtime exceeds the uncovered statement limit by %d", missing-limit)
	}
	if missing < limit {
		return fmt.Errorf("coverage improved: lower -want-uncovered to %d", missing)
	}
	return nil
}
