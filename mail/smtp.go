package mail

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/smtp"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"
)

type smtpTLSMode uint8

const (
	smtpTLSRequired smtpTLSMode = iota
	smtpTLSImplicit
	smtpTLSNone
)

type smtpOptions struct {
	scheme   string
	host     string
	port     string
	username string
	password string
	hasAuth  bool
	tlsMode  smtpTLSMode
	helo     string
}

func parseSMTPURL(rawURL string) (smtpOptions, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		// Never quote rawURL: it may contain credentials.
		return smtpOptions{}, errors.New("invalid SMTP URL: use smtp://user:pass@host:587 or smtps://user:pass@host:465")
	}
	scheme := strings.ToLower(u.Scheme)
	var opt smtpOptions
	opt.scheme = scheme
	switch scheme {
	case "smtp":
		opt.tlsMode = smtpTLSRequired
		opt.port = "587"
	case "smtps":
		opt.tlsMode = smtpTLSImplicit
		opt.port = "465"
	default:
		return smtpOptions{}, errors.New("invalid SMTP URL scheme: use smtp:// or smtps://")
	}
	host := u.Hostname()
	if host == "" {
		return smtpOptions{}, errors.New("SMTP URL must include a host")
	}
	opt.host = host
	if p := u.Port(); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > 65535 {
			return smtpOptions{}, errors.New("SMTP URL has an invalid port")
		}
		opt.port = p
	}
	if u.User != nil {
		opt.username = u.User.Username()
		opt.password, _ = u.User.Password()
		opt.hasAuth = true
	}
	q := u.Query()
	if tlsParam := strings.ToLower(q.Get("tls")); tlsParam != "" {
		switch tlsParam {
		case "required":
			if scheme == "smtps" {
				opt.tlsMode = smtpTLSImplicit
			} else {
				opt.tlsMode = smtpTLSRequired
			}
		case "none":
			if scheme == "smtps" {
				return smtpOptions{}, errors.New("smtps:// cannot use tls=none")
			}
			opt.tlsMode = smtpTLSNone
		default:
			return smtpOptions{}, errors.New("invalid SMTP tls option: use required or none")
		}
	}
	opt.helo = q.Get("helo")
	if hasUnsafeHeaderChars(opt.helo) {
		return smtpOptions{}, errors.New("invalid SMTP helo parameter")
	}
	return opt, nil
}

type smtpTransport struct {
	opt       smtpOptions
	tlsConfig *tls.Config // overridable in tests
}

func openSMTP(rawURL string) (*smtpTransport, error) {
	opt, err := parseSMTPURL(rawURL)
	if err != nil {
		return nil, err
	}
	return &smtpTransport{opt: opt}, nil
}

func (t *smtpTransport) describe() string {
	return fmt.Sprintf("%s (%s)", t.opt.scheme, net.JoinHostPort(t.opt.host, t.opt.port))
}

func (t *smtpTransport) tlsCfg() *tls.Config {
	if t.tlsConfig != nil {
		cfg := t.tlsConfig.Clone()
		if cfg.ServerName == "" {
			cfg.ServerName = t.opt.host
		}
		return cfg
	}
	return &tls.Config{
		ServerName: t.opt.host,
		MinVersion: tls.VersionTLS12,
	}
}

func (t *smtpTransport) Send(ctx context.Context, msg Message) error {
	raw, err := encodeMIME(msg, sendTime(ctx))
	if err != nil {
		return fail(ErrDelivery, SMTP, "encode", "encode MIME message", err)
	}

	addr := net.JoinHostPort(t.opt.host, t.opt.port)
	var dialer net.Dialer
	var conn net.Conn
	if t.opt.tlsMode == smtpTLSImplicit {
		td := tls.Dialer{NetDialer: &dialer, Config: t.tlsCfg()}
		conn, err = td.DialContext(ctx, "tcp", addr)
	} else {
		conn, err = dialer.DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return fail(ErrDelivery, SMTP, "dial", "connect to SMTP server", err)
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}

	// Cancel blocked reads/writes if ctx is canceled mid-session.
	stopCancel := context.AfterFunc(ctx, func() {
		_ = conn.Close()
	})
	defer stopCancel()

	client, err := smtp.NewClient(conn, t.opt.host)
	if err != nil {
		_ = conn.Close()
		return fail(ErrDelivery, SMTP, "connect", "SMTP handshake failed", err)
	}
	defer func() { _ = client.Close() }()

	if t.opt.helo != "" {
		if err := client.Hello(t.opt.helo); err != nil {
			return fail(ErrDelivery, SMTP, "helo", "SMTP HELO/EHLO failed", err)
		}
	}

	if t.opt.tlsMode == smtpTLSRequired {
		ok, _ := client.Extension("STARTTLS")
		if !ok {
			return fail(ErrDelivery, SMTP, "starttls", "SMTP server does not support STARTTLS (use ?tls=none only for local development)", nil)
		}
		if err := client.StartTLS(t.tlsCfg()); err != nil {
			return fail(ErrDelivery, SMTP, "starttls", "SMTP STARTTLS failed", err)
		}
	}

	if t.opt.hasAuth {
		auth := plainAuth{
			username: t.opt.username,
			password: t.opt.password,
			host:     t.opt.host,
			allowRaw: t.opt.tlsMode == smtpTLSNone,
		}
		if err := client.Auth(auth); err != nil {
			// Sanitize: never surface auth credentials.
			var kind error
			if isRefusal(err) {
				kind = ErrUnauthorized
			}
			return fail(ErrDelivery, SMTP, "auth", "SMTP authentication failed", kind)
		}
	}

	if err := client.Mail(msg.From.Email); err != nil {
		return fail(ErrDelivery, SMTP, "mail", "SMTP MAIL FROM failed", refused(err))
	}
	for _, rcpt := range msg.Recipients() {
		if err := client.Rcpt(rcpt.Email); err != nil {
			return fail(ErrDelivery, SMTP, "rcpt", "SMTP RCPT TO failed", refused(err))
		}
	}
	wc, err := client.Data()
	if err != nil {
		return fail(ErrDelivery, SMTP, "data", "SMTP DATA failed", refused(err))
	}
	if _, err := wc.Write(raw); err != nil {
		_ = wc.Close()
		return fail(ErrDelivery, SMTP, "write", "write SMTP message body", err)
	}
	if err := wc.Close(); err != nil {
		return fail(ErrDelivery, SMTP, "data", "finalize SMTP message", refused(err))
	}
	// The server has accepted the message, so a lost QUIT must not make a caller send it again.
	_ = client.Quit()
	return nil
}

// isRefusal reports a 5xx reply, with which a server refuses for good (RFC 5321 4.2.1).
func isRefusal(err error) bool {
	reply, ok := errors.AsType[*textproto.Error](err)
	return ok && reply.Code >= 500 && reply.Code < 600
}

// refused adds ErrRejected to the error of a refused sender, recipient or message.
func refused(err error) error {
	if isRefusal(err) {
		return errors.Join(ErrRejected, err)
	}
	return err
}

// plainAuth implements smtp.Auth like smtp.PlainAuth while honoring explicit
// ?tls=none opt-in for local development servers (e.g. Mailpit on Docker).
type plainAuth struct {
	username string
	password string
	host     string
	allowRaw bool
}

func (a plainAuth) Start(server *smtp.ServerInfo) (string, []byte, error) {
	if !server.TLS && !a.allowRaw && !isLocalhost(server.Name) {
		return "", nil, errors.New("unencrypted connection")
	}
	if server.Name != a.host {
		return "", nil, errors.New("wrong host name")
	}
	resp := []byte("\x00" + a.username + "\x00" + a.password)
	return "PLAIN", resp, nil
}

func (a plainAuth) Next(fromServer []byte, more bool) ([]byte, error) {
	if more {
		return nil, errors.New("unexpected server challenge")
	}
	return nil, nil
}

func isLocalhost(name string) bool {
	return name == "localhost" || name == "127.0.0.1" || name == "::1"
}
