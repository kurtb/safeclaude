package lifecycle

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/kurtb/safeclaude/internal/inventory"
)

type sizing struct {
	cpus, memory, disk string
}

func (s *sizing) parse(args []string) error {
	options := map[string]*string{"--cpus": &s.cpus, "--memory": &s.memory, "--disk": &s.disk}
	for len(args) > 0 {
		key, value, inline := strings.Cut(args[0], "=")
		args = args[1:]
		target := options[key]
		if target == nil {
			return fmt.Errorf("unknown sizing option %q; use --cpus, --memory or --disk", key)
		}
		if *target != "" {
			return fmt.Errorf("specify %s only once", key)
		}
		if !inline && len(args) > 0 {
			value, args = args[0], args[1:]
		}
		if key == "--cpus" {
			if n, err := strconv.ParseUint(value, 10, 31); err != nil || n == 0 {
				return fmt.Errorf("--cpus requires a positive integer")
			}
		} else if !strings.HasSuffix(value, "B") || inventory.ByteSize(value) <= 0 {
			return fmt.Errorf("%s requires a positive size with units, e.g. 12GiB", key)
		}
		*target = value
	}
	return nil
}
