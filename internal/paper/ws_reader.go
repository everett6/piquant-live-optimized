package paper

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

const (
	wsMaxFrame   = 10 << 20
	wsMaxMessage = 16 << 20 // a fragmented message may not grow past this
)

// wsReader reads WebSocket messages into one buffer that is reused, so a steady feed allocates nothing. A returned
// payload is valid only until the next call.
type wsReader struct {
	r   io.Reader
	hdr [14]byte
	ctl [125]byte // control frames may arrive between the fragments of a message
	buf []byte

	onPing func(payload []byte) // answers a ping; called from next
}

// next returns the next complete data message, its fragments joined. Control frames are handled on the way: a ping
// goes to onPing, a pong is skipped, and a close frame ends the stream with io.EOF.
func (w *wsReader) next() ([]byte, error) {
	msg := w.buf[:0]
	open := false // a message is being reassembled
	for {
		op, fin, n, mask, err := w.readHeader()
		if err != nil {
			return nil, err
		}
		if op >= 0x8 {
			p := w.ctl[:n]
			if err := w.readPayload(p, mask); err != nil {
				return nil, err
			}
			switch op {
			case 0x8:
				return nil, io.EOF
			case 0x9:
				if w.onPing != nil {
					w.onPing(p)
				}
			}
			continue
		}
		switch {
		case op != 0: // a new message drops an unfinished one
			msg, open = msg[:0], true
		case !open: // continuation of nothing: read it past, then ignore it
			fin = false
			msg = msg[:0]
		}
		start := len(msg)
		if start+n > wsMaxMessage {
			return nil, errors.New("fragmented message exceeds 16MB limit")
		}
		if start+n > cap(msg) {
			grown := make([]byte, start, start+n+(start+n)/4)
			copy(grown, msg)
			msg = grown
		}
		msg = msg[:start+n]
		w.buf = msg
		if err := w.readPayload(msg[start:], mask); err != nil {
			return nil, err
		}
		if fin {
			return msg, nil
		}
	}
}

// readHeader reads and validates one frame header. The server's frames are normally unmasked; a mask is accepted.
func (w *wsReader) readHeader() (op byte, fin bool, n int, mask []byte, err error) {
	h := w.hdr[:]
	if _, err = io.ReadFull(w.r, h[:2]); err != nil {
		return
	}
	fin, op = h[0]&0x80 != 0, h[0]&0x0F
	masked := h[1]&0x80 != 0
	n = int(h[1] & 0x7F)
	if h[0]&0x70 != 0 {
		err = errors.New("received frame with non-zero RSV bits")
		return
	}
	if op > 0xA || (op > 0x2 && op < 0x8) {
		err = fmt.Errorf("invalid opcode 0x%02X", op)
		return
	}
	if op >= 0x8 && !fin {
		err = errors.New("control frame must have FIN bit set")
		return
	}
	if op >= 0x8 && n > 125 {
		err = errors.New("control frame payload exceeds 125 bytes")
		return
	}
	switch n {
	case 126:
		if _, err = io.ReadFull(w.r, h[2:4]); err != nil {
			return
		}
		n = int(binary.BigEndian.Uint16(h[2:4]))
	case 127:
		if _, err = io.ReadFull(w.r, h[2:10]); err != nil {
			return
		}
		raw := binary.BigEndian.Uint64(h[2:10])
		if raw > wsMaxFrame {
			err = errors.New("frame payload exceeds 10MB limit")
			return
		}
		n = int(raw)
	}
	if masked {
		mask = h[10:14]
		_, err = io.ReadFull(w.r, mask)
	}
	return
}

func (w *wsReader) readPayload(p, mask []byte) error {
	if _, err := io.ReadFull(w.r, p); err != nil {
		return err
	}
	if mask != nil {
		for i := range p {
			p[i] ^= mask[i&3]
		}
	}
	return nil
}
