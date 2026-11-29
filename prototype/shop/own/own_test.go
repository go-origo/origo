package own

import (
	"testing"

	"github.com/gowuwu/gowuwu"
)

func Test(t *testing.T) {
	a := gowuwu.NewApp[App]()
	a.Add(show)
	a.Each(func(c *gowuwu.Command) error { c.Expose("test", ""); return nil })
	if err := a.Build(); err != nil {
		t.Fatal(err)
	}
	err := a.Commands()[0].Run(t.Context(), gowuwu.Request{Channel: "test", Meta: func(string) string { return "pro" }}, func(v any) error {
		if v != "pro" {
			t.Error(v)
		}
		return nil
	})
	if err != nil {
		t.Error(err)
	}
}
