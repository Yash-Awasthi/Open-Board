package codex

import (
	"bufio"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// maxFrame bounds what the other side can make this one hold.
const maxFrame = 16 << 20

const (
	opText  = 1
	opClose = 8
	opPing  = 9
	opPong  = 10
)

// socket is the little of a WebSocket client (RFC 6455) that JSON messages need.
type socket struct {
	rw io.ReadWriteCloser
	r  *bufio.Reader
}

// dialSocket upgrades an open connection.
func dialSocket(rw io.ReadWriteCloser, host string) (*socket, error) {
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, err
	}
	key := base64.StdEncoding.EncodeToString(nonce[:])
	if _, err := fmt.Fprintf(rw, "GET / HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n"+
		"Sec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n\r\n", host, key); err != nil {
		return nil, err
	}
	s := &socket{rw: rw, r: bufio.NewReader(rw)}
	resp, err := http.ReadResponse(s.r, nil)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusSwitchingProtocols || resp.Header.Get("Sec-WebSocket-Accept") != acceptKey(key) {
		return nil, fmt.Errorf("no websocket: %s", resp.Status)
	}
	return s, nil
}

func acceptKey(key string) string {
	sum := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	return base64.StdEncoding.EncodeToString(sum[:])
}

func (s *socket) write(op byte, data []byte) error {
	frame := []byte{0x80 | op}
	switch n := len(data); {
	case n < 126:
		frame = append(frame, 0x80|byte(n))
	case n < 1<<16:
		frame = binary.BigEndian.AppendUint16(append(frame, 0x80|126), uint16(n))
	default:
		frame = binary.BigEndian.AppendUint64(append(frame, 0x80|127), uint64(n))
	}
	var mask [4]byte
	if _, err := rand.Read(mask[:]); err != nil {
		return err
	}
	frame = append(frame, mask[:]...)
	for i, b := range data {
		frame = append(frame, b^mask[i%4])
	}
	_, err := s.rw.Write(frame)
	return err
}

// read returns the next whole text message.
func (s *socket) read() ([]byte, error) {
	var message []byte
	for {
		var head [2]byte
		if _, err := io.ReadFull(s.r, head[:]); err != nil {
			return nil, err
		}
		size := uint64(head[1] & 0x7f)
		var err error
		switch size {
		case 126:
			var n uint16
			err = binary.Read(s.r, binary.BigEndian, &n)
			size = uint64(n)
		case 127:
			err = binary.Read(s.r, binary.BigEndian, &size)
		}
		if err != nil {
			return nil, err
		}
		if head[1]&0x80 != 0 || size > maxFrame || uint64(len(message))+size > maxFrame {
			return nil, errors.New("bad websocket frame")
		}
		data := make([]byte, size)
		if _, err := io.ReadFull(s.r, data); err != nil {
			return nil, err
		}
		switch head[0] & 0x0f {
		case opClose:
			return nil, io.EOF
		case opPing:
			if err := s.write(opPong, data); err != nil {
				return nil, err
			}
		case opPong:
		default: // text, or the rest of one
			if message = append(message, data...); head[0]&0x80 != 0 {
				return message, nil
			}
		}
	}
}

func (s *socket) Close() error { return s.rw.Close() }

// hostOf returns the host of a ws:// address on this machine. Anything else is
// refused: what is sent there starts work.
func hostOf(address string) (string, error) {
	host, ok := strings.CutPrefix(address, "ws://")
	host, _, _ = strings.Cut(host, "/")
	name := host
	if i := strings.LastIndexByte(host, ':'); i >= 0 {
		name = host[:i]
	}
	if !ok || name != "127.0.0.1" && name != "localhost" && name != "[::1]" {
		return "", fmt.Errorf("%q is not a ws:// address on this machine", address)
	}
	return host, nil
}
