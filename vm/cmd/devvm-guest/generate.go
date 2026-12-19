//go:build ignore

// Generate the standalone sh adapters for callers that cannot use symlinks.
package main

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
)

func main() {
	for name, command := range guestAliases {
		path := filepath.Join("../..", name)
		if err := os.WriteFile(path, []byte(fmt.Sprintf(adapter, guestBin, command)), 0755); err != nil {
			log.Fatal(err)
		}
	}
}
