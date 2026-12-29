package authe2e_test

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/auth"
	"github.com/go-origo/origo/auth/authtest"
	"github.com/go-origo/origo/cache"
	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/dbtest"
	"github.com/go-origo/origo/database/model"
	origotest "github.com/go-origo/origo/testing"

	"github.com/go-origo/origo/auth/internal/authe2e/app"
	"github.com/go-origo/origo/auth/internal/authe2e/models"
	"github.com/go-origo/origo/auth/internal/authe2e/users"
)

const invalidVerificationToken = "This email verification token is invalid."

type verifyInput struct {
	Token string `json:"token"`
}

type verifyEnv struct {
	*env
	mu      sync.Mutex
	sent    []string // "<name> <token>"
	failing error
}

func startVerify(t *testing.T, s setup) *verifyEnv {
	t.Helper()
	v := &verifyEnv{}
	more := s.routes
	s.routes = func(a *app.App) {
		a.HTTP("POST /email/verification-notification").Command(func(ctx context.Context, in struct {
			User models.User `ext:"auth"`
		}) (core.NoOutput, core.NoErrors) {
			err := auth.SendVerificationLinkWith(ctx, &in.User, func(_ context.Context, u *models.User, token string) error {
				v.mu.Lock()
				defer v.mu.Unlock()
				v.sent = append(v.sent, u.Name+" "+token)
				return v.failing
			})
			return core.NoOutput{}, err
		})
		a.WithAuth().HTTP("POST /email/verify-auth").Command(func(ctx context.Context, in verifyInput) (struct {
			Verified bool `json:"verified"`
		}, core.NoErrors) {
			u, err := auth.VerifyEmail[models.User](ctx, in.Token)
			if err != nil {
				return struct {
					Verified bool `json:"verified"`
				}{}, err
			}
			// auth.User(ctx) reflects the verified state in the same request.
			cur := auth.User[models.User](ctx)
			return struct {
				Verified bool `json:"verified"`
			}{Verified: u.HasVerifiedEmail() && cur != nil && cur.HasVerifiedEmail()}, nil
		})
		a.Public().HTTP("POST /email/verify-public").Command(func(ctx context.Context, in verifyInput) (models.User, core.NoErrors) {
			u, err := auth.VerifyEmail[models.User](ctx, in.Token)
			if err != nil {
				return models.User{}, err
			}
			return *u, nil
		})
		a.Public().HTTP("POST /email/verify-commit").Command(func(ctx context.Context, in verifyInput) (core.NoOutput, core.NoErrors) {
			err := db.Transaction(ctx, func(ctx context.Context) error {
				_, err := auth.VerifyEmail[models.User](ctx, in.Token)
				return err
			})
			return core.NoOutput{}, err
		})
		a.Public().HTTP("POST /email/verify-rollback").Command(func(ctx context.Context, in verifyInput) (core.NoOutput, core.NoErrors) {
			err := db.Transaction(ctx, func(ctx context.Context) error {
				if _, err := auth.VerifyEmail[models.User](ctx, in.Token); err != nil {
					return err
				}
				return errRollback
			})
			if !errors.Is(err, errRollback) {
				t.Errorf("the transaction = %v", err)
			}
			return core.NoOutput{}, nil
		})
		a.RequireVerifiedEmail().HTTP("GET /verified-only").Command(func(_ context.Context, _ core.NoInput) (struct {
			OK bool `json:"ok"`
		}, core.NoErrors) {
			return struct {
				OK bool `json:"ok"`
			}{OK: true}, nil
		})
		if more != nil {
			more(a)
		}
	}
	v.env = start(t, s)
	return v
}

func (v *verifyEnv) sendAs(u models.User) *origotest.Result {
	v.t.Helper()
	return v.HTTP("POST /email/verification-notification", authtest.ActingAs(v.t.Context(), &u))
}

func (v *verifyEnv) tokenFor(u models.User) string {
	v.t.Helper()
	v.sendAs(u).OK()
	v.mu.Lock()
	last := v.sent[len(v.sent)-1]
	v.mu.Unlock()
	name, token, _ := strings.Cut(last, " ")
	if name != u.Name || token == "" {
		v.t.Fatalf("sent %q", last)
	}
	return token
}

func TestEmailVerificationFlowAndMiddleware(t *testing.T) {
	var sentEvents, verifiedEvents atomic.Int64
	v := startVerify(t, setup{
		routes: func(a *app.App) {
			a.ON(auth.Event[auth.EmailVerificationSent[models.User]]()).Command(func(_ context.Context, _ auth.EmailVerificationSent[models.User]) (core.NoOutput, core.NoErrors) {
				sentEvents.Add(1)
				return core.NoOutput{}, nil
			})
			a.ON(auth.Event[auth.EmailVerified[models.User]]()).Command(func(_ context.Context, _ auth.EmailVerified[models.User]) (core.NoOutput, core.NoErrors) {
				verifiedEvents.Add(1)
				return core.NoOutput{}, nil
			})
		},
	})

	// Guest gets 401; unverified logged-in user gets 403 EmailUnverified.
	v.HTTP("GET /verified-only").Status(401).Code("unauthenticated")
	v.HTTP("GET /verified-only", authtest.ActingAs(t.Context(), &v.ana)).Status(403).Code("email_unverified")

	// Login as Ana with a real browser session.
	loginRes := v.HTTP("POST /login", origotest.JSON(users.LoginInput{Email: v.ana.Email, Password: password})).OK()
	cookie, err := http.ParseSetCookie(loginRes.Headers.Get("Set-Cookie"))
	if err != nil {
		t.Fatal(err)
	}
	v.HTTP("GET /verified-only", origotest.Cookie(cookie)).Status(403).Code("email_unverified")

	// Request verification token and verify behind WithAuth.
	token := v.tokenFor(v.ana)
	if sentEvents.Load() != 1 {
		t.Fatalf("sentEvents = %d, want 1", sentEvents.Load())
	}

	// Wrong logged-in user cannot use Ana's token.
	v.HTTP("POST /email/verify-auth", authtest.ActingAs(t.Context(), &v.bob), origotest.JSON(verifyInput{token})).
		Status(422).Code("invalid_input").Field("token", invalidVerificationToken)

	// Ana verifies her email; auth.User(ctx) reflects it in the same request.
	v.HTTP("POST /email/verify-auth", origotest.Cookie(cookie), origotest.JSON(verifyInput{token})).
		OK().JSON("verified", true)
	if verifiedEvents.Load() != 1 {
		t.Fatalf("verifiedEvents = %d, want 1", verifiedEvents.Load())
	}

	// Subsequent requests pass RequireVerifiedEmail.
	v.HTTP("GET /verified-only", origotest.Cookie(cookie)).OK().JSON("ok", true)

	// Reload from database confirms email_verified_at is persisted.
	v.db(func(ctx context.Context) error {
		u, err := model.Find[models.User](ctx, v.ana.ID)
		if err != nil {
			return err
		}
		if !u.HasVerifiedEmail() {
			t.Error("database user still has nil EmailVerifiedAt")
		}
		return nil
	})

	// Second click is idempotent and does not re-dispatch EmailVerified.
	v.HTTP("POST /email/verify-auth", origotest.Cookie(cookie), origotest.JSON(verifyInput{token})).
		OK().JSON("verified", true)
	if verifiedEvents.Load() != 1 {
		t.Fatalf("verifiedEvents after repeat = %d, want 1", verifiedEvents.Load())
	}
}

func TestEmailVerificationPublicCrossDevice(t *testing.T) {
	v := startVerify(t, setup{})
	token := v.tokenFor(v.ana)

	// No session / no ActingAs: works from another device.
	v.HTTP("POST /email/verify-public", origotest.JSON(verifyInput{token})).
		OK().JSON("email", v.ana.Email)

	// Still refuses when another user is logged in via a real browser session cookie.
	loginRes := v.HTTP("POST /login", origotest.JSON(users.LoginInput{Email: v.ana.Email, Password: password})).OK()
	cookie, err := http.ParseSetCookie(loginRes.Headers.Get("Set-Cookie"))
	if err != nil {
		t.Fatal(err)
	}
	tokenBob := v.tokenFor(v.bob)
	v.HTTP("POST /email/verify-public", origotest.Cookie(cookie), origotest.JSON(verifyInput{tokenBob})).
		Status(422).Field("token", invalidVerificationToken)
	// Also refuses with ActingAs.
	v.HTTP("POST /email/verify-public", authtest.ActingAs(t.Context(), &v.ana), origotest.JSON(verifyInput{tokenBob})).
		Status(422).Field("token", invalidVerificationToken)

	// Already-verified user calling VerifyEmail with an unverified snapshot in auth.User still refreshes the guard.
	v.HTTP("POST /email/verify-auth", authtest.ActingAs(t.Context(), &v.ana), origotest.JSON(verifyInput{token})).
		OK().JSON("verified", true)
}

func TestEmailVerificationExpires(t *testing.T) {
	clock, opts := frozen()
	v := startVerify(t, setup{options: opts})
	v.failing = errors.New("mailer down")
	v.sendAs(v.ana).Status(500)
	v.failing = nil
	token := v.tokenFor(v.ana)

	// Token expires at exactly TTL (1h).
	clock.Travel(time.Hour)
	v.HTTP("POST /email/verify-public", origotest.JSON(verifyInput{token})).
		Status(422).Field("token", invalidVerificationToken)

	// A fresh token works until just before its TTL.
	token = v.tokenFor(v.ana)
	clock.Travel(time.Hour - time.Second)
	v.HTTP("POST /email/verify-public", origotest.JSON(verifyInput{token})).OK()
}

func TestEmailVerificationInvalidatedByEmailChangeAndDomainSeparation(t *testing.T) {
	v := startVerify(t, setup{})
	token := v.tokenFor(v.ana)

	// Remember cookie encrypted with the same HASH_KEY cannot be used as a verification token.
	loginRes := v.HTTP("POST /login", origotest.JSON(users.LoginInput{Email: v.ana.Email, Password: password, Remember: true})).OK()
	for _, c := range loginRes.Headers.Values("Set-Cookie") {
		cookie, err := http.ParseSetCookie(c)
		if err == nil && cookie.Name == "remember_web" {
			v.HTTP("POST /email/verify-public", origotest.JSON(verifyInput{cookie.Value})).
				Status(422).Field("token", invalidVerificationToken)
		}
	}

	// Changing Ana's email to an accented variant invalidates the token minted for the ASCII email.
	v.db(func(ctx context.Context) error {
		return model.Update(ctx, &v.ana, db.Values{"email": "aná@example.com"})
	})
	v.HTTP("POST /email/verify-public", origotest.JSON(verifyInput{token})).
		Status(422).Field("token", invalidVerificationToken)

	// Changing to an entirely different email also invalidates it.
	v.db(func(ctx context.Context) error {
		return model.Update(ctx, &v.ana, db.Values{"email": "ana-new@example.com"})
	})
	v.HTTP("POST /email/verify-public", origotest.JSON(verifyInput{token})).
		Status(422).Field("token", invalidVerificationToken)
}

func (v *verifyEnv) setEmail(email string) {
	v.t.Helper()
	v.db(func(ctx context.Context) error { return model.Update(ctx, &v.ana, db.Values{"email": email}) })
}

// A user who corrects a wrong address gets a link for the new one at once.
func TestEmailVerificationAfterCorrectingTheAddress(t *testing.T) {
	v := startVerify(t, setup{})
	old := v.tokenFor(v.ana)
	v.setEmail("ana.right@example.com")
	token := v.tokenFor(v.ana)
	v.HTTP("POST /email/verify-public", origotest.JSON(verifyInput{old})).Status(422).Field("token", invalidVerificationToken)
	v.HTTP("POST /email/verify-public", origotest.JSON(verifyInput{token})).OK()
}

// A token proves only the mailbox it was sent to. strings.ToLower makes
// mike@github.com of each of these.
func TestEmailVerificationBindsTheExactAddress(t *testing.T) {
	for _, sent := range []string{"mike@g\u0130thub.com", "mi\u212Ae@github.com", "Mike@github.com"} {
		v := startVerify(t, setup{})
		v.setEmail(sent)
		token := v.tokenFor(v.ana)
		v.setEmail("mike@github.com")
		v.HTTP("POST /email/verify-public", origotest.JSON(verifyInput{token})).Status(422).Field("token", invalidVerificationToken)
		if v.reload(v.ana).HasVerifiedEmail() {
			t.Errorf("a token sent to %q verified mike@github.com", sent)
		}
	}
}

// The limit that the documentation of SendVerificationLinkWith puts on the command.
func TestEmailVerificationWithARouteLimit(t *testing.T) {
	type caller struct {
		User models.User `ext:"auth"`
	}
	v := startVerify(t, setup{routes: func(a *app.App) {
		a.With(cache.Throttle("resend-verification",
			func(_ context.Context, in caller) string { return in.User.AuthIdentifier() },
			cache.Limit{Max: 2, Per: time.Minute})).
			HTTP("POST /email/resend").Command(func(ctx context.Context, in caller) (core.NoOutput, core.NoErrors) {
			err := auth.SendVerificationLinkWith(ctx, &in.User, func(context.Context, *models.User, string) error { return nil })
			return core.NoOutput{}, err
		})
	}})
	resend := func(u models.User) *origotest.Result {
		return v.HTTP("POST /email/resend", authtest.ActingAs(t.Context(), &u))
	}
	resend(v.ana).OK()
	resend(v.ana).OK()
	if res := resend(v.ana).Status(429); res.Headers.Get("Retry-After") == "" {
		t.Error("no Retry-After")
	}
	resend(v.bob).OK()
}

func TestEmailVerificationTransactionAndConcurrency(t *testing.T) {
	var verifiedEvents atomic.Int64
	v := startVerify(t, setup{
		routes: func(a *app.App) {
			a.ON(auth.Event[auth.EmailVerified[models.User]]()).Command(func(_ context.Context, _ auth.EmailVerified[models.User]) (core.NoOutput, core.NoErrors) {
				verifiedEvents.Add(1)
				return core.NoOutput{}, nil
			})
		},
	})
	token := v.tokenFor(v.ana)

	// Rolled-back transaction neither persists verification nor dispatches EmailVerified.
	v.HTTP("POST /email/verify-rollback", origotest.JSON(verifyInput{token})).OK()
	if verifiedEvents.Load() != 0 {
		t.Fatalf("verifiedEvents after rollback = %d, want 0", verifiedEvents.Load())
	}
	v.db(func(ctx context.Context) error {
		u, err := model.Find[models.User](ctx, v.ana.ID)
		if err != nil {
			return err
		}
		if u.HasVerifiedEmail() {
			t.Error("rolled-back verification persisted")
		}
		return nil
	})

	// Committed transaction persists and dispatches once.
	v.HTTP("POST /email/verify-commit", origotest.JSON(verifyInput{token})).OK()
	if verifiedEvents.Load() != 1 {
		t.Fatalf("verifiedEvents after commit = %d, want 1", verifiedEvents.Load())
	}

	// Concurrent clicks on Bob's token dispatch EmailVerified exactly once.
	bobToken := v.tokenFor(v.bob)
	var wg sync.WaitGroup
	for range 6 {
		wg.Go(func() {
			v.HTTP("POST /email/verify-public", origotest.JSON(verifyInput{bobToken})).OK()
		})
	}
	wg.Wait()
	if verifiedEvents.Load() != 2 {
		t.Fatalf("verifiedEvents after concurrent verify = %d, want 2", verifiedEvents.Load())
	}
}

func TestEmailVerificationKeyRotation(t *testing.T) {
	oldKey := base64.StdEncoding.EncodeToString([]byte("old-key-0123456789abcdef01234567"))
	newKey := base64.StdEncoding.EncodeToString([]byte("new-key-fedcba9876543210fedcba98"))

	// Mint a token with oldKey.
	o1 := options(setup{})
	o1.Env = origo.NewEnv(map[string]string{
		"DATABASE_URL": target.database, "HASH_DRIVER": "bcrypt", "HASH_BCRYPT_COST": "4",
		"HASH_KEY": oldKey, "SESSION_DRIVER": target.sessions, "SESSION_URL": target.sessionURL,
	})
	var token string
	o1.Register = func(a *app.App) {
		a.Public().HTTP("POST /mint").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
			u := models.User{ID: 1, Name: "Ana", Email: "ana@example.com"}
			err := auth.SendVerificationLinkWith(ctx, &u, func(_ context.Context, _ *models.User, raw string) error {
				token = raw
				return nil
			})
			return core.NoOutput{}, err
		})
	}
	o1, _ = dbtest.Isolate(t, o1)
	c1 := origotest.New(t, o1)
	c1.HTTP("POST /mint").OK()

	// Verify that token on an app rotated to newKey with oldKey in HASH_PREVIOUS_KEYS.
	o2 := options(setup{})
	o2.Env = origo.NewEnv(map[string]string{
		"DATABASE_URL": target.database, "HASH_DRIVER": "bcrypt", "HASH_BCRYPT_COST": "4",
		"HASH_KEY": newKey, "HASH_PREVIOUS_KEYS": oldKey,
		"SESSION_DRIVER": target.sessions, "SESSION_URL": target.sessionURL,
	})
	o2.Register = func(a *app.App) {
		a.Public().HTTP("POST /verify").Command(func(ctx context.Context, in verifyInput) (models.User, core.NoErrors) {
			u, err := auth.VerifyEmail[models.User](ctx, in.Token)
			if err != nil {
				return models.User{}, err
			}
			return *u, nil
		})
	}
	o2, d2 := dbtest.Isolate(t, o2)
	c2 := origotest.New(t, o2)
	c2.CLI("migrate", "--yes").OK()
	if err := d2.Setup(func(ctx context.Context) error {
		return model.Create(ctx, &models.User{Name: "Ana", Email: "ana@example.com", Password: "x"})
	}); err != nil {
		t.Fatal(err)
	}
	c2.HTTP("POST /verify", origotest.JSON(verifyInput{token})).OK().JSON("email", "ana@example.com")
}
