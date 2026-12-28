package auth

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/session"
)

// requestGuard is a RequestGuard without its user type, for Config.
type requestGuard interface{ requestGuard() }

// RequestGuard is what Via returns.
type RequestGuard[U Authenticatable] struct {
	guards  []func(app *core.App)
	session bool
}

func (RequestGuard[U]) requestGuard() {}

// Via authenticates each request with user instead of the session. user is the app's
// own function: its input says where the credential comes from, as any input of origo
// does, and it returns ErrUserNotFound, db.ErrNotFound or nil, nil when nobody matches,
// which leaves a guest. So does an input that does not bind or validate, without calling
// user. Any other error fails the call.
//
//	type Token struct {
//		Header string `http:"header=Authorization" ws:"header=Authorization" mcp:"header=Authorization"`
//	}
//
//	func User(ctx context.Context, in Token) (*models.User, error) { ... }
//
//	origo.Section[auth.Config](cfg).Guard = auth.Via(apitokens.User).OrSession()
//
// It runs for the commands that take the user or are behind WithAuth, before their
// middleware. Without a session Attempt, Login, Logout, LogoutCurrentDevice,
// LogoutOtherDevices, UpdatePassword and ConfirmPassword return an error, and nobody passes
// RequirePassword; a personal access token is enough only for UpdatePassword. With
// Config.Tokens it does not run for a request with an Authorization header.
func Via[U Authenticatable, I any](user func(ctx context.Context, in I) (*U, error)) RequestGuard[U] {
	return RequestGuard[U]{}.Or(user)
}

// Or returns a copy that tries user when the guards before it find nobody. A chain has
// at most four guards.
func (m RequestGuard[U]) Or[I any](user func(ctx context.Context, in I) (*U, error)) RequestGuard[U] {
	if user == nil {
		panic("auth: a request guard is nil")
	}
	name := fmt.Sprintf("auth.guard%d", len(m.guards)+1)
	m.guards = append(slices.Clip(m.guards), func(app *core.App) {
		core.LateResolver(channel.Key{}, app, name, func(bind func(context.Context) (I, error)) lookup[U] {
			return func(ctx context.Context) (*U, error) {
				in, err := bind(ctx)
				if e, ok := errors.AsType[*core.Error](err); ok && e.Category == core.CategoryInvalid {
					return nil, nil
				}
				if err != nil {
					return nil, err
				}
				found, err := Found(user(ctx, in))
				return found, err
			}
		})
	})
	return m
}

// OrSession returns a copy that falls back to the session when no guard finds the user.
// When one does, the user of the session plays no part in the call. Public commands see the
// user of the session, without running the guards.
func (m RequestGuard[U]) OrSession() RequestGuard[U] {
	m.session = true
	return m
}

// lookup is one request guard. It binds its input when it runs, which is only when the
// guards before it found nobody.
type lookup[U any] func(ctx context.Context) (*U, error)

const maxGuards = 4

// authorization is where a client sends its token. The CLI has none on purpose.
type authorization struct {
	Header *string `http:"header=Authorization" ws:"header=Authorization" mcp:"header=Authorization" grpc:"header=authorization"`
}

// authorizationHeader returns the Authorization header of the call, or nil without one.
type authorizationHeader func(ctx context.Context) (*string, error)

// requestGuards are all the guards. The missing ones are nil.
type requestGuards[U Authenticatable] struct {
	Header authorizationHeader `ext:"auth.authorization"`
	First  lookup[U]           `ext:"auth.guard1"`
	Second lookup[U]           `ext:"auth.guard2"`
	Third  lookup[U]           `ext:"auth.guard3"`
	Fourth lookup[U]           `ext:"auth.guard4"`
}

func (m RequestGuard[U]) install(app *core.App, tokens bool) error {
	if len(m.guards) > maxGuards {
		return fmt.Errorf("auth.Config.Guard has %d request guards: use at most %d, and look in several places inside one", len(m.guards), maxGuards)
	}
	if tokens {
		core.LateResolver(channel.Key{}, app, "auth.authorization", func(bind func(context.Context) (authorization, error)) authorizationHeader {
			return func(ctx context.Context) (*string, error) {
				in, err := bind(ctx)
				if e, ok := errors.AsType[*core.Error](err); ok && e.Category == core.CategoryInvalid {
					return new("Bearer ,"), nil // several headers are no token, but not nothing
				}
				return in.Header, err
			}
		})
	} else {
		app.Decorate("auth.authorization", authorizationHeader(nil))
	}
	for _, add := range m.guards {
		add(app)
	}
	for i := len(m.guards); i < maxGuards; i++ {
		app.Decorate(fmt.Sprintf("auth.guard%d", i+1), lookup[U](nil))
	}
	return nil
}

// user finds the user of the call once, in the hook of auth.Auth: Calls the command makes
// share the box.
func (r requestGuards[U]) user(ctx context.Context, users Users[U]) (*U, error) {
	b, _ := ctx.Value(boxKey{}).(*box)
	if b == nil {
		return nil, errors.New("auth: a hook that runs before those of auth.Auth takes the user: embed auth.Auth before the extension that adds the hook")
	}
	b.mu.Lock()
	g, _ := b.g.(*guard[U])
	done, load := b.done || g != nil && g.acting, b.load
	b.mu.Unlock()
	if !done {
		guards := []lookup[U]{r.First, r.Second, r.Third, r.Fourth}
		if r.Header != nil {
			header, err := r.Header(ctx)
			if err != nil {
				return nil, err
			}
			if header != nil {
				g = tokenGuard(ctx, users)
				guards, load = nil, func(ctx context.Context) error { return g.authenticate(ctx, *header) }
			}
		}
		for _, find := range guards {
			if find == nil {
				break
			}
			user, err := find(ctx)
			if err != nil {
				return nil, err
			}
			if user != nil {
				g, load = &guard[U]{user: user, noSession: session.ErrNoSession}, nil
				break
			}
		}
		if g == nil {
			g = &guard[U]{noSession: session.ErrNoSession}
		}
		b.mu.Lock()
		b.g, b.done = g, true
		b.mu.Unlock()
		if load != nil {
			if err := load(ctx); err != nil {
				return nil, err
			}
		}
	}
	return g.currentUser(), nil
}
