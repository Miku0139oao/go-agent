// Command agent is the go-agent CLI entrypoint.
package main

import (
	"fmt"
	"os"

	"github.com/Miku0139oao/go-agent/internal/cli"
)

func main() {
	if err := cli.Execute(); err != nil {
		fmt.Fprintln(os.Stderr, "go-agent:", err)
		os.Exit(1)
	}
}
