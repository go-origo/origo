package todos

import (
	"net/http"

	"example.com/todoapp/app"
	"github.com/gowuwu/gowuwu"
)

type LoggedOut struct {
	Session http.Cookie `http:"header=Set-Cookie"`
}

func (s *Service) Logout(c *app.Ctx[gowuwu.NoInput]) (LoggedOut, gowuwu.NoErrors) {
	return LoggedOut{Session: http.Cookie{Name: "session", Value: "SECRET", MaxAge: -1}}, nil
}
