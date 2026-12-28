// Package ldap implements a minimal, dependency-free LDAPv3 (RFC 4511) client
// supporting Simple Bind, StartTLS, LDAPS, and RFC 4515 Search filters.
package ldap

import (
	"bytes"
	"errors"
	"fmt"
	"io"
)

const (
	classUniversal   byte = 0x00
	classApplication byte = 0x40
	classContext     byte = 0x80

	typeConstructed byte = 0x20

	tagBoolean     byte = 0x01
	tagInteger     byte = 0x02
	tagOctetString byte = 0x04
	tagNull        byte = 0x05
	tagEnumerated  byte = 0x0a
	tagSequence    byte = 0x10
	tagSet         byte = 0x11

	maxPacketBytes = 1 << 20 // 1 MiB
	maxBERDepth    = 64
)

// Packet represents a single ASN.1 BER element.
type Packet struct {
	Class       byte
	Constructed bool
	Tag         byte
	Value       []byte
	Children    []*Packet
}

func (p *Packet) TagByte() byte {
	b := p.Class | (p.Tag & 0x1f)
	if p.Constructed {
		b |= typeConstructed
	}
	return b
}

func (p *Packet) Bytes() []byte {
	var body []byte
	if p.Constructed {
		var buf bytes.Buffer
		for _, c := range p.Children {
			buf.Write(c.Bytes())
		}
		body = buf.Bytes()
	} else {
		body = p.Value
	}
	var out bytes.Buffer
	out.WriteByte(p.TagByte())
	writeLength(&out, len(body))
	out.Write(body)
	return out.Bytes()
}

func writeLength(w *bytes.Buffer, n int) {
	if n < 0x80 {
		w.WriteByte(byte(n))
		return
	}
	var tmp [8]byte
	i := len(tmp)
	for v := n; v > 0; v >>= 8 {
		i--
		tmp[i] = byte(v & 0xff)
	}
	count := len(tmp) - i
	w.WriteByte(0x80 | byte(count))
	w.Write(tmp[i:])
}

func berInt(v int64) []byte {
	if v == 0 {
		return []byte{0}
	}
	var tmp [8]byte
	i := len(tmp)
	for {
		i--
		tmp[i] = byte(v & 0xff)
		next := v >> 8
		if (next == 0 && tmp[i]&0x80 == 0) || (next == -1 && tmp[i]&0x80 != 0) {
			break
		}
		v = next
	}
	return append([]byte(nil), tmp[i:]...)
}

func decodeInt(b []byte) (int64, error) {
	if len(b) == 0 || len(b) > 8 {
		return 0, fmt.Errorf("invalid BER integer length %d", len(b))
	}
	var v int64
	if b[0]&0x80 != 0 {
		v = -1
	}
	for _, c := range b {
		v = (v << 8) | int64(c)
	}
	return v, nil
}

func pktInt(v int64) *Packet {
	return &Packet{Class: classUniversal, Tag: tagInteger, Value: berInt(v)}
}

func pktEnum(v int64) *Packet {
	return &Packet{Class: classUniversal, Tag: tagEnumerated, Value: berInt(v)}
}

func pktBool(v bool) *Packet {
	b := byte(0)
	if v {
		b = 0xff
	}
	return &Packet{Class: classUniversal, Tag: tagBoolean, Value: []byte{b}}
}

func pktString(s string) *Packet {
	return &Packet{Class: classUniversal, Tag: tagOctetString, Value: []byte(s)}
}

func pktBytes(b []byte) *Packet {
	return &Packet{Class: classUniversal, Tag: tagOctetString, Value: b}
}

func pktSeq(children ...*Packet) *Packet {
	return &Packet{Class: classUniversal, Constructed: true, Tag: tagSequence, Children: children}
}

func pktApp(tag byte, constructed bool, children ...*Packet) *Packet {
	return &Packet{Class: classApplication, Constructed: constructed, Tag: tag, Children: children}
}

func pktCtx(tag byte, val []byte) *Packet {
	return &Packet{Class: classContext, Tag: tag, Value: val}
}

func pktCtxSeq(tag byte, children ...*Packet) *Packet {
	return &Packet{Class: classContext, Constructed: true, Tag: tag, Children: children}
}

// ReadPacket reads and decodes a single ASN.1 BER packet from r.
func ReadPacket(r io.Reader) (*Packet, error) {
	return readPacketDepth(r, 0)
}

func readPacketDepth(r io.Reader, depth int) (*Packet, error) {
	if depth > maxBERDepth {
		return nil, errors.New("BER packet nesting too deep")
	}
	var hdr [2]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	tagByte := hdr[0]
	tag := tagByte & 0x1f
	if tag == 0x1f {
		return nil, errors.New("unsupported high-tag-number BER form")
	}
	class := tagByte & 0xc0
	constructed := (tagByte & typeConstructed) != 0

	var length int
	if hdr[1]&0x80 == 0 {
		length = int(hdr[1])
	} else {
		numOctets := int(hdr[1] & 0x7f)
		if numOctets == 0 || numOctets > 4 {
			return nil, fmt.Errorf("unsupported BER length octets %d", numOctets)
		}
		var lb [4]byte
		if _, err := io.ReadFull(r, lb[:numOctets]); err != nil {
			return nil, err
		}
		for i := range numOctets {
			length = (length << 8) | int(lb[i])
		}
	}
	if length < 0 || length > maxPacketBytes {
		return nil, fmt.Errorf("BER packet length %d exceeds limit", length)
	}
	body := make([]byte, length)
	if _, err := io.ReadFull(r, body); err != nil {
		return nil, err
	}
	p := &Packet{
		Class:       class,
		Constructed: constructed,
		Tag:         tag,
	}
	if !constructed {
		p.Value = body
		return p, nil
	}
	br := bytes.NewReader(body)
	for br.Len() > 0 {
		child, err := readPacketDepth(br, depth+1)
		if err != nil {
			return nil, err
		}
		p.Children = append(p.Children, child)
	}
	return p, nil
}
