package preflight

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
)

type metadata struct {
	checker
	candidates     map[string]string
	broken         map[string]bool
	versions       map[string]map[string][]string
	targets        map[string]target
	trusted, parts string
}

// Keep the APT cache in memory, even when running the installer as root.
func (c checker) apt(ctx context.Context, name, action string, args ...string) (string, error) {
	options := []string{"-o", "Dir::Cache::pkgcache=", "-o", "Dir::Cache::srcpkgcache=", action}
	return c.output(ctx, name, append(options, args...)...)
}

func (c checker) metadata(ctx context.Context, checks []requirement, candidates bool) (*metadata, error) {
	config, err := c.output(ctx, "apt-config", "shell", "STATUS", "Dir::State::status/f",
		"TRUSTED", "Dir::Etc::trusted/f", "PARTS", "Dir::Etc::trustedparts/d")
	if err != nil {
		return nil, err
	}
	paths := make(map[string]string)
	for line := range strings.Lines(config) {
		key, value, _ := strings.Cut(strings.TrimSuffix(line, "\n"), "=")
		// apt-config shell single-quotes its paths. Never evaluate its output.
		paths[key] = strings.ReplaceAll(strings.Trim(value, "'"), "'\\''", "'")
	}
	m := &metadata{checker: c, trusted: paths["TRUSTED"], parts: paths["PARTS"],
		candidates: make(map[string]string), broken: make(map[string]bool)}
	var names []string
	for _, check := range checks {
		names = append(names, check.name)
	}
	policy, err := c.apt(ctx, "apt-cache", "policy", names...)
	if err != nil {
		return nil, err
	}
	var pkg string
	for line := range strings.Lines(policy) {
		if !strings.HasPrefix(line, " ") {
			pkg = strings.TrimSuffix(strings.TrimSpace(line), ":")
		} else if v, ok := strings.CutPrefix(line, "  Candidate: "); ok {
			m.candidates[pkg] = strings.TrimSpace(v)
		}
	}
	if !candidates {
		broken, err := c.apt(ctx, "apt-cache", "policy", "?broken")
		if err != nil {
			return nil, err
		}
		for line := range strings.Lines(broken) {
			if !strings.HasPrefix(line, " ") {
				m.broken[strings.TrimSuffix(strings.TrimSpace(line), ":")] = true
			}
		}
	}
	listing, err := c.apt(ctx, "apt-cache", "showpkg", names...)
	if err != nil {
		return nil, err
	}
	m.versions, err = versionFiles(listing, paths["STATUS"])
	if err != nil {
		return nil, err
	}
	targets, err := c.apt(ctx, "apt-get", "indextargets", "--format", targetFormat, "Created-By: Packages")
	if err != nil {
		return nil, err
	}
	m.targets, err = parseTargets(targets)
	return m, err
}

// Unlike policy's human-readable repository descriptions, showpkg lists every
// Packages filename associated with a version, including status-only versions.
func versionFiles(listing, status string) (map[string]map[string][]string, error) {
	files := make(map[string]map[string][]string)
	var pkg string
	var versions bool
	for line := range strings.Lines(listing) {
		line = strings.TrimRight(line, " \n")
		switch {
		case strings.HasPrefix(line, "Package: "):
			pkg = strings.TrimPrefix(line, "Package: ")
			if files[pkg] == nil {
				files[pkg] = make(map[string][]string)
			}
			versions = false
		case line == "Versions:":
			versions = true
		case strings.HasPrefix(line, "Reverse Depends:"):
			versions = false
		case versions && line != "" && !strings.HasPrefix(line, " "):
			v, indexes, ok := strings.Cut(line, " (")
			if !ok || files[pkg] == nil || !strings.HasSuffix(indexes, ")") {
				return nil, fmt.Errorf("cannot read APT index metadata for %s", pkg)
			}
			for _, file := range strings.Split(strings.TrimSuffix(indexes, ")"), ") (") {
				if file != status {
					files[pkg][v] = append(files[pkg][v], indexName(file))
				}
			}
		}
	}
	return files, nil
}

func (c checker) older(ctx context.Context, left, right string) (bool, error) {
	_, err := c.output(ctx, "dpkg", "--compare-versions", left, "lt", right)
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return false, nil
	}
	return err == nil, err
}

func upstream(version string) string {
	if _, rest, ok := strings.Cut(version, ":"); ok {
		version = rest
	}
	if i := strings.LastIndexByte(version, '-'); i >= 0 {
		version = version[:i]
	}
	return version
}

func (m *metadata) check(ctx context.Context, req requirement, pkg installed, candidates bool) (string, error) {
	candidate := m.candidates[req.name]
	if candidate == "" {
		candidate = "(none)"
	}
	version, kind := candidate, "candidate"
	if candidates {
		if candidate == "(none)" {
			return "", errors.New("no APT candidate")
		}
	} else {
		version, kind = pkg.version, "installed"
		switch {
		case version == "":
			return "", errors.New("package not installed")
		case pkg.state != "installed ok":
			return "", fmt.Errorf("incomplete dpkg installation (%s); finish configuring the package", pkg.state)
		case m.broken[req.name]:
			return "", errors.New("broken package dependencies")
		}
	}
	// Only Ubuntu's Jammy updates and security pockets supply a supported
	// 2.4 build. All indexes still have to pass provenance verification below.
	if m.jammy && req.name == "haproxy" && strings.HasPrefix(upstream(version), "2.4.") {
		req.minimum = "2.4.30"
		for _, file := range m.versions[req.name][version] {
			index := m.targets[file]
			if index.publisher != "Ubuntu" || (index.archive != "jammy-updates" && index.archive != "jammy-security") {
				return "", fmt.Errorf("haproxy %s requires Ubuntu 22.04 security or updates packages", version)
			}
		}
	}
	if req.minimum != "" {
		old, err := m.older(ctx, upstream(version), req.minimum)
		if err != nil {
			return "", err
		}
		if old {
			return "", fmt.Errorf("%s %s; need >= %s", kind, version, req.minimum)
		}
	}
	if candidate != version {
		return "", fmt.Errorf("installed %s; APT candidate %s", version, candidate)
	}
	sources, err := m.provenance(ctx, req.name, version)
	if err != nil {
		return "", err
	}
	if candidates {
		return version, nil
	}
	// Pinning can make an outdated version look like the current candidate.
	for other, files := range m.versions[req.name] {
		if other == version {
			continue
		}
		old, err := m.older(ctx, version, other)
		if err != nil {
			return "", err
		}
		if old {
			for _, file := range files {
				if sources[m.targets[file].origin] {
					return "", fmt.Errorf("installed %s; repository offers %s (check APT pins)", version, other)
				}
			}
		}
	}
	if req.binary != "" {
		if err := m.checkBinary(ctx, req.name, req.binary); err != nil {
			return "", err
		}
	}
	first := m.targets[m.versions[req.name][version][0]]
	return fmt.Sprintf("%s (%s, %s/%s)", version, first.site, first.label, first.archive), nil
}
