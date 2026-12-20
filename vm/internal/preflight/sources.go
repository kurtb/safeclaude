package preflight

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

const (
	zabblyURL    = "https://pkgs.zabbly.com/incus/stable/"
	zabblyKey    = "4EFC590696CB15B87C73A3AD82CC8797C838DCFD"
	targetFormat = "$(FILENAME)\t$(METAKEY)\t$(SOURCESENTRY)\t$(REPO_URI)\t$(BASE_URI)\t$(TRUSTED)\t$(ORIGIN)\t$(LABEL)\t$(SUITE)"
)

// APT pins are checked within the same site, label and archive.
type origin struct{ site, label, archive string }

type target struct {
	origin
	publisher, entry, repository, base, release string
	trusted                                     bool
}

func indexName(path string) string {
	switch ext := filepath.Ext(path); ext {
	case ".gz", ".xz", ".bz2", ".lzma", ".lz4", ".zst":
		return strings.TrimSuffix(path, ext)
	}
	return path
}

func parseTargets(listing string) (map[string]target, error) {
	targets := make(map[string]target)
	for line := range strings.Lines(listing) {
		f := strings.Split(strings.TrimSuffix(line, "\n"), "\t")
		if len(f) != 9 {
			return nil, errors.New("cannot read APT index targets")
		}
		file := indexName(f[0])
		repo, err := url.Parse(f[3])
		if err != nil {
			return nil, fmt.Errorf("invalid APT repository: %w", err)
		}
		// APT already encoded the Release directory in the local filename.
		// Strip only this index's MetaKey, leaving the exact mirror/suite prefix.
		prefix, ok := strings.CutSuffix(file, strings.ReplaceAll(f[1], "/", "_"))
		if !ok || f[1] == "" || !filepath.IsAbs(file) {
			return nil, fmt.Errorf("cannot identify Release file for %s", file)
		}
		t := target{
			origin:    origin{repo.Hostname(), f[7], f[8]},
			publisher: f[6], entry: f[2], repository: f[3], base: f[4],
			release: prefix + "Release", trusted: f[5] == "yes",
		}
		if previous, ok := targets[file]; ok && previous != t {
			return nil, fmt.Errorf("conflicting APT sources for %s", file)
		}
		targets[file] = t
	}
	return targets, nil
}

func (m *metadata) provenance(ctx context.Context, name, version string) (map[origin]bool, error) {
	files := m.versions[name][version]
	if len(files) == 0 {
		return nil, fmt.Errorf("%s not offered by a supported repository (no enabled APT index); restore the supported APT source", version)
	}
	sources := make(map[origin]bool)
	for _, file := range files {
		t := m.targets[file]
		if err := m.verify(ctx, t, strings.HasPrefix(name, "incus")); err != nil {
			site := t.site
			if site == "" {
				site = file
			}
			return nil, fmt.Errorf("%s not unambiguously offered by a supported repository (%s: %w); "+
				"restore the supported APT source and remove conflicting sources", version, site, err)
		}
		sources[t.origin] = true
	}
	return sources, nil
}

func (m *metadata) verify(ctx context.Context, t target, incus bool) error {
	if t.entry == "" {
		return errors.New("the index is not from an enabled APT source")
	}
	if !t.trusted || t.site == "" {
		return errors.New("the index is not signed")
	}
	options, err := sourceOptions(t.entry)
	if err != nil {
		return fmt.Errorf("cannot check its APT source: %w", err)
	}
	if trusted, ok := options["trusted"]; ok {
		switch strings.ToLower(trusted) {
		case "no", "false", "without", "off", "disable", "0":
		default:
			return fmt.Errorf("%s skips signature checks (trusted=yes)", t.entry)
		}
	}
	var keyring, pkg string
	switch {
	case t.publisher == "Ubuntu" && t.label == "Ubuntu":
		keyring, pkg = "ubuntu-archive-keyring.gpg", "ubuntu-keyring"
	case t.publisher == "Debian" && (t.label == "Debian" || t.label == "Debian-Security"):
		keyring, pkg = "debian-archive-keyring.gpg", "debian-archive-keyring"
	case incus && t.site == "pkgs.zabbly.com" && t.publisher == t.site && t.label == "incus-stable":
		if t.repository != zabblyURL {
			return fmt.Errorf("%s is not %s", t.repository, zabblyURL)
		}
		return m.verifyZabbly(ctx, t, options["signed-by"])
	default:
		return errors.New("not a supported repository")
	}
	path := filepath.Join(m.keyrings, keyring)
	if _, err := os.Stat(path); err != nil {
		return fmt.Errorf("%s is missing; sudo apt install %s: %w", path, pkg, err)
	}
	return m.verifyRelease(ctx, t, path, t.publisher, "")
}

var listOptions = regexp.MustCompile(`^\s*deb(?:-src)?\s+\[([^\]]*)\]`)

func sourceOptions(entry string) (map[string]string, error) {
	i := strings.LastIndexByte(entry, ':')
	if i < 0 {
		return nil, fmt.Errorf("invalid APT source %q", entry)
	}
	path := entry[:i]
	n, err := strconv.Atoi(entry[i+1:])
	if err != nil || n < 1 {
		return nil, fmt.Errorf("invalid APT source number %q", entry)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	lines := strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")
	fields := make(map[string]string)
	if !strings.HasSuffix(path, ".sources") {
		if n > len(lines) || strings.TrimSpace(lines[n-1]) == "" {
			return nil, fmt.Errorf("missing APT source entry %s", entry)
		}
		if match := listOptions.FindStringSubmatch(lines[n-1]); match != nil {
			for _, field := range strings.Fields(match[1]) {
				key, value, _ := strings.Cut(field, "=")
				fields[strings.TrimRight(strings.ToLower(key), "+-")] = strings.Trim(value, "\"")
			}
		}
		return fields, nil
	}
	// APT counts disabled deb822 stanzas, but ignores comment paragraphs.
	var key string
	for _, line := range append(lines, "") {
		value := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "#"):
			continue
		case value == "":
			if len(fields) > 0 {
				n--
				if n == 0 {
					return fields, nil
				}
				clear(fields)
				key = ""
			}
		case (line[0] == ' ' || line[0] == '\t') && key != "":
			if value == "." {
				value = ""
			}
			fields[key] += "\n" + value
		default:
			name, rest, _ := strings.Cut(line, ":")
			key = strings.ToLower(strings.TrimSpace(name))
			fields[key] = strings.TrimSpace(rest)
		}
	}
	return nil, fmt.Errorf("missing APT source entry %s", entry)
}
