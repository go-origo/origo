package todos

import (
	"errors"
	"testing"
	"time"

	"example.com/auth"
	"example.com/lang"
	"example.com/zone"
	"github.com/gowuwu/gowuwu"
)

func TestCreate(t *testing.T) {
	ctx := auth.WithUser(t.Context(), auth.User{Name: "ada"})
	ctx = lang.With(ctx, "it")
	ctx = zone.Current.With(ctx, time.UTC)

	todo, err := gowuwu.Test(ctx, new(Todos).Create, NewTodo{Title: "Milk"})
	if err != nil || todo != (Todo{"Milk", "it", "UTC", "ada"}) {
		t.Error(todo, err)
	}
}

func TestNotGiven(t *testing.T) {
	_, err := gowuwu.Test(t.Context(), new(Todos).Create, NewTodo{Title: "Milk"})
	t.Log("user:", err)
	if !errors.Is(err, auth.ErrSignIn) {
		t.Error(err)
	}
}
