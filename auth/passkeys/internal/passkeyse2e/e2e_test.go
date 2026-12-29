package passkeyse2e_test

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/auth"
	"github.com/go-origo/origo/auth/authtest"
	"github.com/go-origo/origo/cache"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/database/dbtest"
	"github.com/go-origo/origo/database/model"
	"github.com/go-origo/origo/database/sqlite"
	"github.com/go-origo/origo/hash"
	"github.com/go-origo/origo/session"
	"github.com/go-origo/origo/session/sessiontest"
	origotest "github.com/go-origo/origo/testing"
	"github.com/go-origo/origo/web"

	"github.com/go-origo/origo/auth/passkeys"
	"github.com/go-origo/origo/auth/passkeys/internal/device"
	"github.com/go-origo/origo/auth/passkeys/internal/passkeyse2e/account"
	"github.com/go-origo/origo/auth/passkeys/internal/passkeyse2e/app"
	"github.com/go-origo/origo/auth/passkeys/internal/passkeyse2e/bootstrap"
	"github.com/go-origo/origo/auth/passkeys/internal/passkeyse2e/models"
	"github.com/go-origo/origo/auth/passkeys/passkeytest"
)

const (
	origin   = "http://localhost:8080"
	password = "correct horse"

	badFormat    = "Invalid credential format."
	expired      = "Passkey verification session expired. Please try again."
	notVerified  = "Unable to verify passkey. Please try again."
	unknown      = "Passkey not recognized. It may have been removed from your account."
	optionsRoute = "GET /passkeys/login/options"
	loginRoute   = "POST /passkeys/login"
)

// target is where the tests keep users and sessions.
var target = struct{ database, sessions, sessionURL string }{sqlite.Memory, session.Memory, ""}

// TestMain runs the tests on SQLite, then on PostgreSQL and with the sessions in Redis if
// there is a server for them.
func TestMain(m *testing.M) {
	code := m.Run()
	lite := target
	if dsn := os.Getenv("ORIGO_TEST_POSTGRES_DSN"); dsn != "" {
		fmt.Println("=== the same on PostgreSQL")
		target.database = dsn
		code = max(code, m.Run())
	}
	if url := os.Getenv("ORIGO_TEST_REDIS_URL"); url != "" {
		fmt.Println("=== the same with sessions in Redis")
		target = lite
		target.sessions, target.sessionURL = "redis", url
		code = max(code, m.Run())
	}
	os.Exit(code)
}

// setup changes the app of a test. The limit of the calls is off unless limited.
type setup struct {
	configure func(*origo.Config)
	routes    func(*app.App)
	limited   bool
}

type env struct {
	*origotest.Client
	t        *testing.T
	d        *dbtest.DB
	ana, bob models.User
}

func start(t *testing.T, s setup) *env {
	t.Helper()
	o := bootstrap.Options()
	o.Env = origo.NewEnv(map[string]string{
		"DATABASE_URL": target.database, "HASH_DRIVER": "bcrypt", "HASH_BCRYPT_COST": "4",
		"HASH_KEY":       base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef")),
		"SESSION_DRIVER": target.sessions, "SESSION_URL": target.sessionURL, "SESSION_PREFIX": rand.Text() + ":",
	})
	configure, register := o.Configure, o.Register
	o.Configure = func(cfg *origo.Config, e *origo.Env) {
		configure(cfg, e)
		if !s.limited {
			c := origo.Section[passkeys.Config](cfg)
			c.Throttle, c.GuestThrottle = cache.Limit{}, cache.Limit{}
		}
		if s.configure != nil {
			s.configure(cfg)
		}
	}
	o.Register = func(a *app.App) {
		register(a)
		if s.routes != nil {
			s.routes(a)
		}
	}
	e := &env{t: t}
	o, e.d = dbtest.Isolate(t, o)
	e.Client = origotest.New(t, o)
	e.CLI("migrate", "--yes").OK()
	e.db(func(ctx context.Context) error {
		h, err := hash.Make(ctx, password)
		if err != nil {
			return err
		}
		e.ana = models.User{Name: "Ana", Email: "ana@example.com", Password: h}
		e.bob = models.User{Name: "Bob", Email: "bob@example.com", Password: h}
		if err := model.Create(ctx, &e.ana); err != nil {
			return err
		}
		return model.Create(ctx, &e.bob)
	})
	return e
}

func (e *env) db(f func(context.Context) error) {
	e.t.Helper()
	if err := e.d.Setup(f); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) acting(u *models.User) origotest.RequestOption {
	return authtest.ActingAs(e.t.Context(), u, authtest.PasswordConfirmed())
}

func get(t *testing.T, b *sessiontest.Browser, target string, opts ...origotest.RequestOption) passkeys.Options {
	t.Helper()
	var options passkeys.Options
	b.HTTP(target, opts...).OK().Decode(&options)
	return options
}

// must returns the answer of a device.
func (e *env) must(credential []byte, err error) passkeys.Credential {
	e.t.Helper()
	if err != nil {
		e.t.Fatal(err)
	}
	return credential
}

// register adds the passkey of d to u.
func (e *env) register(u *models.User, d *device.Device) passkeys.Passkey {
	e.t.Helper()
	b, acting := sessiontest.NewBrowser(e.Client), e.acting(u)
	options := get(e.t, b, "GET /user/passkeys/options", acting)
	var p passkeys.Passkey
	b.HTTP("POST /user/passkeys", acting, body("Phone", e.must(d.Create(options.Options)))).OK().Decode(&p)
	return p
}

// login logs a new browser in with d.
func (e *env) login(d *device.Device) (*sessiontest.Browser, *origotest.Result) {
	e.t.Helper()
	b := sessiontest.NewBrowser(e.Client)
	options := get(e.t, b, optionsRoute)
	return b, b.HTTP(loginRoute, credential(e.must(d.Get(options.Options))))
}

func body(name string, c passkeys.Credential) origotest.RequestOption {
	return origotest.JSON(map[string]any{"name": name, "credential": c})
}

// credential is the body that @laravel/passkeys sends to log in and to confirm.
func credential(c passkeys.Credential) origotest.RequestOption {
	return origotest.JSON(map[string]any{"credential": c, "remember": false})
}

// refused checks a refusal, which names the field as Laravel does.
func refused(t *testing.T, r *origotest.Result, message string) {
	t.Helper()
	r.Status(422).Code("invalid_input").Field("credential", message)
}

func TestPasskeyLogin(t *testing.T) {
	c := start(t, setup{limited: true})
	phone := passkeytest.NewDevice(t, "http://localhost:8080")
	b := sessiontest.NewBrowser(c.Client)
	acting := authtest.ActingAs(t.Context(), &c.ana, authtest.PasswordConfirmed())
	var options passkeys.Options
	b.HTTP("GET /user/passkeys/options", acting).OK().Decode(&options)
	b.HTTP("POST /user/passkeys", acting, origotest.JSON(map[string]any{"name": "Phone", "credential": phone.Create(options)})).OK().JSON("name", "Phone")

	guest := sessiontest.NewBrowser(c.Client)
	guest.HTTP("GET /passkeys/login/options").OK().Decode(&options)
	guest.HTTP("POST /passkeys/login", origotest.JSON(account.PasskeyLoginInput{Credential: phone.Get(options)})).OK()
	guest.HTTP("GET /me").OK().JSON("name", "Ana")

	// A login is not a confirmation.
	guest.HTTP("GET /user/passkeys/options").Status(423)
	guest.HTTP("GET /passkeys/confirm/options").OK().Decode(&options)
	guest.HTTP("POST /passkeys/confirm", credential(phone.Get(options))).OK().JSON("status", "passkey-confirmed")
	guest.HTTP("GET /user/passkeys/options").OK()

	var list []passkeys.Passkey
	guest.HTTP("GET /user/passkeys").OK().Decode(&list)
	if len(list) != 1 || list[0].Name != "Phone" || list[0].LastUsedAt == nil || list[0].CreatedAt.IsZero() {
		t.Fatalf("passkeys = %+v", list)
	}
	guest.HTTP(fmt.Sprintf("DELETE /user/passkeys/%d", list[0].ID)).OK()
	guest.HTTP("GET /user/passkeys").OK().Decode(&list)
	if len(list) != 0 {
		t.Errorf("passkeys = %+v", list)
	}
}

func TestOptions(t *testing.T) {
	e := start(t, setup{})
	d := &device.Device{Origin: origin}
	b := sessiontest.NewBrowser(e.Client)
	r := b.HTTP("GET /user/passkeys/options", e.acting(&e.ana)).OK()
	for path, want := range map[string]any{
		"options.rp.id": "localhost", "options.user.name": "ana@example.com", "options.user.displayName": "Ana",
		"options.timeout": 60000, "options.attestation": "none",
		"options.pubKeyCredParams.0.alg": -7, "options.pubKeyCredParams.1.alg": -257,
		"options.authenticatorSelection.residentKey": "required", "options.authenticatorSelection.requireResidentKey": true,
		"options.authenticatorSelection.userVerification": "required",
	} {
		r.JSON(path, want)
	}
	e.register(&e.ana, d)

	// The device refuses a second passkey for the same user, but not for another.
	options := get(t, b, "GET /user/passkeys/options", e.acting(&e.ana))
	if _, err := d.Create(options.Options); err != device.ErrExcluded {
		t.Errorf("err = %v", err)
	}
	e.register(&e.bob, d)

	// A login names no passkey, so that nobody learns who has one; a confirmation does.
	b.HTTP(optionsRoute).OK().JSON("options.rpId", "localhost").JSON("options.userVerification", "required")
	if o := get(t, b, optionsRoute); has(o, "allowCredentials") {
		t.Errorf("options = %s", o.Options)
	}
	if o := get(t, b, "GET /passkeys/confirm/options", e.acting(&e.ana)); !has(o, "allowCredentials") {
		t.Errorf("options = %s", o.Options)
	}
}

func TestVerifyRefuses(t *testing.T) {
	e := start(t, setup{})
	for name, tt := range map[string]struct {
		change  func(*device.Device)
		message string
	}{
		"another origin":         {func(d *device.Device) { d.Origin = "http://localhost:9999" }, notVerified},
		"a user it can't tell":   {func(d *device.Device) { d.Unverified = true }, notVerified},
		"no user handle":         {func(d *device.Device) { d.NoUserHandle = true }, ""},
		"a page inside a page":   {func(d *device.Device) { d.TopOrigin = "https://evil.example" }, notVerified},
		"inside an unnamed page": {func(d *device.Device) { d.TopOrigin = device.Unnamed }, notVerified},
	} {
		t.Run(name, func(t *testing.T) {
			d := &device.Device{Origin: origin}
			e.register(&e.ana, d)
			tt.change(d)
			b, r := e.login(d)
			if tt.message == "" {
				r.OK()
				return
			}
			refused(t, r, tt.message)
			b.HTTP("GET /me").Status(401)
		})
	}
	t.Run("another relying party", func(t *testing.T) {
		d := &device.Device{Origin: origin}
		e.register(&e.ana, d)
		other := start(t, setup{configure: func(cfg *origo.Config) {
			c := origo.Section[passkeys.Config](cfg)
			c.RelyingPartyID, c.AllowedOrigins = "example.com", []string{origin}
		}})
		other.register(&other.ana, d)
		b := sessiontest.NewBrowser(e.Client)
		challenge := get(t, b, optionsRoute)
		// The device signs the challenge of e for the relying party of other.
		o := set(t, challenge, "rpId", "example.com")
		refused(t, b.HTTP(loginRoute, credential(e.must(d.Get(o.Options)))), unknown)
	})
	t.Run("not a credential", func(t *testing.T) {
		b := sessiontest.NewBrowser(e.Client)
		get(t, b, optionsRoute)
		for _, c := range []string{`{}`, `"x"`, `[]`, `7`, `{"id":"AA","rawId":"AA","type":"public-key","response":{}}`} {
			refused(t, b.HTTP(loginRoute, credential(passkeys.Credential(c))), badFormat)
		}
		b.HTTP(loginRoute, origotest.JSON(map[string]any{})).Status(400)
	})
}

func TestEmbedding(t *testing.T) {
	e := start(t, setup{configure: func(cfg *origo.Config) {
		origo.Section[passkeys.Config](cfg).AllowedTopOrigins = []string{"https://partner.example"}
	}})
	d := &device.Device{Origin: origin, TopOrigin: "https://partner.example"}
	e.register(&e.ana, d)
	_, r := e.login(d)
	r.OK()
	for _, top := range []string{"https://evil.example", "https://sub.partner.example", "http://partner.example", origin, device.Unnamed} {
		d.TopOrigin = top
		_, r := e.login(d)
		refused(t, r, notVerified)
	}
	d.TopOrigin = ""
	_, r = e.login(d)
	r.OK()
}

// TestSelfAttestation uses a device whose answer the browser leaves as it is, although the
// options ask for no attestation.
func TestSelfAttestation(t *testing.T) {
	e := start(t, setup{})
	const route, optionsRoute = "POST /user/passkeys", "GET /user/passkeys/options"
	d := &device.Device{Origin: origin, SelfAttested: true}
	e.register(&e.ana, d)
	_, r := e.login(d)
	r.OK()

	b, bob := sessiontest.NewBrowser(e.Client), e.acting(&e.bob)
	created := e.must(d.Create(get(t, b, optionsRoute, bob).Options))
	o := get(t, b, optionsRoute, bob)
	// The signature covers the challenge.
	refused(t, b.HTTP(route, bob, body("Key", rechallenge(t, created, o))), "Unable to register passkey. Please try again.")
	d.Certified = true
	refused(t, b.HTTP(route, bob, body("Key", e.must(d.Create(get(t, b, optionsRoute, bob).Options)))), badFormat)
}

func TestChallenge(t *testing.T) {
	e := start(t, setup{})
	d := &device.Device{Origin: origin}
	e.register(&e.ana, d)
	b, other := sessiontest.NewBrowser(e.Client), sessiontest.NewBrowser(e.Client)
	first := credential(e.must(d.Get(get(t, b, optionsRoute).Options)))

	refused(t, other.HTTP(loginRoute, first), expired) // it never asked for options
	get(t, other, optionsRoute)
	refused(t, other.HTTP(loginRoute, first), notVerified) // the challenge of another session
	refused(t, other.HTTP(loginRoute, first), expired)     // a failure uses it up

	b.HTTP(loginRoute, first).OK()
	refused(t, b.HTTP(loginRoute, first), expired) // a second time

	get(t, b, optionsRoute)
	stale := credential(e.must(d.Get(get(t, b, optionsRoute).Options)))
	get(t, b, optionsRoute)
	refused(t, b.HTTP(loginRoute, stale), notVerified) // only the last options count
}

func TestRegisterRefuses(t *testing.T) {
	e := start(t, setup{})
	const (
		route         = "POST /user/passkeys"
		registration  = "Passkey registration session expired. Please try again."
		notRegistered = "Unable to register passkey. Please try again."
	)
	ana := e.acting(&e.ana)
	b := sessiontest.NewBrowser(e.Client)
	for name, d := range map[string]*device.Device{
		"another origin":       {Origin: "https://example.org"},
		"a page inside a page": {Origin: origin, TopOrigin: "https://evil.example"},
		"a user it can't tell": {Origin: origin, Unverified: true},
	} {
		o := get(t, b, "GET /user/passkeys/options", ana)
		r := b.HTTP(route, ana, body(name, e.must(d.Create(o.Options))))
		refused(t, r, notRegistered)
	}
	d := &device.Device{Origin: origin}
	created := e.must(d.Create(get(t, b, "GET /user/passkeys/options", ana).Options))
	refused(t, b.HTTP(route, ana, body("Phone", passkeys.Credential(`{}`))), badFormat)
	refused(t, b.HTTP(route, e.acting(&e.bob), body("Phone", created)), registration) // the browser has another user now
	refused(t, b.HTTP(route, ana, body("Phone", created)), registration)

	// Bob gets the public answer of Ana's device and claims her passkey.
	bob := e.acting(&e.bob)
	created = e.must(d.Create(get(t, b, "GET /user/passkeys/options", ana).Options))
	b.HTTP(route, ana, body("Phone", created)).OK()
	o := get(t, b, "GET /user/passkeys/options", bob)
	refused(t, b.HTTP(route, bob, body("Phone", rechallenge(t, created, o))), "Unable to register this passkey.")

	b.HTTP(route, ana, body("", created)).Status(400).Field("name", "")
}

func TestOwner(t *testing.T) {
	e := start(t, setup{})
	anas, bobs := &device.Device{Origin: origin}, &device.Device{Origin: origin}
	p := e.register(&e.ana, anas)
	e.register(&e.bob, bobs)

	b, r := e.login(bobs)
	r.OK().JSON("name", "Bob")
	// Bob's browser gets a credential of Ana for his challenge.
	o := set(t, get(t, b, "GET /passkeys/confirm/options"), "allowCredentials", nil)
	refused(t, b.HTTP("POST /passkeys/confirm", credential(e.must(anas.Get(o.Options)))), unknown)
	b.HTTP("GET /user/passkeys/options").Status(423)

	bob := e.acting(&e.bob)
	e.HTTP(fmt.Sprintf("DELETE /user/passkeys/%d", p.ID), bob).Status(403)
	e.HTTP("DELETE /user/passkeys/999", bob).Status(404)
	e.HTTP(fmt.Sprintf("DELETE /user/passkeys/%d", p.ID), e.acting(&e.ana)).OK()
	_, r = e.login(anas)
	refused(t, r, unknown)
}

func TestUserHandle(t *testing.T) {
	e := start(t, setup{})
	d := &device.Device{Origin: origin}
	e.register(&e.ana, d)
	b := sessiontest.NewBrowser(e.Client)
	c := e.must(d.Get(get(t, b, optionsRoute).Options))
	refused(t, b.HTTP(loginRoute, credential(edit(t, c, "response", func(response map[string]any) {
		response["userHandle"] = base64.RawURLEncoding.EncodeToString([]byte("someone else"))
	}))), "This passkey can no longer be used. Please remove it from your account and register a new one.")
}

// TestSignCount uses a security key, which counts its signatures.
func TestSignCount(t *testing.T) {
	e := start(t, setup{})
	d := &device.Device{Origin: origin, SignCount: 1}
	e.register(&e.ana, d)
	for range 2 {
		_, r := e.login(d)
		r.OK()
	}
	d.SignCount = 1 // a copy, made before the logins
	_, r := e.login(d)
	refused(t, r, notVerified)
	d.SignCount = 0
	_, r = e.login(d)
	refused(t, r, notVerified)

	// Of two logins at the same time with a passkey and its copy, one fails.
	var browsers [2]*sessiontest.Browser
	var credentials [2]origotest.RequestOption
	for i := range browsers {
		browsers[i] = sessiontest.NewBrowser(e.Client)
		d.SignCount = 10
		credentials[i] = credential(e.must(d.Get(get(t, browsers[i], optionsRoute).Options)))
	}
	var statuses [2]int
	var wg sync.WaitGroup
	for i := range browsers {
		wg.Go(func() { statuses[i] = browsers[i].HTTP(loginRoute, credentials[i]).StatusCode })
	}
	wg.Wait()
	slices.Sort(statuses[:])
	if statuses != [2]int{200, 422} {
		t.Errorf("statuses = %v", statuses)
	}
}

// suspended finds nobody but Ana.
type suspended struct{ auth.ModelUsers[models.User] }

func (s suspended) Find(ctx context.Context, id string) (*models.User, error) {
	user, err := s.ModelUsers.Find(ctx, id)
	if err == nil && user != nil && user.Name != "Ana" {
		return nil, auth.ErrUserNotFound
	}
	return user, err
}

func TestUserNotFound(t *testing.T) {
	e := start(t, setup{configure: func(cfg *origo.Config) { origo.Section[auth.Config](cfg).Users = suspended{} }})
	anas, bobs := &device.Device{Origin: origin}, &device.Device{Origin: origin}
	e.register(&e.ana, anas)
	e.register(&e.bob, bobs)
	_, r := e.login(anas)
	r.OK()
	_, r = e.login(bobs)
	refused(t, r, "Unable to sign in with this account.")
}

func TestThrottle(t *testing.T) {
	e := start(t, setup{limited: true})
	d := &device.Device{Origin: origin}
	e.register(&e.ana, d) // two calls of Ana
	for range 3 {
		_, r := e.login(d)
		r.OK()
	}
	r := e.HTTP(optionsRoute).Status(429).Code("too_many_attempts")
	if s, err := strconv.Atoi(r.Headers.Get("Retry-After")); err != nil || s < 1 || s > 60 {
		t.Errorf("Retry-After = %q", r.Headers.Get("Retry-After"))
	}
	for range 4 {
		e.HTTP("GET /user/passkeys/options", e.acting(&e.ana)).OK()
	}
	e.HTTP("GET /user/passkeys/options", e.acting(&e.ana)).Status(429)
	e.HTTP("GET /user/passkeys/options", e.acting(&e.bob)).OK()
}

func TestGuestThrottle(t *testing.T) {
	e := start(t, setup{limited: true, configure: func(cfg *origo.Config) {
		origo.Section[passkeys.Config](cfg).GuestThrottle = cache.Limit{Max: 8, Per: time.Minute}
	}})
	d := &device.Device{Origin: origin}
	e.register(&e.ana, d) // two calls of Ana
	for range 4 {
		_, r := e.login(d)
		r.OK()
	}
	e.HTTP(optionsRoute).Status(429)
	for range 4 {
		e.HTTP("GET /user/passkeys/options", e.acting(&e.ana)).OK()
	}
	e.HTTP("GET /user/passkeys/options", e.acting(&e.ana)).Status(429)
}

func TestEvents(t *testing.T) {
	var got []string
	record := func(name string, u models.User, p passkeys.Passkey) (core.NoOutput, core.NoErrors) {
		got = append(got, name+" "+u.Name+" "+p.Name)
		return core.NoOutput{}, errors.New("a listener that fails")
	}
	e := start(t, setup{routes: func(a *app.App) {
		a.ON(passkeys.Event[passkeys.Registered[models.User]]()).Command(func(_ context.Context, in passkeys.Registered[models.User]) (core.NoOutput, core.NoErrors) {
			out, err := record("registered", in.User, in.Passkey)
			return out, err
		})
		a.ON(passkeys.Event[passkeys.Verified[models.User]]()).Command(func(_ context.Context, in passkeys.Verified[models.User]) (core.NoOutput, core.NoErrors) {
			out, err := record("verified", in.User, in.Passkey)
			return out, err
		})
		a.ON(passkeys.Event[passkeys.Deleted[models.User]]()).Command(func(_ context.Context, in passkeys.Deleted[models.User]) (core.NoOutput, core.NoErrors) {
			out, err := record("deleted", in.User, in.Passkey)
			return out, err
		})
	}})
	d := &device.Device{Origin: origin}
	p := e.register(&e.ana, d)
	_, r := e.login(d)
	r.OK()
	e.HTTP(fmt.Sprintf("DELETE /user/passkeys/%d", p.ID), e.acting(&e.ana)).OK()
	if want := []string{"registered Ana Phone", "verified Ana Phone", "deleted Ana Phone"}; !slices.Equal(got, want) {
		t.Errorf("events = %q, want %q", got, want)
	}
}

// TestWithoutSession calls LoginOptions where no session can keep the challenge.
func TestWithoutSession(t *testing.T) {
	var a *app.App
	e := start(t, setup{routes: func(b *app.App) {
		a = b
		b.Public().WS("passkeys.options").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
			_, err := passkeys.LoginOptions(ctx)
			if !errors.Is(err, session.ErrNoSession) {
				t.Errorf("WebSocket: err = %v", err)
			}
			return core.NoOutput{}, nil
		})
	}})
	e.db(func(ctx context.Context) error {
		if _, err := passkeys.LoginOptions(ctx); !errors.Is(err, session.ErrNoSession) {
			t.Errorf("err = %v", err)
		}
		return nil
	})

	h, err := web.Handler(a)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	defer srv.Close()
	b := sessiontest.NewBrowser(e.Client)
	get(t, b, optionsRoute)
	for _, cookie := range []string{"", "Cookie: origo_session=" + b.Cookie("origo_session").Value + "\r\n"} {
		conn, err := net.Dial("tcp", srv.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.Close() }()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		fmt.Fprintf(conn, "GET /ws HTTP/1.1\r\nHost: localhost\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: MDEyMzQ1Njc4OWFiY2RlZg==\r\n%s\r\n", cookie)
		r := bufio.NewReader(conn)
		res, err := http.ReadResponse(r, nil)
		if err != nil || res.StatusCode != http.StatusSwitchingProtocols {
			t.Fatalf("handshake: %v %v", res, err)
		}
		call := `{"id":1,"method":"passkeys.options","input":{}}`
		if _, err := conn.Write(append([]byte{0x81, 0x80 | byte(len(call)), 0, 0, 0, 0}, call...)); err != nil {
			t.Fatal(err)
		}
		if _, err := r.ReadByte(); err != nil { // the answer: the command ran
			t.Fatal(err)
		}
	}
}

func has(o passkeys.Options, member string) bool {
	var m map[string]any
	return json.Unmarshal(o.Options, &m) == nil && m[member] != nil
}

func set(t *testing.T, o passkeys.Options, member string, value any) passkeys.Options {
	t.Helper()
	return passkeys.Options{Options: edit(t, o.Options, "", func(m map[string]any) { m[member] = value })}
}

// edit changes the object at member of raw, or raw itself for "".
func edit(t *testing.T, raw []byte, member string, change func(map[string]any)) []byte {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	at := m
	if member != "" {
		at = m[member].(map[string]any)
	}
	change(at)
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// rechallenge puts the challenge of o in a new credential: without an attestation nothing
// signs it.
func rechallenge(t *testing.T, c passkeys.Credential, o passkeys.Options) passkeys.Credential {
	t.Helper()
	var options struct{ Challenge string }
	if err := json.Unmarshal(o.Options, &options); err != nil {
		t.Fatal(err)
	}
	return edit(t, c, "response", func(response map[string]any) {
		client, err := base64.RawURLEncoding.DecodeString(response["clientDataJSON"].(string))
		if err != nil {
			t.Fatal(err)
		}
		client = edit(t, client, "", func(m map[string]any) { m["challenge"] = options.Challenge })
		response["clientDataJSON"] = base64.RawURLEncoding.EncodeToString(client)
	})
}
