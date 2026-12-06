package main

import (
	"fmt"
	"testing"

	"github.com/origo-go/origo/core"
	"github.com/origo-go/origo/web"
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
				app := core.New(core.App{}, web.New(web.Config{}))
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
