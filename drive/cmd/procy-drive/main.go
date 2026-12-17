// Command procy-drive maps folders of devices to this computer. On Windows it is procy.exe.
package main

import (
	"os"

	"github.com/pohcee/procy-cli/drive/internal/cli"
)

func main() { os.Exit(cli.Main(os.Args[1:], os.Stdout, os.Stderr)) }
