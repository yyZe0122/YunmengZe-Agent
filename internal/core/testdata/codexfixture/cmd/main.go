package main

import (
	"fmt"
	"os"

	"github.com/yyZe0122/starscode/v2/internal/core/testdata/codexfixture"
)

func main() {
	exe, err := os.Executable()
	if err == nil {
		err = codexfixture.Run(exe, os.Args[1:])
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(9)
	}
}
