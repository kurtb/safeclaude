// Package devlogin constructs guest commands for dev's login environment.
package devlogin

// GuestBin is where guest setup installs the devvm-guest binary.
const GuestBin = "/usr/local/bin/devvm-guest"

// Args returns su arguments. Bash loads the login profiles and hands off
// without interpreting any part of the command as shell source.
func Args(name string, args ...string) []string {
	return append([]string{"-", "dev", "-s", "/bin/bash", "-c", `exec "$@"`, "--", "devvm-login", name}, args...)
}
