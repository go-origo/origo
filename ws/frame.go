package ws

import (
	"bufio"
	"bytes"
	"compress/flate"
	"crypto/sha1" //nolint:gosec // G505: RFC 6455 mandates SHA-1 for Sec-WebSocket-Accept
	"encoding/base64"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	opContinuation = 0x0
	opText         = 0x1
	opBinary       = 0x2
	opClose        = 0x8
	opPing         = 0x9
	opPong         = 0xA

	closeGoingAway     = 1001
	closeProtocol      = 1002
	closeNoStatus      = 1005
	closeInvalidData   = 1007
	closePolicy        = 1008
	closeTooBig        = 1009
	closeTryAgainLater = 1013

	maxControlPayload = 125
	maxFragments      = 1024
	acceptGUID        = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

	finBit  = 0x80
	rsv1Bit = 0x40

	// compressMin is the smallest outgoing message worth compressing.
	compressMin = 256
	// deflateTail is the empty stored block that RFC 7692 strips from every message.
	deflateTail = "\x00\x00\xff\xff"
)

// deflateEnd restores the stripped tail and adds a final empty block, so a complete message
// reads to a clean io.EOF and a truncated one fails.
var deflateEnd = []byte(deflateTail + "\x01\x00\x00\xff\xff")

// flate.NewWriter and flate.NewReader allocate large windows: reuse them across messages.
var (
	flateWriters = sync.Pool{New: func() any {
		w, _ := flate.NewWriter(nil, flate.BestSpeed)
		return w
	}}
	flateReaders = sync.Pool{New: func() any { return flate.NewReader(nil) }}
)

// inflate decompresses one permessage-deflate message, failing once it exceeds limit bytes.
func inflate(p []byte, limit int64) ([]byte, error) {
	fr := flateReaders.Get().(io.ReadCloser)
	defer func() {
		_ = fr.(flate.Resetter).Reset(strings.NewReader(""), nil)
		flateReaders.Put(fr)
	}()
	_ = fr.(flate.Resetter).Reset(io.MultiReader(bytes.NewReader(p), bytes.NewReader(deflateEnd)), nil)
	var out bytes.Buffer
	n, err := out.ReadFrom(io.LimitReader(fr, limit+1))
	switch {
	case err != nil:
		return nil, &closeError{closeInvalidData, "invalid compressed message"}
	case n > limit:
		return nil, &closeError{closeTooBig, "message too big"}
	}
	return out.Bytes(), nil
}

// deflate compresses one message with a fresh context, as no_context_takeover requires.
func deflate(p []byte) []byte {
	var out bytes.Buffer
	fw := flateWriters.Get().(*flate.Writer)
	fw.Reset(&out)
	_, _ = fw.Write(p)
	_ = fw.Flush()
	fw.Reset(io.Discard)
	flateWriters.Put(fw)
	return bytes.TrimSuffix(out.Bytes(), []byte(deflateTail))
}

func acceptKey(key string) string {
	h := sha1.Sum([]byte(key + acceptGUID)) //nolint:gosec // G401: RFC 6455 mandates SHA-1 for Sec-WebSocket-Accept
	return base64.StdEncoding.EncodeToString(h[:])
}

// closeError ends the connection with a close frame carrying code and reason.
type closeError struct {
	code   uint16
	reason string
}

func (e *closeError) Error() string { return e.reason }

var errPeerClosed = errors.New("ws: the peer closed the connection")

type conn struct {
	br           *bufio.Reader
	nc           net.Conn
	maxMessage   int64
	idleTimeout  time.Duration
	writeTimeout time.Duration
	deflate      bool // permessage-deflate was negotiated

	wmu    sync.Mutex
	closed bool

	dmu     sync.Mutex
	stopped bool
}

// stop makes the pending and every later read fail at once.
func (c *conn) stop() {
	c.dmu.Lock()
	defer c.dmu.Unlock()
	c.stopped = true
	_ = c.nc.SetReadDeadline(time.Now())
}

// readMessage returns the next complete data message and its opcode, opText or opBinary.
// It answers pings and the close handshake.
func (c *conn) readMessage() (byte, []byte, error) {
	var (
		msg         []byte
		msgOp       byte
		compressed  bool
		msgDeadline time.Time
		fragments   int
	)
	for {
		if !msgDeadline.IsZero() && !time.Now().Before(msgDeadline) {
			return 0, nil, &closeError{closeGoingAway, "fragment assembly timeout"}
		}
		fin, rsv1, op, payload, err := c.readFrame(c.maxMessage-int64(len(msg)), msgDeadline)
		if err != nil {
			return 0, nil, err
		}
		switch op {
		case opPing:
			if err := c.write(opPong, payload); err != nil {
				return 0, nil, err
			}
			continue
		case opPong:
			continue
		case opClose:
			return 0, nil, c.answerClose(payload)
		case opText, opBinary:
			if msgOp != 0 {
				return 0, nil, &closeError{closeProtocol, "expected a continuation frame"}
			}
			msgOp, compressed, msg = op, rsv1, payload
			fragments = 1
			if !fin && c.idleTimeout > 0 {
				msgDeadline = time.Now().Add(c.idleTimeout)
			}
		case opContinuation:
			if msgOp == 0 {
				return 0, nil, &closeError{closeProtocol, "unexpected continuation frame"}
			}
			fragments++
			if fragments > maxFragments {
				return 0, nil, &closeError{closeTooBig, "too many fragments"}
			}
			msg = append(msg, payload...)
		default:
			return 0, nil, &closeError{closeProtocol, "unknown opcode"}
		}
		if !fin {
			continue
		}
		if compressed {
			if msg, err = inflate(msg, c.maxMessage); err != nil {
				return 0, nil, err
			}
		}
		if msgOp == opText && !utf8.Valid(msg) {
			return 0, nil, &closeError{closeInvalidData, "text message is not valid UTF-8"}
		}
		return msgOp, msg, nil
	}
}

// readFrame reads one client frame. limit bounds data frame payloads. RSV1 marks a compressed
// message and is only valid on its first frame, once permessage-deflate is negotiated.
func (c *conn) readFrame(limit int64, deadline time.Time) (fin, rsv1 bool, op byte, payload []byte, err error) {
	c.dmu.Lock()
	if !c.stopped && c.idleTimeout > 0 {
		if deadline.IsZero() {
			deadline = time.Now().Add(c.idleTimeout)
		}
		_ = c.nc.SetReadDeadline(deadline)
	}
	c.dmu.Unlock()
	var h [8]byte
	if _, err := io.ReadFull(c.br, h[:2]); err != nil {
		return false, false, 0, nil, err
	}
	fin, rsv1, op = h[0]&finBit != 0, h[0]&rsv1Bit != 0, h[0]&0x0F
	if op > opBinary && (op < opClose || op > opPong) {
		return false, false, 0, nil, &closeError{closeProtocol, "unknown opcode"}
	}
	if h[0]&0x30 != 0 || rsv1 && (!c.deflate || op != opText && op != opBinary) {
		return false, false, 0, nil, &closeError{closeProtocol, "reserved bits are set"}
	}
	if h[1]&0x80 == 0 {
		return false, false, 0, nil, &closeError{closeProtocol, "client frames must be masked"}
	}
	n := uint64(h[1] & 0x7F)
	switch n {
	case 126:
		if _, err := io.ReadFull(c.br, h[:2]); err != nil {
			return false, false, 0, nil, err
		}
		n = uint64(binary.BigEndian.Uint16(h[:2]))
		if n < 126 {
			return false, false, 0, nil, &closeError{closeProtocol, "invalid payload length"}
		}
	case 127:
		if _, err := io.ReadFull(c.br, h[:8]); err != nil {
			return false, false, 0, nil, err
		}
		n = binary.BigEndian.Uint64(h[:8])
		if n <= 0xFFFF || n>>63 != 0 {
			return false, false, 0, nil, &closeError{closeProtocol, "invalid payload length"}
		}
	}
	if op >= opClose {
		if !fin || n > maxControlPayload {
			return false, false, 0, nil, &closeError{closeProtocol, "invalid control frame"}
		}
	} else if limit < 0 || n > uint64(limit) {
		return false, false, 0, nil, &closeError{closeTooBig, "message too big"}
	}
	var key [4]byte
	if _, err := io.ReadFull(c.br, key[:]); err != nil {
		return false, false, 0, nil, err
	}
	payload = make([]byte, n)
	if _, err := io.ReadFull(c.br, payload); err != nil {
		return false, false, 0, nil, err
	}
	unmask(payload, key)
	return fin, rsv1, op, payload, nil
}

func unmask(p []byte, key [4]byte) {
	k := uint64(binary.LittleEndian.Uint32(key[:]))
	k |= k << 32
	for len(p) >= 8 {
		binary.LittleEndian.PutUint64(p, binary.LittleEndian.Uint64(p)^k)
		p = p[8:]
	}
	for i := range p {
		p[i] ^= key[i&3]
	}
}

// answerClose echoes the peer's close frame, as RFC 6455 section 5.5.1 requires.
func (c *conn) answerClose(payload []byte) error {
	if len(payload) == 0 {
		_ = c.close(closeNoStatus, "")
		return errPeerClosed
	}
	if len(payload) == 1 {
		return &closeError{closeProtocol, "invalid close payload"}
	}
	code := binary.BigEndian.Uint16(payload)
	if !validCloseCode(code) || !utf8.Valid(payload[2:]) {
		return &closeError{closeProtocol, "invalid close payload"}
	}
	_ = c.close(code, "")
	return errPeerClosed
}

func validCloseCode(code uint16) bool {
	switch {
	case code >= 3000 && code <= 4999:
		return true
	case code < 1000 || code > 1014:
		return false
	}
	return code != 1004 && code != closeNoStatus && code != 1006
}

// writeMessage sends a data message, compressed when permessage-deflate was negotiated and
// the message is big enough to gain from it.
func (c *conn) writeMessage(op byte, payload []byte) error {
	if c.deflate && len(payload) >= compressMin {
		return c.write(op|rsv1Bit, deflate(payload))
	}
	return c.write(op, payload)
}

// write sends one unmasked, unfragmented frame. op may carry rsv1Bit.
func (c *conn) write(op byte, payload []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if c.closed {
		return net.ErrClosed
	}
	return c.writeLocked(op, payload)
}

func (c *conn) writeLocked(op byte, payload []byte) error {
	var h [10]byte
	h[0] = finBit | op
	n := 2
	switch l := len(payload); {
	case l < 126:
		h[1] = byte(l)
	case l <= 0xFFFF:
		h[1] = 126
		binary.BigEndian.PutUint16(h[2:], uint16(l))
		n = 4
	default:
		h[1] = 127
		binary.BigEndian.PutUint64(h[2:], uint64(l))
		n = 10
	}
	if c.writeTimeout > 0 {
		_ = c.nc.SetWriteDeadline(time.Now().Add(c.writeTimeout))
	}
	bufs := net.Buffers{h[:n], payload}
	_, err := bufs.WriteTo(c.nc)
	if err != nil {
		c.closed = true
		_ = c.nc.Close()
	}
	return err
}

// close sends a close frame once. Later writes fail. closeNoStatus sends an empty payload.
func (c *conn) close(code uint16, reason string) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if c.closed {
		return nil
	}
	c.closed = true
	var payload []byte
	if code != closeNoStatus {
		if len(reason) > maxControlPayload-2 {
			reason = reason[:maxControlPayload-2]
		}
		payload = binary.BigEndian.AppendUint16(nil, code)
		payload = append(payload, reason...)
	}
	return c.writeLocked(opClose, payload)
}
