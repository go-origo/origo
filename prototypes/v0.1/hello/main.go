package main

import (
	"context"
	"fmt"
	"log"

	"github.com/gowuwu/gowuwu"
)

type Hello struct {
	Name string `validate:"required"`
}

func hello(c *gowuwu.Ctx[Hello]) (string, error) { return "hello " + c.In.Name, nil }

func main() {
	app := gowuwu.New()
	app.Add(hello)
	if err := app.Build(); err != nil {
		log.Fatal(err)
	}

	fmt.Println(app.Call(context.Background(), hello, Hello{Name: "Ada"}))
	fmt.Println(app.Call(context.Background(), hello, Hello{}))
}
