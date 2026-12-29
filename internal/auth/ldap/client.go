package ldap

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"time"
)

const (
	// LDAPv3 result codes (RFC 4511 Appendix A)
	ResultSuccess            = 0
	ResultSizeLimitExceeded  = 4
	ResultInvalidCredentials = 49

	startTLSOID = "1.3.6.1.4.1.1466.20037"

	// LDAPv3 protocolOp application tags
	opBindRequest           byte = 0
	opBindResponse          byte = 1
	opUnbindRequest         byte = 2
	opSearchRequest         byte = 3
	opSearchResultEntry     byte = 4
	opSearchResultDone      byte = 5
	opSearchResultReference byte = 19
	opExtendedRequest       byte = 23
	opExtendedResponse      byte = 24
)

// ResultError represents a non-zero LDAP result code returned by the server.
type ResultError struct {
	Code    int
	Message string
}

func (e *ResultError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("ldap error %d: %s", e.Code, e.Message)
	}
	return fmt.Sprintf("ldap error %d", e.Code)
}

// Entry represents a single LDAP search result entry.
type Entry struct {
	DN    string
	Attrs map[string][]string // lowercased attribute names -> values
}

// First returns the first value for attr (case-insensitive), or "".
func (e Entry) First(attr string) string {
	vals := e.Attrs[strings.ToLower(attr)]
	if len(vals) == 0 {
		return ""
	}
	return vals[0]
}

// Values returns all values for attr (case-insensitive).
func (e Entry) Values(attr string) []string {
	return e.Attrs[strings.ToLower(attr)]
}

// Conn is a single LDAPv3 client connection. It is not safe for concurrent use.
type Conn struct {
	conn  net.Conn
	r     *bufio.Reader
	msgID int64
}

// Dial connects to an ldap:// or ldaps:// server, optionally upgrading with StartTLS.
func Dial(ctx context.Context, rawURL string, startTLS bool, tlsCfg *tls.Config) (*Conn, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("invalid ldap url: %w", err)
	}
	if u.Scheme != "ldap" && u.Scheme != "ldaps" {
		return nil, fmt.Errorf("unsupported ldap scheme %q", u.Scheme)
	}
	host := u.Hostname()
	if host == "" {
		return nil, errors.New("ldap url missing host")
	}
	port := u.Port()
	if port == "" {
		if u.Scheme == "ldaps" {
			port = "636"
		} else {
			port = "389"
		}
	}
	addr := net.JoinHostPort(host, port)

	var dialer net.Dialer
	if dl, ok := ctx.Deadline(); ok {
		dialer.Deadline = dl
	} else {
		dialer.Timeout = 10 * time.Second
	}
	rawConn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	if dl, ok := ctx.Deadline(); ok {
		rawConn.SetDeadline(dl)
	} else {
		rawConn.SetDeadline(time.Now().Add(10 * time.Second))
	}

	makeTLS := func() *tls.Config {
		var cfg *tls.Config
		if tlsCfg != nil {
			cfg = tlsCfg.Clone()
		} else {
			cfg = &tls.Config{}
		}
		if cfg.ServerName == "" {
			cfg.ServerName = host
		}
		if cfg.MinVersion == 0 {
			cfg.MinVersion = tls.VersionTLS12
		}
		return cfg
	}

	if u.Scheme == "ldaps" {
		tc := tls.Client(rawConn, makeTLS())
		if err := tc.HandshakeContext(ctx); err != nil {
			rawConn.Close()
			return nil, fmt.Errorf("ldaps handshake: %w", err)
		}
		rawConn = tc
	}

	c := &Conn{conn: rawConn, r: bufio.NewReader(rawConn)}
	if u.Scheme == "ldap" && startTLS {
		if err := c.startTLS(ctx, makeTLS()); err != nil {
			rawConn.Close()
			return nil, err
		}
	}
	return c, nil
}

func (c *Conn) nextID() int64 {
	c.msgID++
	return c.msgID
}

func (c *Conn) send(op *Packet) (int64, error) {
	id := c.nextID()
	msg := pktSeq(pktInt(id), op)
	_, err := c.conn.Write(msg.Bytes())
	return id, err
}

func (c *Conn) readMessage(expectedID int64) (*Packet, error) {
	pkt, err := ReadPacket(c.r)
	if err != nil {
		return nil, err
	}
	if pkt.Class != classUniversal || !pkt.Constructed || pkt.Tag != tagSequence || len(pkt.Children) < 2 {
		return nil, errors.New("malformed LDAPMessage")
	}
	gotID, err := decodeInt(pkt.Children[0].Value)
	if err != nil {
		return nil, fmt.Errorf("invalid LDAP messageID: %w", err)
	}
	if gotID != expectedID {
		return nil, fmt.Errorf("unexpected LDAP messageID %d (want %d)", gotID, expectedID)
	}
	return pkt.Children[1], nil
}

func parseResult(op *Packet) error {
	if len(op.Children) < 3 {
		return errors.New("malformed LDAPResult")
	}
	code, err := decodeInt(op.Children[0].Value)
	if err != nil {
		return fmt.Errorf("invalid LDAP resultCode: %w", err)
	}
	if code == ResultSuccess {
		return nil
	}
	return &ResultError{Code: int(code), Message: string(op.Children[2].Value)}
}

func (c *Conn) startTLS(ctx context.Context, cfg *tls.Config) error {
	req := pktApp(opExtendedRequest, true, pktCtx(0, []byte(startTLSOID)))
	id, err := c.send(req)
	if err != nil {
		return fmt.Errorf("send StartTLS: %w", err)
	}
	op, err := c.readMessage(id)
	if err != nil {
		return fmt.Errorf("read StartTLS response: %w", err)
	}
	if op.Class != classApplication || op.Tag != opExtendedResponse {
		return fmt.Errorf("unexpected StartTLS response tag %d", op.Tag)
	}
	if err := parseResult(op); err != nil {
		return fmt.Errorf("StartTLS refused: %w", err)
	}
	tc := tls.Client(c.conn, cfg)
	if err := tc.HandshakeContext(ctx); err != nil {
		return fmt.Errorf("StartTLS handshake: %w", err)
	}
	c.conn = tc
	c.r = bufio.NewReader(tc)
	return nil
}

// Bind performs an LDAPv3 Simple Bind.
func (c *Conn) Bind(dn, password string) error {
	req := pktApp(opBindRequest, true,
		pktInt(3),
		pktString(dn),
		pktCtx(0, []byte(password)),
	)
	id, err := c.send(req)
	if err != nil {
		return err
	}
	op, err := c.readMessage(id)
	if err != nil {
		return err
	}
	if op.Class != classApplication || op.Tag != opBindResponse {
		return fmt.Errorf("unexpected BindResponse tag %d", op.Tag)
	}
	return parseResult(op)
}

// Search performs a subtree search (scope = 2) with the given RFC 4515 filter.
func (c *Conn) Search(baseDN, filter string, attrs []string, sizeLimit, timeLimit int) ([]Entry, error) {
	return c.searchWithScope(baseDN, 2, filter, attrs, sizeLimit, timeLimit)
}

// SearchBase performs a base-object search (scope = 0) targeting only baseDN itself.
func (c *Conn) SearchBase(baseDN, filter string, attrs []string, sizeLimit, timeLimit int) ([]Entry, error) {
	return c.searchWithScope(baseDN, 0, filter, attrs, sizeLimit, timeLimit)
}

func (c *Conn) searchWithScope(baseDN string, scope int64, filter string, attrs []string, sizeLimit, timeLimit int) ([]Entry, error) {
	flt, err := ParseFilter(filter)
	if err != nil {
		return nil, err
	}
	attrPkts := make([]*Packet, len(attrs))
	for i, a := range attrs {
		attrPkts[i] = pktString(a)
	}
	req := pktApp(opSearchRequest, true,
		pktString(baseDN),
		pktEnum(scope), // 0=baseObject, 2=wholeSubtree
		pktEnum(0),     // neverDerefAliases
		pktInt(int64(sizeLimit)),
		pktInt(int64(timeLimit)),
		pktBool(false), // typesOnly
		flt,
		pktSeq(attrPkts...),
	)
	id, err := c.send(req)
	if err != nil {
		return nil, err
	}
	const maxEntries = 100
	var entries []Entry
	for {
		op, err := c.readMessage(id)
		if err != nil {
			return nil, err
		}
		if op.Class != classApplication {
			return nil, fmt.Errorf("unexpected LDAP response class %d", op.Class)
		}
		switch op.Tag {
		case opSearchResultEntry:
			if len(entries) >= maxEntries {
				return nil, errors.New("ldap search returned too many entries")
			}
			e, err := parseSearchEntry(op)
			if err != nil {
				return nil, err
			}
			entries = append(entries, e)
		case opSearchResultReference:
			// Ignore search referrals.
		case opSearchResultDone:
			if err := parseResult(op); err != nil {
				return entries, err
			}
			return entries, nil
		default:
			return nil, fmt.Errorf("unexpected search response tag %d", op.Tag)
		}
	}
}

func parseSearchEntry(op *Packet) (Entry, error) {
	if len(op.Children) < 2 {
		return Entry{}, errors.New("malformed SearchResultEntry")
	}
	e := Entry{
		DN:    string(op.Children[0].Value),
		Attrs: map[string][]string{},
	}
	for _, attr := range op.Children[1].Children {
		if len(attr.Children) < 2 {
			continue
		}
		name := strings.ToLower(string(attr.Children[0].Value))
		var vals []string
		for _, v := range attr.Children[1].Children {
			vals = append(vals, string(v.Value))
		}
		e.Attrs[name] = append(e.Attrs[name], vals...)
	}
	return e, nil
}

// Close sends a best-effort UnbindRequest and closes the underlying connection.
func (c *Conn) Close() error {
	if c.conn == nil {
		return nil
	}
	unbind := &Packet{Class: classApplication, Tag: opUnbindRequest}
	_, _ = c.send(unbind)
	err := c.conn.Close()
	c.conn = nil
	return err
}
