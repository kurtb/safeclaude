package operator

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"unicode/utf8"
)

func (c commands) checkVSCode() {
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" {
		base = filepath.Join(os.Getenv("HOME"), ".config")
	}
	var dirs []string
	for _, app := range []string{"Code", "Code - Insiders", "devvm-vscode"} {
		dir := filepath.Join(base, app, "User")
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			dirs = append(dirs, dir)
		}
	}
	if len(dirs) == 0 {
		fmt.Fprintln(c.stdout, "SKIP  host VS Code Remote-SSH defaults (advisory; no VS Code user data found)")
		return
	}
	report, ok := vscodeReport(dirs)
	if ok {
		fmt.Fprintln(c.stdout, "INFO  host VS Code Remote-SSH defaults (advisory): a host profile sets them; guest settings can override them")
	} else {
		fmt.Fprintln(c.stdout, "WARN  host VS Code Remote-SSH defaults (advisory): no host profile sets them")
	}
	fmt.Fprint(c.stdout, report)
	fmt.Fprintln(c.stdout, `      Applies only to Remote-SSH. Code in the guest can override these defaults; doctor does not read guest settings.
      Host-side protection: connect from a separate VS Code instance with no signed-in accounts,
      decline sign-in prompts while connected and close forwarded ports you did not start.
      Doctor cannot tell which profile a connection uses or which accounts are signed in.
      See QUICKSTART.md, "VS Code settings for devvm hosts".`)
}

// vscodeReport lists profiles needing attention before those that set all four defaults.
func vscodeReport(dirs []string) (string, bool) {
	var report, good strings.Builder
	for _, dir := range dirs {
		app := filepath.Base(filepath.Dir(dir))
		check := func(name, profileDir string) {
			label := fmt.Sprintf("      %s profile '%s'", app, name)
			path := profileDir + "/settings.json"
			settings, err := readSettings(path)
			if err != nil {
				fmt.Fprintf(&report, "%s: cannot parse %s: %v\n", label, path, err)
				return
			}
			var missing []string
			for _, key := range []string{
				"remote.autoForwardPorts",
				"git.terminalAuthentication",
				"github.gitAuthentication",
				"git.useIntegratedAskPass",
			} {
				if settings[key] != false {
					missing = append(missing, fmt.Sprintf("%q: false", key))
				}
			}
			if len(missing) != 0 {
				fmt.Fprintf(&report, "%s needs: %s\n", label, strings.Join(missing, ", "))
			} else {
				fmt.Fprintf(&good, "%s sets all recommended defaults\n", label)
			}
		}
		check("Default", dir)
		names, err := profileNames(dir)
		if err != nil {
			fmt.Fprintf(&report, "      %s: cannot list profiles: %v\n", app, err)
			return report.String(), false
		}
		for _, location := range slices.Sorted(maps.Keys(names)) {
			profileDir := location
			if !filepath.IsAbs(location) {
				profileDir = dir + "/profiles/" + location
			}
			check(names[location], profileDir)
		}
	}
	return report.String() + good.String(), good.Len() > 0
}

// Include profiles present only on disk or only in VS Code's registry.
// A missing or malformed registry leaves the directory names as labels.
func profileNames(dir string) (map[string]string, error) {
	names := make(map[string]string)
	entries, err := os.ReadDir(filepath.Join(dir, "profiles"))
	if err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
		return nil, err
	}
	for _, entry := range entries {
		names[entry.Name()] = entry.Name()
	}

	storage, err := readSettings(filepath.Join(dir, "globalStorage", "storage.json"))
	if err != nil {
		return names, nil
	}
	profiles, _ := storage["userDataProfiles"].([]any)
	for _, p := range profiles {
		entry, _ := p.(map[string]any)
		location, ok := entry["location"].(string)
		if !ok {
			continue
		}
		name, _ := entry["name"].(string)
		if name == "" {
			name = location
		}
		names[location] = name
	}
	return names, nil
}

func readSettings(path string) (map[string]any, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !utf8.Valid(data) {
		return nil, errors.New("invalid UTF-8")
	}
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	data = bytes.TrimSpace(stripJSONC(data))
	if len(data) == 0 {
		return nil, nil
	}
	var value any
	if err := json.Unmarshal(data, &value); err != nil {
		return nil, err
	}
	settings, ok := value.(map[string]any)
	if !ok {
		return nil, errors.New("settings is not a JSON object")
	}
	return settings, nil
}

// stripJSONC removes comments and trailing commas in place. Leave validation
// of strings and escapes to encoding/json.
func stripJSONC(data []byte) []byte {
	out := data[:0]
	comma := -1
	for len(data) > 0 {
		switch {
		case bytes.HasPrefix(data, []byte("//")):
			end := bytes.IndexAny(data, "\r\n")
			if end < 0 {
				return out
			}
			data = data[end:]
			continue
		case bytes.HasPrefix(data, []byte("/*")):
			end := bytes.Index(data[2:], []byte("*/"))
			if end < 0 {
				return out
			}
			data = data[end+4:]
			continue
		}
		switch data[0] {
		case '"':
			end := 1
			for end < len(data) && data[end] != '"' {
				if data[end] == '\\' {
					end++
				}
				end++
			}
			end = min(end+1, len(data))
			out = append(out, data[:end]...)
			data = data[end:]
			comma = -1
			continue
		case ',':
			comma = len(out)
		case '}', ']':
			if comma >= 0 {
				out[comma] = ' '
				comma = -1
			}
		case ' ', '\r', '\n', '\t':
			// Whitespace and comments may separate a trailing comma from the close.
		default:
			comma = -1
		}
		out = append(out, data[0])
		data = data[1:]
	}
	return out
}
