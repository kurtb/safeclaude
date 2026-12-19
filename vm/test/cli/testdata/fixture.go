// Build independently so coverage instrumentation cannot alter CLI stderr.
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"time"
)

const (
	bare     = "devvm-bare-d130acc3"
	instance = "devvm-mixed-case-42-85ae729f"
	bridge   = "dvmp-85ae729f"
)

func main() {
	switch filepath.Base(os.Args[0]) {
	case "incus":
		os.Exit(incus(os.Args[1:]))
	case "curl", "claude":
		if filepath.Base(os.Args[0]) == "claude" && !slices.Equal(os.Args[1:], []string{"update"}) {
			os.Exit(99)
		}
		fmt.Println("ready")
		block()
	case "sudo":
		if slices.Equal(os.Args[1:], []string{"/usr/local/lib/devvm/host-egress.sh"}) ||
			slices.Equal(os.Args[1:], []string{"/usr/local/lib/devvm/devvm-host-network", "apply"}) {
			os.Exit(0)
		}
		os.Exit(99)
	}
	os.Exit(99)
}

// Model an existing running VM with a dev user and no checkout.
func incus(args []string) int {
	f, err := os.OpenFile("trace", os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		panic(err)
	}
	if err := json.NewEncoder(f).Encode(args); err != nil {
		panic(err)
	}
	if err := f.Close(); err != nil {
		panic(err)
	}
	switch args[0] {
	case "stop":
		return 42
	case "list":
		if args[1] == "devvm-" {
			input, err := io.ReadAll(os.Stdin)
			if err != nil || string(input) != "input\n" {
				return 99
			}
			if os.Getenv("FAIL_LIST") == "1" {
				fmt.Fprintln(os.Stderr, "could not reach Incus")
				return 42
			}
			fmt.Println("NAME STATUS\ndevvm-test-abcd1234 RUNNING")
		} else {
			fmt.Printf(`[{"name":%q,"expanded_config":{},"expanded_devices":{"eth0":{"type":"nic","network":%q},"root":{"type":"disk","path":"/","pool":"default"}}}]`, instance, bridge)
		}
	case "network":
		switch args[1] {
		case "get":
			fmt.Println(instance)
		case "show", "set":
		default:
			return 88
		}
	case "config":
		fmt.Println(bridge)
	case "info":
		fmt.Println("Status: Running")
	case "exec":
		if args[1] == bare {
			return bareShell(args[2:])
		}
		switch {
		case args[1] == "-T":
			switch {
			case slices.Equal(args[3:], []string{"--", "sh", "-c", `test -f "$1" && test ! -L "$1"`, "_", "/source"}),
				slices.Equal(args[3:], []string{"--", "test", "-f", "/source", "-a", "!", "-L", "/source"}):
				return 0
			case slices.Equal(args[3:], []string{"--", "cat", "--", "/source"}):
				fmt.Print("partial")
				block()
			}
			return 88
		case slices.Contains(args, "id"):
			fmt.Println(1000)
		case slices.Contains(args, "-d"):
			return 1
		}
	default:
		return 88
	}
	return 0
}

func block() {
	parent := os.Getppid()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline) && os.Getppid() == parent; {
		time.Sleep(50 * time.Millisecond)
	}
}

func bareShell(args []string) int {
	switch {
	case slices.Equal(args, []string{"--", "id", "-u", "dev"}):
		return 1
	case slices.Equal(args, []string{"-T", "--", "find", "-H", "/root/workspace", "-mindepth", "1", "-maxdepth", "1", "!", "-name", ".*", "-xtype", "d", "-printf", `%f\0`}):
		fmt.Print("only repo\x00")
		return 0
	case slices.Equal(args, []string{"--cwd", "/root/workspace/only repo", "--", "bash", "-l"}),
		slices.Equal(args, []string{"--", "bash", "-lc", `d=(/root/workspace/*/); [ ${#d[@]} -eq 1 ] && [ -d "${d[0]}" ] && cd "${d[0]}"; exec bash -l`}):
		fmt.Println(os.Getpid())
		if _, err := io.Copy(os.Stdout, os.Stdin); err != nil {
			return 99
		}
		return 17
	default:
		return 88
	}
}
