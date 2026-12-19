package main

import "path/filepath"

//go:generate go run generate.go aliases.go

const guestBin = "/usr/local/bin/devvm-guest"

// Keep explicit interpreter callers compatible with older guest binaries:
// the generated adapters pass the original subcommand, not the alias name.
var guestAliases = map[string]string{
	"guest-setup.sh":       "setup",
	"guest-tools.sh":       "tools",
	"guest-cloud-tools.sh": "cloud-tools",
	"guest-personal.sh":    "personal",
	"gh-auth-setup":        "gh-auth-setup",
}

func guestArgs(argv []string) []string {
	if command, ok := guestAliases[filepath.Base(argv[0])]; ok {
		return append([]string{command}, argv[1:]...)
	}
	return argv[1:]
}
