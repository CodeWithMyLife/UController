package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// wsConn is a minimal RFC 6455 client, just enough for mihomo's /logs
// stream (server → client text frames, no fragmentation in practice).
type wsConn struct {
	conn net.Conn
	r    *bufio.Reader
}

func dialWS(ctx context.Context, rawURL, secret string) (*wsConn, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}
	if u.Scheme == "https" {
		u.Scheme = "wss"
	} else {
		u.Scheme = "ws"
	}
	if u.Scheme != "ws" {
		return nil, fmt.Errorf("logs over %s not supported (use http backend)", u.Scheme)
	}
	addr := u.Host
	if !strings.Contains(addr, ":") {
		addr += ":80"
	}
	d := net.Dialer{Timeout: 10 * time.Second}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	key := make([]byte, 16)
	_, _ = rand.Read(key)
	keyB64 := base64.StdEncoding.EncodeToString(key)
	path := u.RequestURI()
	var b strings.Builder
	fmt.Fprintf(&b, "GET %s HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n", path, u.Host, keyB64)
	if secret != "" {
		fmt.Fprintf(&b, "Authorization: Bearer %s\r\n", secret)
	}
	b.WriteString("\r\n")
	if _, err := conn.Write([]byte(b.String())); err != nil {
		conn.Close()
		return nil, err
	}
	r := bufio.NewReader(conn)
	status, err := r.ReadString('\n')
	if err != nil {
		conn.Close()
		return nil, err
	}
	if !strings.Contains(status, "101") {
		conn.Close()
		return nil, fmt.Errorf("ws handshake failed: %s", strings.TrimSpace(status))
	}
	// Drain headers; optionally verify Sec-WebSocket-Accept.
	expect := wsAccept(keyB64)
	ok := false
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			conn.Close()
			return nil, err
		}
		if strings.HasPrefix(strings.ToLower(line), "sec-websocket-accept:") &&
			strings.Contains(line, expect) {
			ok = true
		}
		if line == "\r\n" || line == "\n" {
			break
		}
	}
	if !ok {
		// Some cores omit the accept hash; tolerate rather than fail hard.
	}
	return &wsConn{conn: conn, r: r}, nil
}

func wsAccept(key string) string {
	h := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	return base64.StdEncoding.EncodeToString(h[:])
}

// ReadMessage returns the next complete text/binary message payload.
func (w *wsConn) ReadMessage(ctx context.Context) ([]byte, error) {
	deadline := time.Now().Add(75 * time.Second)
	_ = w.conn.SetReadDeadline(deadline)
	var payload []byte
	for {
		fin, opcode, data, err := w.readFrame()
		if err != nil {
			return nil, err
		}
		switch opcode {
		case 0x9: // ping → pong
			if err := w.writeFrame(0xA, data); err != nil {
				return nil, err
			}
			continue
		case 0x8: // close
			return nil, errors.New("ws closed by peer")
		case 0x0, 0x1, 0x2:
			payload = append(payload, data...)
			if fin {
				return payload, nil
			}
		}
	}
}

func (w *wsConn) readFrame() (fin bool, opcode byte, payload []byte, err error) {
	var hdr [2]byte
	if _, err = io.ReadFull(w.r, hdr[:]); err != nil {
		return
	}
	fin = hdr[0]&0x80 != 0
	opcode = hdr[0] & 0x0F
	masked := hdr[1]&0x80 != 0
	length := uint64(hdr[1] & 0x7F)
	switch length {
	case 126:
		var ext [2]byte
		if _, err = io.ReadFull(w.r, ext[:]); err != nil {
			return
		}
		length = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err = io.ReadFull(w.r, ext[:]); err != nil {
			return
		}
		length = binary.BigEndian.Uint64(ext[:])
	}
	if length > 1<<24 {
		err = errors.New("ws frame too large")
		return
	}
	var mask [4]byte
	if masked {
		if _, err = io.ReadFull(w.r, mask[:]); err != nil {
			return
		}
	}
	payload = make([]byte, length)
	if _, err = io.ReadFull(w.r, payload); err != nil {
		return
	}
	if masked {
		for i := range payload {
			payload[i] ^= mask[i%4]
		}
	}
	return
}

// writeFrame sends a masked client frame (used for pongs).
func (w *wsConn) writeFrame(opcode byte, payload []byte) error {
	var hdr []byte
	b0 := byte(0x80) | opcode
	hdr = append(hdr, b0)
	n := len(payload)
	maskBit := byte(0x80)
	switch {
	case n < 126:
		hdr = append(hdr, maskBit|byte(n))
	case n < 65536:
		hdr = append(hdr, maskBit|126, byte(n>>8), byte(n))
	default:
		hdr = append(hdr, maskBit|127)
		var ext [8]byte
		binary.BigEndian.PutUint64(ext[:], uint64(n))
		hdr = append(hdr, ext[:]...)
	}
	var mask [4]byte
	_, _ = rand.Read(mask[:])
	hdr = append(hdr, mask[:]...)
	masked := make([]byte, n)
	for i := range payload {
		masked[i] = payload[i] ^ mask[i%4]
	}
	if _, err := w.conn.Write(hdr); err != nil {
		return err
	}
	_, err := w.conn.Write(masked)
	return err
}

// Close terminates the socket.
func (w *wsConn) Close() error { return w.conn.Close() }

var _ = http.MethodGet // keep net/http import used if refactored
