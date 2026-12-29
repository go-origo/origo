package httpclienttest_test

import (
	"context"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/httpclient"
	"github.com/go-origo/origo/httpclient/httpclienttest"
	origotest "github.com/go-origo/origo/testing"
	"github.com/go-origo/origo/web"
)

type Repo struct {
	Stars int `json:"stars"`
}

type ShowInput struct {
	Owner string `json:"owner"`
	Name  string `json:"name"`
}

func Show(ctx context.Context, in ShowInput) (Repo, core.NoErrors) {
	repo, err := httpclient.Use("github").
		URLParameters(map[string]string{"owner": in.Owner, "name": in.Name}).
		GetJSON[Repo](ctx, "/repos/{owner}/{name}")
	return repo, err
}

func options() origo.Options[core.App] {
	return origo.Options[core.App]{
		Env:    origo.NewEnv(map[string]string{"GITHUB_TOKEN": "t0ken"}),
		Config: origo.Config{Channels: []core.Channel{web.New(web.Config{})}},
		Configure: func(cfg *origo.Config, env *origo.Env) {
			origo.Section[httpclient.Config](cfg).Clients = map[string]*httpclient.Client{
				"github": httpclient.BaseURL("https://api.github.com").
					Token(env.String("GITHUB_TOKEN", "")).Retry(3, 200*time.Millisecond),
			}
		},
		Register: func(a *core.App) { a.HTTP("GET /repos/{owner}/{name}").Command(Show) },
	}
}

func TestShow(t *testing.T) {
	o, web := httpclienttest.Isolate(options())
	web.Respond("GET api.github.com/repos/*", httpclienttest.JSON(200, Repo{Stars: 9}))
	c := origotest.New(t, o)
	c.HTTP("GET /repos/acme/shop").OK().JSON("stars", 9)
	httpclienttest.AssertSentCount(t, web, 1)
	httpclienttest.AssertSent(t, web, func(req *httpclienttest.Request) bool {
		return req.URL == "https://api.github.com/repos/acme/shop" && req.HasHeader("Authorization", "Bearer t0ken")
	})
}

// A failure of the other API never becomes the same status of the app.
func TestShowFailures(t *testing.T) {
	for _, tt := range []struct {
		answer httpclienttest.Answer
		want   int
	}{
		{httpclienttest.Status(404), 500},
		{httpclienttest.Status(401), 500},
		{httpclienttest.JSON(200, "not a repo"), 500},
		{httpclienttest.Status(429), 503},
		{httpclienttest.Status(503), 503},
		{httpclienttest.FailedConnection(), 503},
	} {
		o, web := httpclienttest.Isolate(options())
		web.Respond("*", tt.answer)
		origotest.New(t, o).HTTP("GET /repos/acme/shop").Status(tt.want)
	}
}
