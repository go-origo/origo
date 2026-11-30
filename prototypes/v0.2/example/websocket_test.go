package main

import (
	"bufio"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"example.com/todoapp/auth"
	"github.com/gowuwu/gowuwu"
)

// A WebSocket starts as a request, so Handle and its rules are enough. This is only what the
// test needs of HTTP/1.1 WebSockets: an app would use a library.
func TestWebSocket(t *testing.T) {
	var log []string
	var send SendCommands = sender{&log}
	a := gowuwu.NewApp[ruleApp](auth.Config{FindUser: findUser})
	a.Add(send.Send) // no channel: only Call can run it
	a.Branch().SignedIn().Handle("GET /ws", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Needed if the login is a cookie: any site can open a WebSocket with it.
		if origin := r.Header.Get("Origin"); origin != "" && origin != "http://"+r.Host {
			http.Error(w, "wrong origin", http.StatusForbidden)
			return
		}
		conn, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		key := sha1.Sum([]byte(r.Header.Get("Sec-WebSocket-Key") + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
		fmt.Fprintf(rw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n",
			base64.StdEncoding.EncodeToString(key[:]))
		_ = rw.Flush()
		for {
			data, err := readFrame(rw.Reader)
			if err != nil {
				return
			}
			var in Text
			if err := json.Unmarshal(data, &in); err != nil {
				return
			}
			out, err := a.Call(r.Context(), SendCommands.Send, in)
			if err != nil {
				out = err.Error()
			}
			_, _ = rw.Write(append([]byte{0x81, byte(len(out))}, out...))
			_ = rw.Flush()
		}
	}))
	h, err := a.Handler()
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(h)
	defer server.Close()
	host := strings.TrimPrefix(server.URL, "http://")

	for _, x := range []struct {
		headers string
		status  int
	}{
		{"", 401},
		{"Authorization: ada\r\nOrigin: http://evil.example\r\n", 403},
		{"Authorization: ada\r\nOrigin: http://" + host + "\r\n", 101},
		{"Authorization: ada\r\n", 101},
	} {
		conn, err := net.Dial("tcp", host)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		fmt.Fprintf(conn, "GET /ws HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n%s\r\n", host, x.headers)
		r := bufio.NewReader(conn)
		res, err := http.ReadResponse(r, nil)
		if err != nil {
			t.Fatal(err)
		}
		if t.Logf("%q: %s", x.headers, res.Status); res.StatusCode != x.status {
			t.Fatal("want", x.status)
		}
		if x.status != 101 {
			continue
		}
		if accept := res.Header.Get("Sec-WebSocket-Accept"); accept != "s3pPLMBiTxaQ9kYGzzhZRbK+xOo=" { // from RFC 6455
			t.Error(accept)
		}
		for _, m := range []struct{ in, out string }{
			{`{"text":"one"}`, "ada: one"}, {`{"text":"two","token":"bob"}`, "ada: two"}, {`{}`, "text is required"},
		} {
			_, _ = conn.Write(maskedFrame(m.in))
			out, err := readFrame(r)
			if err != nil || !strings.Contains(string(out), m.out) {
				t.Errorf("%s: %q %v, want %q", m.in, out, err, m.out)
			}
		}
	}
}

// readFrame reads one text frame shorter than 126 bytes.
func readFrame(r io.Reader) ([]byte, error) {
	head := make([]byte, 2)
	if _, err := io.ReadFull(r, head); err != nil {
		return nil, err
	}
	mask := make([]byte, 4)
	if head[1]&0x80 != 0 {
		if _, err := io.ReadFull(r, mask); err != nil {
			return nil, err
		}
	}
	data := make([]byte, head[1]&0x7f)
	_, err := io.ReadFull(r, data)
	for i := range data {
		data[i] ^= mask[i%4]
	}
	return data, err
}

func maskedFrame(text string) []byte {
	frame := []byte{0x81, 0x80 | byte(len(text)), 1, 2, 3, 4}
	for i := range len(text) {
		frame = append(frame, text[i]^byte(i%4+1))
	}
	return frame
}
