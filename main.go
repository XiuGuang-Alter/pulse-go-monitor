package main

import (
	"os"

	"github.com/XiuGuang-Alter/pulse-go-monitor/internal/pulse"
)

func main() {
	os.Exit(pulse.Run(os.Args[1:], os.Stdout, os.Stderr))
}
