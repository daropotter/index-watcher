package main

import (
	"os"

	"github.com/daropotter/index-watcher/internal/cli"
)

func main() { os.Exit(cli.Main(os.Args[1:])) }
