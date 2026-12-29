package authe2e_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/auth"
	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/model"
	"github.com/go-origo/origo/hash"
	"github.com/go-origo/origo/session"
	sessiondb "github.com/go-origo/origo/session/database"
	origotest "github.com/go-origo/origo/testing"

	"github.com/go-origo/origo/auth/internal/authe2e/app"
	"github.com/go-origo/origo/auth/internal/authe2e/models"
	"github.com/go-origo/origo/auth/internal/authe2e/users"
)

const (
	invalidToken = "This password reset token is invalid."
	newPassword  = "battery staple"
)

type forgotInput struct {
	Email string `json:"email"`
}

type resetInput struct {
	Email    string `json:"email"`
	Token    string `json:"token"`
	Password string `json:"password"`
}

var errRollback = errors.New("roll back")

// resetEnv is an app whose commands send and use password reset tokens.
type resetEnv struct {
	*env
	mu      sync.Mutex
	sent    []string // "<name> <token>"
	failing error    // of deliver
}

func startReset(t *testing.T, s setup) *resetEnv {
	t.Helper()
	r := &resetEnv{}
	more := s.routes
	reset := func(ctx context.Context, in resetInput) (*models.User, error) {
		return auth.ResetPassword[models.User](ctx, in.Email, in.Token, in.Password)
	}
	s.routes = func(a *app.App) {
		a.Public().HTTP("POST /forgot").Command(func(ctx context.Context, in forgotInput) (core.NoOutput, core.NoErrors) {
			err := auth.SendResetLinkWith(ctx, in.Email, func(_ context.Context, u *models.User, token string) error {
				r.mu.Lock()
				defer r.mu.Unlock()
				r.sent = append(r.sent, u.Name+" "+token)
				return r.failing
			})
			return core.NoOutput{}, err
		})
		a.Public().HTTP("POST /reset").Command(func(ctx context.Context, in resetInput) (core.NoOutput, core.NoErrors) {
			_, err := reset(ctx, in)
			return core.NoOutput{}, err
		})
		a.Public().HTTP("POST /reset-check").Command(func(ctx context.Context, in resetInput) (core.NoOutput, core.NoErrors) {
			return core.NoOutput{}, auth.ValidateResetToken[models.User](ctx, in.Email, in.Token)
		})
		a.Public().HTTP("POST /reset-login").Command(func(ctx context.Context, in resetInput) (core.NoOutput, core.NoErrors) {
			u, err := reset(ctx, in)
			if err == nil {
				err = auth.Login(ctx, u, true)
			}
			return core.NoOutput{}, err
		})
		// The app's own transaction around the reset.
		a.Public().HTTP("POST /reset-commit").Command(func(ctx context.Context, in resetInput) (core.NoOutput, core.NoErrors) {
			err := db.Transaction(ctx, func(ctx context.Context) error {
				_, err := reset(ctx, in)
				return err
			})
			return core.NoOutput{}, err
		})
		a.Public().HTTP("POST /reset-rollback").Command(func(ctx context.Context, in resetInput) (core.NoOutput, core.NoErrors) {
			err := db.Transaction(ctx, func(ctx context.Context) error {
				if _, err := reset(ctx, in); err != nil {
					return err
				}
				return errRollback
			})
			if !errors.Is(err, errRollback) {
				t.Errorf("the transaction = %v", err)
			}
			return core.NoOutput{}, nil
		})
		if more != nil {
			more(a)
		}
	}
	r.env = start(t, s)
	return r
}

func (r *resetEnv) forgot(email string) *origotest.Result {
	r.t.Helper()
	return r.HTTP("POST /forgot", origotest.JSON(forgotInput{email}))
}

// token asks for a token for Ana and returns it.
func (r *resetEnv) token() string {
	r.t.Helper()
	r.forgot("ana@example.com").OK()
	name, token, _ := strings.Cut(r.sent[len(r.sent)-1], " ")
	if name != "Ana" || len(token) != 43 {
		r.t.Fatalf("sent %q", r.sent)
	}
	return token
}

func (r *resetEnv) reset(email, token string) *origotest.Result {
	r.t.Helper()
	return r.HTTP("POST /reset", origotest.JSON(resetInput{email, token, newPassword}))
}

func (r *resetEnv) tokens() (n int64) {
	r.t.Helper()
	r.db(func(ctx context.Context) (err error) {
		n, err = db.Table("password_reset_tokens").Count(ctx)
		return err
	})
	return n
}

func (r *resetEnv) logsIn(password string, status int) {
	r.t.Helper()
	r.HTTP("POST /login", origotest.JSON(users.LoginInput{Email: "ana@example.com", Password: password})).Status(status)
}

func frozen() (*origotest.Clock, []origotest.Option) {
	clock := origotest.FreezeTime(time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))
	return clock, []origotest.Option{origotest.WithClock(clock)}
}

func TestPasswordReset(t *testing.T) {
	r := startReset(t, setup{})
	token := r.token()
	r.db(func(ctx context.Context) error {
		var row struct{ Email, UserID, Token string }
		err := db.Table("password_reset_tokens").Select("email", "user_id", "token").First(ctx, &row)
		if row.Email != "ana@example.com" || row.UserID != "1" || len(row.Token) != 64 || strings.Contains(row.Token, token) {
			t.Errorf("row = %+v", row)
		}
		return err
	})

	// A wrong attempt does not take the token away.
	for _, in := range [][2]string{{"ana@example.com", "wrong"}, {"ana@example.com", ""}, {"", token}, {"bob@example.com", token}, {"nobody@example.com", token}} {
		r.reset(in[0], in[1]).Status(422).Code("invalid_input").Field("email", invalidToken)
	}
	r.logsIn(password, 200)
	r.reset("ana@example.com", token).OK()
	r.reset("ana@example.com", token).Status(422).Field("email", invalidToken)
	r.logsIn(password, 422)
	r.logsIn(newPassword, 200)
	if n := r.tokens(); n != 0 {
		t.Errorf("%d tokens are left", n)
	}
}

func TestPasswordResetExpires(t *testing.T) {
	clock, options := frozen()
	r := startReset(t, setup{options: options})
	token := r.token()
	clock.Travel(time.Hour)
	r.reset("ana@example.com", token).Status(422).Field("email", invalidToken)
	token = r.token()
	clock.Travel(time.Hour - time.Second)
	r.reset("ana@example.com", token).OK()
}

// The check answers as the reset does, and leaves the token.
func TestValidateResetToken(t *testing.T) {
	clock, options := frozen()
	r := startReset(t, setup{options: options})
	check := func(email, token string) *origotest.Result {
		return r.HTTP("POST /reset-check", origotest.JSON(resetInput{Email: email, Token: token}))
	}
	token := r.token()
	check("ana@example.com", token).OK()
	check("ana@example.com", token).OK()
	for _, in := range [][2]string{{"ana@example.com", "wrong"}, {"ana@example.com", ""}, {"", token}, {"bob@example.com", token}, {"nobody@example.com", token}} {
		check(in[0], in[1]).Status(422).Code("invalid_input").Field("email", invalidToken)
	}
	r.reset("ana@example.com", token).OK()
	check("ana@example.com", token).Status(422).Field("email", invalidToken)
	clock.Travel(time.Minute)
	token = r.token()
	clock.Travel(time.Hour)
	check("ana@example.com", token).Status(422).Field("email", invalidToken)
}

func TestNewResetTokenReplacesTheOld(t *testing.T) {
	r := startReset(t, setup{configure: func(_ *origo.Config, c *auth.Config) { c.PasswordReset.DisableThrottle = true }})
	old, token := r.token(), r.token()
	r.reset("ana@example.com", old).Status(422)
	r.reset("ana@example.com", token).OK()

	// Requests for one login at the same time do not fail.
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() { r.forgot("ana@example.com").OK() })
	}
	wg.Wait()
	if n := r.tokens(); n != 1 {
		t.Errorf("%d tokens", n)
	}
}

// The answers are the same with and without an account, headers included.
func TestPasswordResetDoesNotTellAccounts(t *testing.T) {
	clock, options := frozen()
	r := startReset(t, setup{options: options})
	var answers [2]string
	for i, email := range []string{"ana@example.com", "nobody@example.com"} {
		for range 2 { // the second one inside the wait
			res := r.forgot(email)
			answers[i] += fmt.Sprintln(res.StatusCode, string(res.Body), res.Headers)
		}
	}
	if answers[0] != answers[1] {
		t.Errorf("the answers tell accounts apart:\n%s\n%s", answers[0], answers[1])
	}
	if len(r.sent) != 1 || r.tokens() != 1 {
		t.Errorf("sent %q", r.sent)
	}
	clock.Travel(time.Minute)
	r.forgot("ana@example.com").OK()
	if len(r.sent) != 2 || r.tokens() != 1 {
		t.Errorf("after the wait, sent %q", r.sent)
	}
}

// Of several requests for one user at the same time, one sends a link and none fails.
func TestConcurrentPasswordResetRequests(t *testing.T) {
	r := startReset(t, setup{})
	var wg sync.WaitGroup
	for range 6 {
		wg.Go(func() { r.forgot("ana@example.com").OK() })
	}
	wg.Wait()
	if len(r.sent) != 1 || r.tokens() != 1 {
		t.Errorf("sent %q", r.sent)
	}
}

// A reset ends the wait of its user, and a refused one does not.
func TestPasswordResetEndsTheWait(t *testing.T) {
	r := startReset(t, setup{})
	token := r.token()
	r.forgot("bob@example.com").OK()
	r.reset("ana@example.com", "wrong").Status(422)
	r.forgot("ana@example.com").OK()
	if len(r.sent) != 2 {
		t.Fatalf("sent %q", r.sent)
	}
	r.reset("ana@example.com", token).OK()
	r.forgot("bob@example.com").OK()
	r.token()
	if len(r.sent) != 3 {
		t.Errorf("sent %q", r.sent)
	}
}

// An address that differs only in accents is another one: it takes away neither the wait
// nor the token of Ana, with an account of its own or without.
func TestPasswordResetForASimilarAddress(t *testing.T) {
	r := startReset(t, setup{})
	r.forgot("áná@example.com").OK()
	token := r.token()
	r.db(func(ctx context.Context) error {
		return model.Update(ctx, &r.bob, db.Values{"email": "áná@example.com"})
	})
	r.forgot("áná@example.com").OK()
	if len(r.sent) != 2 || !strings.HasPrefix(r.sent[1], "Bob ") || r.tokens() != 2 {
		t.Fatalf("sent %q", r.sent)
	}
	r.reset("áná@example.com", token).Status(422).Field("email", invalidToken)
	r.reset("ana@example.com", token).OK()
}

// An app whose users log in with something else finds them by email here.
func TestPasswordResetWithAnotherUsername(t *testing.T) {
	r := startReset(t, setup{configure: func(_ *origo.Config, c *auth.Config) {
		c.Username, c.Users = "name", auth.ModelUsers[models.User]{Username: "name"}
	}})
	r.forgot("Ana").OK()
	if len(r.sent) != 0 {
		t.Fatalf("sent %q", r.sent)
	}
	token := r.token()
	r.reset("ana@example.com", "wrong").Status(422).Field("email", invalidToken)
	r.reset("ana@example.com", token).OK()
}

func TestPasswordResetNotDelivered(t *testing.T) {
	r := startReset(t, setup{})
	r.failing = errors.New("the mail server is down")
	r.forgot("ana@example.com").Status(500)
	if n := r.tokens(); n != 0 {
		t.Errorf("%d tokens are left", n)
	}
	r.failing = nil
	r.reset("ana@example.com", r.token()).OK()
}

// The token is for the user who had the login, not for whoever has it now.
func TestPasswordResetAfterTheEmailMoved(t *testing.T) {
	r := startReset(t, setup{})
	token := r.token()
	r.db(func(ctx context.Context) error {
		return model.Update(ctx, &r.ana, db.Values{"email": "ana@example.org"})
	})
	r.reset("ana@example.com", token).Status(422)
	r.reset("ana@example.org", token).Status(422)
	r.db(func(ctx context.Context) error {
		return model.Update(ctx, &r.bob, db.Values{"email": "ana@example.com"})
	})
	r.reset("ana@example.com", token).Status(422).Field("email", invalidToken)
	r.logsIn(password, 200) // Bob, with the password he had
}

func TestConcurrentPasswordResets(t *testing.T) {
	r := startReset(t, setup{})
	token := r.token()
	var ok, refused atomic.Int64
	var wg sync.WaitGroup
	for range 6 {
		wg.Go(func() {
			switch res := r.reset("ana@example.com", token); res.StatusCode {
			case http.StatusNoContent:
				ok.Add(1)
			case http.StatusUnprocessableEntity:
				refused.Add(1)
			default:
				t.Errorf("status %d: %s", res.StatusCode, res.Body)
			}
		})
	}
	wg.Wait()
	if ok.Load() != 1 || refused.Load() != 5 {
		t.Errorf("%d resets succeeded, %d were refused", ok.Load(), refused.Load())
	}
}

// lateUsers runs then, once, after a user was found by email.
type lateUsers struct {
	auth.ModelUsers[models.User]
	then func(context.Context) error
}

func (u *lateUsers) FindByEmail(ctx context.Context, email string) (*models.User, error) {
	user, err := u.ModelUsers.FindByEmail(ctx, email)
	if then := u.then; err == nil && then != nil {
		u.then = nil
		err = then(ctx)
	}
	return user, err
}

// A password change that commits while a reset hashes its password is not undone. The
// reset changes nothing, so its token still works.
func TestPasswordChangeDuringAReset(t *testing.T) {
	store := &lateUsers{}
	r := startReset(t, setup{configure: func(_ *origo.Config, c *auth.Config) { c.Users = store }})
	token := r.token()
	store.then = func(ctx context.Context) error {
		h, err := hash.Make(ctx, "changed meanwhile")
		if err != nil {
			return err
		}
		other := r.ana
		return model.Update(ctx, &other, db.Values{"password": h})
	}
	r.reset("ana@example.com", token).Status(422)
	r.logsIn("changed meanwhile", 200)
	r.logsIn(newPassword, 422)
	r.reset("ana@example.com", token).OK()
}

// A user that Users leaves out can't reset the password, and nothing changes.
func TestPasswordResetOfAUserLeftOut(t *testing.T) {
	store := &hidingUsers{}
	r := startReset(t, setup{configure: func(_ *origo.Config, c *auth.Config) { c.Users = store }})
	token := r.token()
	store.hide = true
	r.reset("ana@example.com", token).Status(422)
	store.hide = false
	if n := r.tokens(); n != 1 {
		t.Errorf("%d tokens", n)
	}
	r.logsIn(password, 200)
}

type hidingUsers struct {
	auth.ModelUsers[models.User]
	hide bool
}

func (u *hidingUsers) Find(ctx context.Context, id string) (*models.User, error) {
	if u.hide {
		return nil, nil
	}
	return u.ModelUsers.Find(ctx, id)
}

func cookieSessions(c *origo.Config, _ *auth.Config) {
	s := origo.Section[session.Config](c)
	s.Driver, s.URL, s.Key = "cookie", "", "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8="
}

// A reset ends every session, remember cookie and connection of the user, on every store,
// and a login right after it stays.
func TestPasswordResetEndsSessions(t *testing.T) {
	for name, configure := range map[string]func(*origo.Config, *auth.Config){"target": nil, "cookie": cookieSessions, "database": databaseSessions} {
		for _, route := range []string{"/reset", "/reset-login", "/reset-commit"} {
			t.Run(name+route, func(t *testing.T) {
				r := startReset(t, setup{configure: configure})
				r.db(sessiondb.CreateTable)
				srv := httptest.NewServer(handler(t, r.app))
				defer srv.Close()
				laptop, phone, bob := r.browser().login(true), r.browser().login(true), r.browser()
				bob.post("POST /login", users.LoginInput{Email: "bob@example.com", Password: password}).OK()
				conns, bobs := []wsConn{laptop.dial(srv), phone.dial(srv)}, bob.dial(srv)
				before := r.reload(r.ana).AuthRememberToken()

				token := r.token()
				laptop.post("POST "+route, resetInput{"ana@example.com", token, newPassword}).OK()
				for _, c := range conns {
					c.expectRevoked(t)
				}
				if got := r.reload(r.ana).AuthRememberToken(); got == "" || got == before {
					t.Error("the remember token is the same")
				}
				phone.send("GET /me").Status(401)
				phone.forgetSession().send("GET /me").Status(401)
				want := 401
				if route == "/reset-login" {
					want = 200
				}
				laptop.send("GET /me").Status(want)
				laptop.forgetSession().send("GET /me").Status(want)
				bob.send("GET /me").OK()
				if got := bobs.call(t, "me", `{}`); !strings.Contains(got, `"name":"Bob"`) {
					t.Errorf("Bob's connection read %s", got)
				}
				if name == "database" {
					r.db(func(ctx context.Context) error {
						n, err := db.Table("sessions").Where(db.Eq("user_id", "1")).Count(ctx)
						if (route == "/reset-login") != (n > 0) {
							t.Errorf("%d sessions of Ana are left", n)
						}
						return err
					})
				}
			})
		}
	}
}

// When the app rolls its own transaction back, nothing happened.
func TestPasswordResetRolledBack(t *testing.T) {
	var resets atomic.Int64
	r := startReset(t, setup{configure: databaseSessions, routes: func(a *app.App) {
		a.ON(auth.Event[auth.PasswordReset[models.User]]()).Command(func(context.Context, auth.PasswordReset[models.User]) (core.NoOutput, core.NoErrors) {
			resets.Add(1)
			return core.NoOutput{}, nil
		})
	}})
	r.db(sessiondb.CreateTable)
	srv := httptest.NewServer(handler(t, r.app))
	defer srv.Close()
	b, token := r.browser().login(true), r.token()
	conn := b.dial(srv)
	r.HTTP("POST /reset-rollback", origotest.JSON(resetInput{"ana@example.com", token, newPassword})).OK()
	b.send("GET /me").OK()
	if got := conn.call(t, "me", `{}`); !strings.Contains(got, `"name":"Ana"`) {
		t.Errorf("me = %s", got)
	}
	if n := resets.Load(); n != 0 {
		t.Errorf("%d events", n)
	}
	r.logsIn(password, 200)
	r.reset("ana@example.com", token).OK()
	if n := resets.Load(); n != 1 {
		t.Errorf("%d events", n)
	}
}

// brokenSessions can't delete the sessions of a user.
type brokenSessions struct{ session.Store }

func (brokenSessions) DestroyOthers(context.Context, string, string) error {
	return errors.New("the store is down")
}

// The password is already changed when the sessions can't be deleted: they log nobody in.
func TestPasswordResetWithABrokenSessionStore(t *testing.T) {
	r := startReset(t, setup{configure: func(c *origo.Config, _ *auth.Config) {
		inner, err := sessiondb.Driver.Open("", "")
		if err != nil {
			t.Fatal(err)
		}
		origo.Section[session.Config](c).Store = brokenSessions{inner}
	}})
	r.db(sessiondb.CreateTable)
	b := r.browser().login(true)
	r.reset("ana@example.com", r.token()).OK()
	b.send("GET /me").Status(401)
	r.logsIn(newPassword, 200)
}

func TestPrunePasswordResetTokens(t *testing.T) {
	clock, options := frozen()
	r := startReset(t, setup{options: options})
	r.forgot("bob@example.com").OK()
	clock.Travel(30 * time.Minute)
	token := r.token()
	prune := func(want int64) {
		t.Helper()
		r.db(func(ctx context.Context) error {
			n, err := auth.PrunePasswordResetTokens(ctx)
			if n != want {
				t.Errorf("pruned %d, want %d", n, want)
			}
			return err
		})
	}
	prune(0)
	clock.Travel(30 * time.Minute) // Bob's expires now
	prune(1)
	prune(0)
	r.reset("ana@example.com", token).OK()
}

func TestPasswordResetEvents(t *testing.T) {
	var got []string
	note := func(s string) (core.NoOutput, core.NoErrors) {
		got = append(got, s)
		return core.NoOutput{}, nil
	}
	_, options := frozen()
	r := startReset(t, setup{options: options, routes: func(a *app.App) {
		a.ON(auth.Event[auth.PasswordResetLinkSent[models.User]]()).Command(func(_ context.Context, ev auth.PasswordResetLinkSent[models.User]) (core.NoOutput, core.NoErrors) {
			return note("requested " + ev.User.Name)
		})
		a.ON(auth.Event[auth.PasswordResetThrottled]()).Command(func(_ context.Context, ev auth.PasswordResetThrottled) (core.NoOutput, core.NoErrors) {
			if ev.IP == "" {
				t.Error("no IP")
			}
			return note("throttled " + ev.Login + " " + ev.RetryAfter.String())
		})
		a.ON(auth.Event[auth.PasswordReset[models.User]]()).Command(func(ctx context.Context, ev auth.PasswordReset[models.User]) (core.NoOutput, core.NoErrors) {
			if ok, err := hash.Check(ctx, newPassword, ev.User.Password); !ok || err != nil {
				t.Errorf("the event has the old user: %v", err)
			}
			return note("reset " + ev.User.Name)
		})
	}})
	r.forgot("nobody@example.com").OK()
	token := r.token()
	r.forgot("ana@example.com").OK()
	r.reset("ana@example.com", "wrong").Status(422)
	r.reset("ana@example.com", token).OK()
	if want := []string{"requested Ana", "throttled ana@example.com 1m0s", "reset Ana"}; !slices.Equal(got, want) {
		t.Errorf("events = %q, want %q", got, want)
	}
}
