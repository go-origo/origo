package main

import (
	"flag"
	"log"
	"net/http"

	"errtypes/appa"
	"errtypes/appb"
)

func main() {
	addr := flag.String("addr", ":8080", "listen address")
	variant := flag.String("app", "a", "a (Errors method) or b (gowuwu.Errors registry)")
	limit := flag.Int("limit", 3, "max todos before 429")
	flag.Parse()

	app := appa.New(*limit)
	if *variant == "b" {
		app = appb.New(*limit)
	}
	log.Printf("app %s on %s, spec at /openapi.json", *variant, *addr)
	log.Fatal(http.ListenAndServe(*addr, app.Handler()))
}
