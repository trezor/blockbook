// Command dockerconfig renders the per-coin Blockbook configs shipped in the container image.
//
// Usage: go run ./build/tools/dockerconfig <output dir>
//
// It must run from the repository root. Configs are always rendered for the prod build
// environment and without any backend connection overrides; the image user supplies those
// at runtime through BB_RPC_URL and related variables.
package main

import (
	"fmt"
	"os"

	build "github.com/trezor/blockbook/build/tools"
)

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintf(os.Stderr, "Usage: %s <output dir>\n", os.Args[0])
		os.Exit(2)
	}
	if err := os.Setenv("BB_BUILD_ENV", "prod"); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	n, err := build.WriteDockerCoinConfigs("configs", "build/templates", os.Args[1])
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Printf("Rendered %d coin configs to %s\n", n, os.Args[1])
}
