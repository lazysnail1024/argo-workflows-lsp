package main

import (
	"os"

	"github.com/lazysnail1024/argo-workflows-lsp/internal/cli"
)

func main() {
	os.Exit(cli.Run(os.Args[1:], os.Stdout, os.Stderr))
}
