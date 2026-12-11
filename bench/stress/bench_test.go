package main

import (
	"fmt"
	"testing"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/web"
)

func BenchmarkBuildN(b *testing.B) {
	for _, n := range []int{10, 100, 1000} {
		b.Run(fmt.Sprintf("commands=%d", n), func(b *testing.B) {
			patterns := make([]string, n)
			for i := range patterns {
				patterns[i] = fmt.Sprintf("GET /ping/%d", i)
			}
			for b.Loop() {
				b.StopTimer()
				app := core.New(channel.Key{}, core.App{}, web.New(web.Config{}))
				for _, pattern := range patterns {
					app.HTTP(pattern).Command(ping)
				}
				b.StartTimer()
				if err := app.Build(); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
