package core_test

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"testing"
	"time"
)

// wsClient is the smallest RFC 6455 client the parity tests need: short text frames with a
// zero mask, server frames under 64 KiB.
type wsClient struct {
	nc net.Conn
	br *bufio.Reader
}

func dialWS(t *testing.T, addr, path, auth string) *wsClient {
	t.Helper()
	nc, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { nc.Close() })
	_ = nc.SetDeadline(time.Now().Add(5 * time.Second))
	_, _ = fmt.Fprintf(nc, "GET %s HTTP/1.1\r\nHost: localhost\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n"+
		"Sec-WebSocket-Version: 13\r\nSec-WebSocket-Key: MDEyMzQ1Njc4OWFiY2RlZg==\r\nAuthorization: %s\r\n\r\n", path, auth)
	br := bufio.NewReader(nc)
	resp, err := http.ReadResponse(br, nil)
	if err != nil || resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("handshake: %v %v", resp, err)
	}
	return &wsClient{nc, br}
}

func (c *wsClient) call(t *testing.T, msg string) []byte {
	t.Helper()
	if len(msg) > 125 {
		t.Fatal("wsClient sends messages up to 125 bytes")
	}
	frame := []byte{0x81, 0x80 | byte(len(msg)), 0, 0, 0, 0}
	if _, err := c.nc.Write(append(frame, msg...)); err != nil {
		t.Fatal(err)
	}
	for {
		var h [4]byte
		if _, err := io.ReadFull(c.br, h[:2]); err != nil {
			t.Fatal(err)
		}
		n := int(h[1] & 0x7F)
		if n == 126 {
			_, _ = io.ReadFull(c.br, h[2:4])
			n = int(binary.BigEndian.Uint16(h[2:4]))
		}
		p := make([]byte, n)
		if _, err := io.ReadFull(c.br, p); err != nil {
			t.Fatal(err)
		}
		if h[0]&0x0F == 0x1 {
			return p
		}
	}
}
