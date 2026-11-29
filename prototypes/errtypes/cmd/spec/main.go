package main

import (
	"fmt"
	"os"

	"errtypes/appa"
	"errtypes/appb"
)

func main() {
	app := appa.New(500)
	if len(os.Args) > 1 && os.Args[1] == "b" {
		app = appb.New(500)
	}
	b, err := app.Spec()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Println(string(b))
}
