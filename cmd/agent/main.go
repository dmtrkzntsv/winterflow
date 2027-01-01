package main

import (
	"os"

	"winterflow/internal/app/cli"
)

func main() { os.Exit(cli.Main(cli.Agent, os.Args[1:], os.Stdout, os.Stderr)) }
