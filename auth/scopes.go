package auth

import (
	"context"
	"slices"

	"github.com/go-origo/origo/auth/internal/testhook"
	"github.com/go-origo/origo/core"
)

// InsufficientScope is returned when a token lacks the scope a command needs.
type InsufficientScope struct {
	core.Forbidden[InsufficientScope] `message:"Invalid scope provided."`
}

// CurrentToken returns a copy of the token of the call, or nil when a session, Config.Guard,
// WithUser or nobody authenticated it. A mobile app logs out by revoking it.
func CurrentToken(ctx context.Context) *PersonalAccessToken {
	g := find(ctx)
	if g == nil {
		return nil
	}
	token := g.access()
	if token == nil {
		return nil
	}
	c := *token
	c.Scopes = slices.Clone(c.Scopes)
	if c.LastUsedAt != nil {
		c.LastUsedAt = new(*c.LastUsedAt)
	}
	if c.ExpiresAt != nil {
		c.ExpiresAt = new(*c.ExpiresAt)
	}
	return &c
}

// TokenCan reports whether the caller has scope. Only a token limits it: a session,
// Config.Guard and WithUser have every scope, and a guest has none.
func TokenCan(ctx context.Context, scope string) bool {
	g := find(ctx)
	return g != nil && g.userID() != "" && grants(ctx, g, scope)
}

// TokenCanFor is TokenCan for a policy, which decides about user: it is false only when
// user is the caller and their token lacks scope. A token never gives its user more, so
// check what the user may do as well:
//
//	return auth.Allow(user.ID == order.UserID && auth.TokenCanFor(ctx, user, "orders:write"))
func TokenCanFor[U Authenticatable](ctx context.Context, user *U, scope string) bool {
	if user == nil {
		return false
	}
	g, ok := find(ctx).(*guard[U])
	return !ok || g.userID() != (*user).AuthIdentifier() || grants(ctx, g, scope)
}

func grants(ctx context.Context, g current, scope string) bool {
	if token := g.access(); token != nil {
		return token.Can(scope)
	}
	acting, ok := ctx.Value(testhook.Scopes{}).(testhook.Limit)
	return !ok || acting.User != g.userID() || hasScope(acting.Scopes, scope)
}

func hasScope(scopes []string, scope string) bool {
	return slices.Contains(scopes, "*") || slices.Contains(scopes, scope)
}

// RequireScopes is WithAuth that also refuses a token without all of scopes, with
// InsufficientScope:
//
//	a.RequireScopes("orders:read").HTTP("GET /orders").Command(orders.List)
//
// A session has every scope. With Config.Tokens the WWW-Authenticate header of the refusal,
// and that of a guest's 401, names the scopes.
func (a *Auth[S, U]) RequireScopes(scopes ...string) *S {
	return a.requireScopes(scopes, func(ctx context.Context, g current) bool {
		return !slices.ContainsFunc(scopes, func(scope string) bool { return !grants(ctx, g, scope) })
	})
}

// RequireAnyScope is RequireScopes for a token that has at least one of scopes.
func (a *Auth[S, U]) RequireAnyScope(scopes ...string) *S {
	return a.requireScopes(scopes, func(ctx context.Context, g current) bool {
		return slices.ContainsFunc(scopes, func(scope string) bool { return grants(ctx, g, scope) })
	})
}

// scopeKey marks a command that needs a scope, for the 401 of a guest, which comes before
// the middleware.
type scopeKey struct{ name string }

func (a *Auth[S, U]) requireScopes(scopes []string, allows func(context.Context, current) bool) *S {
	scopes = slices.Clone(scopes)
	st, err := module.Of(a)
	return a.Chain(func(chain *core.App) {
		for _, scope := range scopes {
			chain.Set(scopeKey{scope}, true)
			if err == nil && !slices.Contains(st.scopes, scope) { // else Setup fails the build
				st.scopes = append(st.scopes, scope)
			}
		}
		chain.With(func(ctx context.Context, _ signedIn[U], next core.Next) core.Err[InsufficientScope] {
			if !allows(ctx, currentOf(ctx)) {
				setChallenge(ctx, "insufficient_scope", scopes)
				return InsufficientScope{}
			}
			err := next(ctx)
			return err
		})
	})
}

// commandScopes returns what the RequireScopes and RequireAnyScope of a command name.
func (st *state) commandScopes(cmd *core.Info) []string {
	var scopes []string
	for _, scope := range st.scopes {
		if _, ok := cmd.Value(scopeKey{scope}); ok {
			scopes = append(scopes, scope)
		}
	}
	return scopes
}

// setChallenge tells a client on HTTP how to authenticate, in an app with tokens.
func setChallenge(ctx context.Context, code string, scopes []string) {
	if st, err := module.From(ctx); err == nil && st.cfg.Tokens {
		core.SetResponseHeader(ctx, "WWW-Authenticate", bearerChallenge(code, scopes))
	}
}

// challengeGuest is setChallenge for a caller that gets Unauthenticated.
func challengeGuest(ctx context.Context) {
	st, err := module.From(ctx)
	if err != nil || !st.cfg.Tokens {
		return
	}
	code := ""
	if g := find(ctx); g != nil && g.tokenRefused() {
		code = "invalid_token"
	}
	setChallenge(ctx, code, st.commandScopes(core.Current(ctx).Command))
}
