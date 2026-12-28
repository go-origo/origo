package mail

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/textproto"
	"strings"
	"testing"
	"time"
)

func TestParseSMTPURL(t *testing.T) {
	for _, tc := range []struct {
		url, port, host, user, pass, helo string
		mode                              smtpTLSMode
	}{
		{"smtp://host", "587", "host", "", "", "", smtpTLSRequired}, {"smtps://host", "465", "host", "", "", "", smtpTLSImplicit}, {"smtp://user:secret@host:2525?tls=none&helo=app.example.com", "2525", "host", "user", "secret", "app.example.com", smtpTLSNone}, {"smtp://host?tls=required", "587", "host", "", "", "", smtpTLSRequired},
	} {
		t.Run(tc.url, func(t *testing.T) {
			o, e := parseSMTPURL(tc.url)
			if e != nil || o.port != tc.port || o.host != tc.host || o.username != tc.user || o.password != tc.pass || o.helo != tc.helo || o.tlsMode != tc.mode {
				t.Fatalf("options %+v: %v", o, e)
			}
			tr := smtpTransport{opt: o}
			if got := tr.opt.describe(); got != o.scheme+" ("+net.JoinHostPort(tc.host, tc.port)+")" {
				t.Fatal(got)
			}
		})
	}
	for _, u := range []string{"ftp://user:secret@host", "smtp://user:secret@", "smtp://user:secret@host:99999", "smtps://user:secret@host?tls=none", "smtp://user:secret@host?tls=bad", "smtp://user:secret@host?helo=x%0d%0aevil"} {
		_, err := parseSMTPURL(u)
		if err == nil || strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "user") {
			t.Errorf("%q: %v", u, err)
		}
	}
}

type smtpResult struct {
	commands []string
	data     string
	err      error
}

func smtpServer(t *testing.T, mode string) (string, *tls.Config, <-chan smtpResult) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	certDER, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, BasicConstraintsValid: true}, &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	// Trust the leaf directly as a root.
	cert, err := x509.ParseCertificate(certDER)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	serverTLS := &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{certDER}, PrivateKey: key}}, MinVersion: tls.VersionTLS12}
	clientTLS := &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	done := make(chan smtpResult, 1)
	go func() {
		res := smtpResult{}
		defer func() { done <- res }()
		c, e := ln.Accept()
		if e != nil {
			res.err = e
			return
		}
		defer func() { _ = c.Close() }()
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		if mode == "implicit" {
			c = tls.Server(c, serverTLS)
		}
		if mode == "stall" {
			_, _ = io.Copy(io.Discard, c)
			return
		}
		rw := textproto.NewConn(c)
		defer func() { _ = rw.Close() }()
		_ = rw.PrintfLine("220 localhost ready")
		for {
			line, e := rw.ReadLine()
			if e != nil {
				if !errors.Is(e, io.EOF) {
					res.err = e
				}
				return
			}
			res.commands = append(res.commands, line)
			upper := strings.ToUpper(line)
			switch {
			case strings.HasPrefix(upper, "EHLO "):
				if mode == "starttls" || mode == "no-starttls" {
					if mode == "starttls" {
						_ = rw.PrintfLine("250-localhost\r\n250-STARTTLS\r\n250 AUTH PLAIN")
					} else {
						_ = rw.PrintfLine("250 localhost")
					}
				} else {
					_ = rw.PrintfLine("250-localhost\r\n250 AUTH PLAIN")
				}
			case upper == "STARTTLS":
				_ = rw.PrintfLine("220 go ahead")
				c = tls.Server(c, serverTLS)
				rw = textproto.NewConn(c)
				mode = "secure"
			case strings.HasPrefix(upper, "AUTH PLAIN"):
				if mode == "authfail" {
					_ = rw.PrintfLine("535 secret rejected")
				} else {
					_ = rw.PrintfLine("235 authenticated")
				}
			case mode == "refused" && strings.HasPrefix(upper, "RCPT TO:"):
				_ = rw.PrintfLine("550 no such user")
			case mode == "busy" && strings.HasPrefix(upper, "RCPT TO:"):
				_ = rw.PrintfLine("451 try again later")
			case strings.HasPrefix(upper, "MAIL FROM:"), strings.HasPrefix(upper, "RCPT TO:"):
				_ = rw.PrintfLine("250 ok")
			case upper == "DATA":
				if mode == "stall-data" {
					_, _ = io.Copy(io.Discard, c)
					return
				}
				_ = rw.PrintfLine("354 continue")
				b, e := io.ReadAll(rw.DotReader())
				if e != nil {
					res.err = e
					return
				}
				res.data = string(b)
				_ = rw.PrintfLine("250 queued")
			case upper == "*":
				_ = rw.PrintfLine("501 canceled")
			case upper == "QUIT" && mode == "drop-quit":
				return
			case upper == "QUIT":
				_ = rw.PrintfLine("221 bye")
				return
			default:
				res.err = fmt.Errorf("unexpected command %q", line)
				return
			}
		}
	}()
	return ln.Addr().String(), clientTLS, done
}

func TestSMTPRefusals(t *testing.T) {
	for mode, want := range map[string]error{"refused": ErrRejected, "authfail": ErrUnauthorized, "busy": nil} {
		t.Run(mode, func(t *testing.T) {
			addr, _, _ := smtpServer(t, mode)
			tr, err := openSMTP("smtp://user:secret@" + addr + "?tls=none")
			if err != nil {
				t.Fatal(err)
			}
			sent, ok := errors.AsType[*Error](tr.Send(t.Context(), testMessage()))
			if !ok || !errors.Is(sent, ErrDelivery) || sent.Permanent() != (want != nil) || want != nil && !errors.Is(sent, want) {
				t.Errorf("Send = %v, permanent %v, want %v", sent, sent.Permanent(), want)
			}
		})
	}
}

func TestSMTPDelivery(t *testing.T) {
	for _, mode := range []string{"starttls", "implicit", "plain", "drop-quit", "no-starttls", "authfail", "stall", "stall-data"} {
		t.Run(mode, func(t *testing.T) {
			addr, tlsCfg, done := smtpServer(t, mode)
			scheme := "smtp"
			query := "?tls=none&helo=app.example.com"
			if mode == "starttls" || mode == "no-starttls" {
				query = "?helo=app.example.com"
			}
			if mode == "implicit" {
				scheme = "smtps"
				query = "?helo=app.example.com"
			}
			tr, err := openSMTP(scheme + "://user:secret@" + addr + query)
			if err != nil {
				t.Fatal(err)
			}
			tr.tlsConfig = tlsCfg
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			err = tr.Send(ctx, testMessage())
			if mode == "no-starttls" || mode == "authfail" || mode == "stall" || mode == "stall-data" {
				if !errors.Is(err, ErrDelivery) || strings.Contains(err.Error(), "secret") {
					t.Fatalf("error %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			select {
			case res := <-done:
				if res.err != nil {
					t.Fatal(res.err)
				}
				if mode == "no-starttls" {
					for _, c := range res.commands {
						if strings.HasPrefix(c, "MAIL ") || strings.HasPrefix(c, "AUTH ") {
							t.Fatalf("plaintext downgrade: %v", res.commands)
						}
					}
					return
				}
				if mode == "authfail" || mode == "stall" || mode == "stall-data" {
					return
				}
				joined := strings.Join(res.commands, "\n")
				for _, want := range []string{"EHLO app.example.com", "AUTH PLAIN " + base64.StdEncoding.EncodeToString([]byte("\x00user\x00secret")), "MAIL FROM:<from@example.com>", "RCPT TO:<to@example.com>", "RCPT TO:<cc@example.com>", "RCPT TO:<hidden@example.com>", "DATA", "QUIT"} {
					if !strings.Contains(joined, want) {
						t.Errorf("missing %q in %s", want, joined)
					}
				}
				if mode == "starttls" && !strings.Contains(joined, "STARTTLS") {
					t.Fatal(joined)
				}
				m, e := textproto.NewReader(bufio.NewReader(strings.NewReader(res.data))).ReadMIMEHeader()
				if e != nil || m.Get("Bcc") != "" {
					t.Fatalf("headers %v %v", m, e)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("server did not stop")
			}
		})
	}
}
