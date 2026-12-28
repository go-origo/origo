package authe2e_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/auth"
	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/model"
	"github.com/go-origo/origo/session"
	sessiondb "github.com/go-origo/origo/session/database"
	origotest "github.com/go-origo/origo/testing"
	"github.com/go-origo/origo/web"

	"github.com/go-origo/origo/auth/internal/authe2e/app"
	"github.com/go-origo/origo/auth/internal/authe2e/models"
	"github.com/go-origo/origo/auth/internal/authe2e/users"
)

func handler(t *testing.T, a *app.App) http.Handler {
	t.Helper()
	h, err := web.Handler(a)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

type wsConn struct {
	net.Conn
	br *bufio.Reader
}

func dial(t *testing.T, srv *httptest.Server, header string) wsConn {
	t.Helper()
	nc, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = nc.Close() })
	_ = nc.SetDeadline(time.Now().Add(5 * time.Second))
	key := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef"))
	fmt.Fprintf(nc, "GET /ws HTTP/1.1\r\nHost: localhost\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: %s\r\n%s\r\n\r\n", key, header)
	br := bufio.NewReader(nc)
	res, err := http.ReadResponse(br, nil)
	if err != nil || res.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("handshake: %v %v", res, err)
	}
	return wsConn{nc, br}
}

// dial connects with the session of b and waits until the server registered it.
func (b *browser) dial(srv *httptest.Server) wsConn {
	b.e.t.Helper()
	c := dial(b.e.t, srv, "Cookie: "+sessionCookie+"="+b.jar[sessionCookie].Value)
	c.call(b.e.t, "$methods", `{}`)
	return c
}

// expectRevoked reads until the server closes the connection, with code 1008.
func (c wsConn) expectRevoked(t *testing.T) {
	t.Helper()
	b, err := io.ReadAll(c.br)
	if err != nil || !bytes.HasSuffix(b, []byte("\x03\xf0connection revoked")) {
		t.Fatalf("read %q, %v, want a close with code 1008", b, err)
	}
}

func (c wsConn) call(t *testing.T, method, input string) string {
	t.Helper()
	msg := fmt.Sprintf(`{"id":1,"method":%q,"input":%s}`, method, input)
	if _, err := c.Write(append([]byte{0x81, 0x80 | byte(len(msg)), 0, 0, 0, 0}, msg...)); err != nil {
		t.Fatal(err)
	}
	return c.read(t)
}

func (c wsConn) read(t *testing.T) string {
	t.Helper()
	var head [2]byte
	if _, err := io.ReadFull(c.br, head[:]); err != nil {
		t.Fatal(err)
	}
	n := int(head[1] & 0x7f)
	if n == 126 {
		var ext [2]byte
		if _, err := io.ReadFull(c.br, ext[:]); err != nil {
			t.Fatal(err)
		}
		n = int(binary.BigEndian.Uint16(ext[:]))
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(c.br, b); err != nil {
		t.Fatal(err)
	}
	return string(b)
}

var secret = core.Event[string]("secret.sent")

// subscriptions adds a private event and the command that sends it.
func subscriptions(a *app.App) {
	a.WS("secret.sent").Subscribe(secret, func(context.Context, struct {
		User models.User `ext:"auth"`
	}) (core.NoOutput, core.NoErrors) {
		return core.NoOutput{}, nil
	})
	a.WithAuth().HTTP("POST /secret").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
		err := secret.Dispatch(ctx, "the secret")
		return core.NoOutput{}, err
	})
}

func withBroker(b core.Broker) origotest.Option {
	return origotest.WithConfig(func(c *origo.Config) { c.Broker = b })
}

const subscribe = `{"topic":"secret.sent"}`

// UpdatePassword and LogoutOtherDevices close the connections of every session of the
// user, on every store, so that their subscriptions end too.
func TestUpdatePasswordClosesConnections(t *testing.T) {
	change := func(b *browser) {
		b.post("PUT /password", users.UpdatePasswordInput{CurrentPassword: password, Password: "battery staple"}).OK()
	}
	logoutOthers := func(b *browser) {
		b.post("POST /logout-others", users.LogoutOthersInput{Password: password}).OK()
	}
	for name, tc := range map[string]struct {
		configure func(*origo.Config, *auth.Config)
		end       func(*browser)
	}{
		"UpdatePassword": {nil, change}, "UpdatePassword database": {databaseSessions, change},
		"LogoutOtherDevices": {nil, logoutOthers}, "LogoutOtherDevices database": {databaseSessions, logoutOthers},
	} {
		t.Run(name, func(t *testing.T) {
			e := start(t, setup{configure: tc.configure, routes: subscriptions, options: []origotest.Option{withBroker(core.NewMemoryBroker())}})
			if tc.configure != nil {
				e.db(sessiondb.CreateTable)
			}
			srv := httptest.NewServer(handler(t, e.app))
			defer srv.Close()
			laptop, phone, bob := e.browser().login(true), e.browser().login(false), e.browser()
			bob.post("POST /login", users.LoginInput{Email: "bob@example.com", Password: password}).OK()
			mine, theirs, bobs := laptop.dial(srv), phone.dial(srv), bob.dial(srv)
			for _, c := range []wsConn{mine, theirs, bobs} {
				if got := c.call(t, "$subscribe", subscribe); !strings.Contains(got, `"output"`) {
					t.Fatalf("$subscribe = %s", got)
				}
			}
			tc.end(laptop)
			mine.expectRevoked(t)
			theirs.expectRevoked(t)
			laptop.send("POST /secret").OK()
			if got := bobs.read(t); !strings.Contains(got, "the secret") {
				t.Errorf("Bob read %s", got)
			}

			// The phone reconnects at once with the cookie it has, and is a guest.
			c := phone.dial(srv)
			for method, input := range map[string]string{"me": `{}`, "$subscribe": subscribe} {
				if got := c.call(t, method, input); !strings.Contains(got, `"unauthenticated"`) {
					t.Errorf("%s after the change = %s", method, got)
				}
			}
			if got := laptop.dial(srv).call(t, "me", `{}`); !strings.Contains(got, `"name":"Ana"`) {
				t.Errorf("me of the laptop = %s", got)
			}
		})
	}
}

// slowBroker subscribes only once released.
type slowBroker struct {
	*core.MemoryBroker
	release chan struct{}
}

func (b *slowBroker) Subscribe(ctx context.Context, topic string, deliver func([]byte)) (func(), error) {
	<-b.release
	return b.MemoryBroker.Subscribe(ctx, topic, deliver)
}

// An instance that never hears of a password change, or whose Users turn a user away,
// finds it when it checks its connections: here once its broker is up, and else every
// minute.
func TestMissedPasswordChangeClosesTheConnection(t *testing.T) {
	b, store := &slowBroker{core.NewMemoryBroker(), make(chan struct{})}, &suspendingUsers{}
	e := start(t, setup{configure: func(_ *origo.Config, c *auth.Config) { c.Users = store }, options: []origotest.Option{withBroker(b)}, routes: func(a *app.App) {
		a.Public().HTTP("POST /raw").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
			err := session.SetUser(ctx, "1")
			return core.NoOutput{}, err
		})
	}})
	srv := httptest.NewServer(handler(t, e.app))
	defer srv.Close()
	raw := e.browser() // the app's own session.SetUser is not a login that can end
	raw.send("POST /raw").OK()
	ana, bob, own := e.browser().login(false), e.browser(), raw.dial(srv)
	bob.post("POST /login", users.LoginInput{Email: "bob@example.com", Password: password}).OK()
	checked := func(b *browser) wsConn {
		e.d.Reset()
		conn := b.dial(srv)
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
			if strings.Contains(strings.Join(e.d.Stats().Statements, "\n"), `FROM "users"`) {
				return conn
			}
			if time.Now().After(deadline) {
				t.Fatal("the connection never checked its user")
			}
		}
	}
	changed, suspended := checked(ana), checked(bob)
	e.db(func(ctx context.Context) error { return model.Update(ctx, &e.ana, db.Values{"password": "changed"}) })
	store.suspended.Store(true)
	close(b.release)
	changed.expectRevoked(t)
	suspended.expectRevoked(t)
	if got := own.call(t, "me", `{}`); !strings.Contains(got, `"unauthenticated"`) {
		t.Errorf("me = %s", got)
	}
}
