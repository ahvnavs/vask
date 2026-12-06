package web

import (
	"bufio"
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
	"sync"
	"time"
)

const (
	wsGUID            = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
	maxWSReadPayload  = 1 * 1024 * 1024 // 1 MiB
	wsWriteTimeout    = 10 * time.Second
	wsCloseNormal     = 1000
	wsClosePolicy     = 1008
	wsCloseMsgTooBig  = 1009
	wsOpContinuation  = 0x0
	wsOpText          = 0x1
	wsOpBinary        = 0x2
	wsOpClose         = 0x8
	wsOpPing          = 0x9
	wsOpPong          = 0xA
)

var (
	errWSClosed      = errors.New("websocket closed")
	errWSProtocol    = errors.New("websocket protocol error")
	errWSMsgTooLarge = errors.New("websocket message too large")
)

type wsConn struct {
	conn      net.Conn
	br        *bufio.Reader
	isServer  bool
	writeMu   sync.Mutex
	closeOnce sync.Once
	done      chan struct{}
}

func newWSConn(conn net.Conn, br *bufio.Reader, isServer bool) *wsConn {
	return &wsConn{
		conn:     conn,
		br:       br,
		isServer: isServer,
		done:     make(chan struct{}),
	}
}

func acceptWebSocket(w http.ResponseWriter, r *http.Request) (*wsConn, error) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return nil, errors.New("websocket requires GET")
	}
	if !headerContainsToken(r.Header, "Connection", "upgrade") ||
		!strings.EqualFold(strings.TrimSpace(r.Header.Get("Upgrade")), "websocket") {
		http.Error(w, "upgrade required", http.StatusUpgradeRequired)
		return nil, errors.New("missing websocket upgrade headers")
	}
	if strings.TrimSpace(r.Header.Get("Sec-WebSocket-Version")) != "13" {
		http.Error(w, "unsupported websocket version", http.StatusBadRequest)
		return nil, errors.New("unsupported Sec-WebSocket-Version")
	}
	key := strings.TrimSpace(r.Header.Get("Sec-WebSocket-Key"))
	if key == "" {
		http.Error(w, "missing Sec-WebSocket-Key", http.StatusBadRequest)
		return nil, errors.New("missing Sec-WebSocket-Key")
	}

	rc := http.NewResponseController(w)
	conn, rw, err := rc.Hijack()
	if err != nil {
		http.Error(w, "websocket hijack failed", http.StatusInternalServerError)
		return nil, fmt.Errorf("hijack connection: %w", err)
	}
	_ = conn.SetDeadline(time.Time{})

	accept := computeWebSocketAccept(key)
	resp := "HTTP/1.1 101 Switching Protocols\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + accept + "\r\n\r\n"
	if _, err := rw.WriteString(resp); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("write handshake: %w", err)
	}
	if err := rw.Flush(); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("flush handshake: %w", err)
	}

	return newWSConn(conn, rw.Reader, true), nil
}

func computeWebSocketAccept(key string) string {
	h := sha1.New()
	_, _ = io.WriteString(h, key)
	_, _ = io.WriteString(h, wsGUID)
	return base64.StdEncoding.EncodeToString(h.Sum(nil))
}

func headerContainsToken(h http.Header, name, token string) bool {
	for _, val := range h.Values(name) {
		for _, part := range strings.Split(val, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return true
			}
		}
	}
	return false
}

func (c *wsConn) Done() <-chan struct{} {
	return c.done
}

func (c *wsConn) Close() error {
	var err error
	c.closeOnce.Do(func() {
		close(c.done)
		err = c.conn.Close()
	})
	return err
}

func (c *wsConn) CloseWithCode(code uint16, reason string) error {
	payload := make([]byte, 2+len(reason))
	binary.BigEndian.PutUint16(payload[:2], code)
	copy(payload[2:], reason)
	_ = c.writeFrame(wsOpClose, payload)
	return c.Close()
}

func (c *wsConn) WriteText(data []byte) error {
	return c.writeFrame(wsOpText, data)
}

func (c *wsConn) WritePing() error {
	return c.writeFrame(wsOpPing, nil)
}

func (c *wsConn) writeFrame(opcode byte, payload []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	select {
	case <-c.done:
		return errWSClosed
	default:
	}

	var header [14]byte
	header[0] = 0x80 | (opcode & 0x0f)
	n := 2
	plen := len(payload)
	maskBit := byte(0)
	if !c.isServer {
		maskBit = 0x80
	}

	switch {
	case plen <= 125:
		header[1] = maskBit | byte(plen)
	case plen <= 65535:
		header[1] = maskBit | 126
		binary.BigEndian.PutUint16(header[2:4], uint16(plen))
		n = 4
	default:
		header[1] = maskBit | 127
		binary.BigEndian.PutUint64(header[2:10], uint64(plen))
		n = 10
	}

	var maskKey [4]byte
	if !c.isServer {
		if _, err := rand.Read(maskKey[:]); err != nil {
			return err
		}
		copy(header[n:n+4], maskKey[:])
		n += 4
	}

	_ = c.conn.SetWriteDeadline(time.Now().Add(wsWriteTimeout))
	if _, err := c.conn.Write(header[:n]); err != nil {
		return err
	}
	if plen > 0 {
		if !c.isServer {
			masked := make([]byte, plen)
			for i := 0; i < plen; i++ {
				masked[i] = payload[i] ^ maskKey[i%4]
			}
			if _, err := c.conn.Write(masked); err != nil {
				return err
			}
		} else {
			if _, err := c.conn.Write(payload); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c *wsConn) ReadMessage() (byte, []byte, error) {
	var msgOp byte
	var msgBuf []byte

	for {
		fin, opcode, payload, err := c.readFrame()
		if err != nil {
			return 0, nil, err
		}

		switch opcode {
		case wsOpClose:
			_ = c.writeFrame(wsOpClose, nil)
			_ = c.Close()
			return wsOpClose, payload, errWSClosed
		case wsOpPing:
			if err := c.writeFrame(wsOpPong, payload); err != nil {
				return 0, nil, err
			}
			continue
		case wsOpPong:
			continue
		case wsOpText, wsOpBinary:
			if msgOp != 0 {
				return 0, nil, errWSProtocol
			}
			msgOp = opcode
			if len(payload) > maxWSReadPayload {
				_ = c.CloseWithCode(wsCloseMsgTooBig, "message too large")
				return 0, nil, errWSMsgTooLarge
			}
			msgBuf = append(msgBuf, payload...)
			if fin {
				return msgOp, msgBuf, nil
			}
		case wsOpContinuation:
			if msgOp == 0 {
				return 0, nil, errWSProtocol
			}
			if len(msgBuf)+len(payload) > maxWSReadPayload {
				_ = c.CloseWithCode(wsCloseMsgTooBig, "message too large")
				return 0, nil, errWSMsgTooLarge
			}
			msgBuf = append(msgBuf, payload...)
			if fin {
				return msgOp, msgBuf, nil
			}
		default:
			return 0, nil, errWSProtocol
		}
	}
}

func (c *wsConn) readFrame() (fin bool, opcode byte, payload []byte, err error) {
	var hdr [2]byte
	if _, err := io.ReadFull(c.br, hdr[:]); err != nil {
		return false, 0, nil, err
	}
	fin = (hdr[0] & 0x80) != 0
	opcode = hdr[0] & 0x0f
	masked := (hdr[1] & 0x80) != 0
	length7 := uint64(hdr[1] & 0x7f)

	if c.isServer && !masked {
		return false, 0, nil, errWSProtocol
	}
	if !c.isServer && masked {
		return false, 0, nil, errWSProtocol
	}

	var plen uint64
	switch length7 {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(c.br, ext[:]); err != nil {
			return false, 0, nil, err
		}
		plen = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(c.br, ext[:]); err != nil {
			return false, 0, nil, err
		}
		plen = binary.BigEndian.Uint64(ext[:])
	default:
		plen = length7
	}

	if plen > maxWSReadPayload {
		_ = c.CloseWithCode(wsCloseMsgTooBig, "frame too large")
		return false, 0, nil, errWSMsgTooLarge
	}

	var maskKey [4]byte
	if masked {
		if _, err := io.ReadFull(c.br, maskKey[:]); err != nil {
			return false, 0, nil, err
		}
	}

	if plen > 0 {
		payload = make([]byte, int(plen))
		if _, err := io.ReadFull(c.br, payload); err != nil {
			return false, 0, nil, err
		}
		if masked {
			for i := range payload {
				payload[i] ^= maskKey[i%4]
			}
		}
	}

	return fin, opcode, payload, nil
}

// DialWebSocketForTest connects a minimal RFC 6455 WebSocket client over HTTP/1.1.
// Returned statusCode is populated if the server rejects the upgrade before 101.
func DialWebSocketForTest(rawURL string, headers http.Header) (*wsConn, int, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, 0, err
	}
	host := u.Host
	if !strings.Contains(host, ":") {
		host += ":80"
	}
	conn, err := net.DialTimeout("tcp", host, 5*time.Second)
	if err != nil {
		return nil, 0, err
	}

	var keyBytes [16]byte
	if _, err := rand.Read(keyBytes[:]); err != nil {
		_ = conn.Close()
		return nil, 0, err
	}
	secKey := base64.StdEncoding.EncodeToString(keyBytes[:])

	reqPath := u.RequestURI()
	var req strings.Builder
	fmt.Fprintf(&req, "GET %s HTTP/1.1\r\n", reqPath)
	fmt.Fprintf(&req, "Host: %s\r\n", u.Host)
	req.WriteString("Upgrade: websocket\r\n")
	req.WriteString("Connection: Upgrade\r\n")
	req.WriteString("Sec-WebSocket-Version: 13\r\n")
	fmt.Fprintf(&req, "Sec-WebSocket-Key: %s\r\n", secKey)
	for k, vals := range headers {
		for _, v := range vals {
			fmt.Fprintf(&req, "%s: %s\r\n", k, v)
		}
	}
	req.WriteString("\r\n")

	if _, err := io.WriteString(conn, req.String()); err != nil {
		_ = conn.Close()
		return nil, 0, err
	}

	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		_ = conn.Close()
		return nil, 0, err
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		code := resp.StatusCode
		_ = resp.Body.Close()
		_ = conn.Close()
		return nil, code, fmt.Errorf("unexpected status %d", code)
	}
	wantAccept := computeWebSocketAccept(secKey)
	if resp.Header.Get("Sec-WebSocket-Accept") != wantAccept {
		_ = conn.Close()
		return nil, resp.StatusCode, errors.New("invalid Sec-WebSocket-Accept")
	}

	return newWSConn(conn, br, false), http.StatusSwitchingProtocols, nil
}
