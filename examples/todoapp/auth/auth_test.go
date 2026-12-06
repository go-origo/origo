package auth

import (
	"context"
	"errors"
	"testing"

	"github.com/origo-go/origo/openapi"
)

func TestFindUser(t *testing.T) {
	errDown := errors.New("db down")
	a := &Auth[struct{}]{cfg: Config{FindUser: func(_ context.Context, token string) (User, error) {
		switch token {
		case "ada":
			return User{Name: "ada"}, nil
		case "down":
			return User{}, errDown
		}
		return User{}, InvalidToken{}
	}}}
	ctx := t.Context()

	if u, err := a.findUser(ctx, credentials{}); err != nil || u.SignedIn() {
		t.Fatalf("no token = %v %v, want anonymous", u, err)
	}
	if u, err := a.findUser(ctx, credentials{Token: "ada"}); err != nil || !u.SignedIn() {
		t.Fatalf("ada = %v %v", u, err)
	}
	if _, err := a.findUser(ctx, credentials{Token: "bad"}); !errors.As(err, new(InvalidToken)) {
		t.Fatalf("bad token = %v, want InvalidToken", err)
	}
	if _, err := a.findUser(ctx, credentials{Token: "down"}); !errors.Is(err, errDown) {
		t.Fatalf("lookup failure = %v, want it passed through", err)
	}
	pre := WithUser(ctx, User{Name: "pre", Role: "admin"})
	if u, err := a.findUser(pre, credentials{Token: "bad"}); err != nil || u.user.Name != "pre" {
		t.Fatalf("context user = %v %v, want it to win over the token", u, err)
	}
}

func TestNeedUser(t *testing.T) {
	if _, err := needUser(t.Context(), maybeSignedIn{}); !errors.As(err, new(SignInFirst)) {
		t.Fatalf("anonymous = %v, want SignInFirst", err)
	}
	if u, err := needUser(t.Context(), maybeSignedIn{User: Some(User{Name: "ada"})}); err != nil || u.Name != "ada" {
		t.Fatalf("signed in = %v %v", u, err)
	}
}

func TestDescribe(t *testing.T) {
	doc := &openapi.Document{Paths: map[string]map[string]*openapi.Operation{
		"/todos":  {"get": {}, "post": {}},
		"/public": {"get": {}},
	}}
	describe(doc, map[string]bool{"get /todos": true, "post /todos": false})
	if got := doc.Paths["/todos"]["get"].Security; len(got) != 2 || len(got[1]) != 0 {
		t.Errorf("optional security = %v, want auth or anonymous", got)
	}
	if got := doc.Paths["/todos"]["post"].Security; len(got) != 1 {
		t.Errorf("required security = %v, want auth only", got)
	}
	if got := doc.Paths["/public"]["get"].Security; got != nil {
		t.Errorf("public security = %v, want none", got)
	}
	if _, ok := doc.Components.SecuritySchemes["auth"]; !ok {
		t.Error("the auth security scheme is missing")
	}
}
