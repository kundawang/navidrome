package ldapauth

import (
	"context"
	"net"
	"slices"
	"sync"
	"time"

	ber "github.com/go-asn1-ber/asn1-ber"
	. "github.com/onsi/gomega"
)

// LDAP application-level tags (RFC 4511 §4.1.1, ProtocolOp).
const (
	appBindRequest      = 0
	appBindResponse     = 1
	appUnbindRequest    = 2
	appSearchRequest    = 3
	appSearchResult     = 4
	appSearchResultDone = 5
)

// Filter tags (RFC 4511 §4.5.1).
const (
	filterAnd           = 0
	filterEqualityMatch = 3
)

// fakeEntry is one directory user, including the attributes the fake search returns.
type fakeEntry struct {
	dn         string
	attributes map[string][]string
	// disabled makes the user's bind fail with invalidCredentials, like a deactivated account.
	disabled bool
}

// fakeLDAP is a minimal in-process LDAP server speaking just enough RFC 4511 for the
// authenticator tests: simple bind, subtree search with (uid=...)/(&...) filters, and unbind.
type fakeLDAP struct {
	listener net.Listener
	mu       sync.Mutex
	entries  []fakeEntry
	bindDN   string
	bindPW   string
	// hang makes every connection accept but never reply, exercising the client timeout.
	hang bool
}

func newFakeLDAP(ctx context.Context, bindDN, bindPW string, entries []fakeEntry) (*fakeLDAP, error) {
	lc := net.ListenConfig{}
	l, err := lc.Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	f := &fakeLDAP{listener: l, entries: entries, bindDN: bindDN, bindPW: bindPW}
	go f.serve()
	return f, nil
}

// startFakeLDAP is the Gomega-asserting constructor specs use.
func startFakeLDAP(ctx context.Context, entries []fakeEntry) *fakeLDAP {
	server, err := newFakeLDAP(ctx, serviceDN, servicePW, entries)
	ExpectWithOffset(1, err).ToNot(HaveOccurred())
	return server
}

func (f *fakeLDAP) url() string { return "ldap://" + f.listener.Addr().String() }

func (f *fakeLDAP) close() { _ = f.listener.Close() }

// setEntries swaps the directory contents, e.g. to simulate a rename between two logins.
func (f *fakeLDAP) setEntries(entries []fakeEntry) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.entries = entries
}

func (f *fakeLDAP) serve() {
	for {
		conn, err := f.listener.Accept()
		if err != nil {
			return
		}
		go f.handle(conn)
	}
}

func (f *fakeLDAP) handle(conn net.Conn) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
	for {
		packet, err := ber.ReadPacket(conn)
		if err != nil {
			return
		}
		if len(packet.Children) < 2 {
			return
		}
		messageID, ok := packet.Children[0].Value.(int64)
		if !ok {
			return
		}
		protoOp := packet.Children[1]
		// ber.Tag is a third-party enum; the fake server only implements the protocol ops it needs.
		switch int(protoOp.Tag) {
		case appUnbindRequest:
			return
		case appBindRequest:
			if f.hang {
				time.Sleep(2 * time.Second)
				return
			}
			f.handleBind(conn, messageID, protoOp)
		case appSearchRequest:
			if f.hang {
				time.Sleep(2 * time.Second)
				return
			}
			f.handleSearch(conn, messageID, protoOp)
		default:
			return
		}
	}
}

func (f *fakeLDAP) handleBind(conn net.Conn, messageID int64, req *ber.Packet) {
	// BindRequest ::= [APPLICATION 0] SEQUENCE { version, name LDAPDN,
	// authentication CHOICE { simple [0] OCTET STRING } }
	dn, _ := req.Children[1].Value.(string)
	password := packetString(req.Children[2])
	code := resultCodeSuccess
	if dn == f.bindDN {
		if password != f.bindPW {
			code = resultCodeInvalidCredentials
		}
	} else {
		code = f.userBindCode(dn, password)
	}
	_, _ = conn.Write(bindResponsePacket(messageID, code))
}

func (f *fakeLDAP) userBindCode(dn, password string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, e := range f.entries {
		if e.dn != dn {
			continue
		}
		if e.disabled || password != "password" {
			return resultCodeInvalidCredentials
		}
		return resultCodeSuccess
	}
	return resultCodeInvalidCredentials
}

func (f *fakeLDAP) handleSearch(conn net.Conn, messageID int64, req *ber.Packet) {
	// SearchRequest children: baseObject[0], scope[1], deref[2], sizeLimit[3], timeLimit[4],
	// typesOnly[5], filter[6], attributes[7].
	filter := req.Children[6]
	attrs := req.Children[7]
	wanted := map[string]bool{}
	for _, a := range attrs.Children {
		if name := packetString(a); name != "" {
			wanted[name] = true
		}
	}

	f.mu.Lock()
	matched := make([]fakeEntry, 0, 1)
	for _, e := range f.entries {
		if filterMatches(filter, e) {
			matched = append(matched, e)
		}
	}
	f.mu.Unlock()

	for _, e := range matched {
		_, _ = conn.Write(searchEntryPacket(messageID, e, wanted))
	}
	_, _ = conn.Write(searchDonePacket(messageID, resultCodeSuccess))
}

// filterMatches supports exactly the shapes the production code emits: a single equalityMatch or
// an AND of equalityMatch filters. Anything else matches nothing, which fails the test loudly.
func filterMatches(filter *ber.Packet, e fakeEntry) bool {
	// ber.Tag is a third-party enum; the fake filter evaluator only needs AND and equality.
	switch int(filter.Tag) {
	case filterEqualityMatch:
		attr := packetString(filter.Children[0])
		value := packetString(filter.Children[1])
		return entryHasValue(e, attr, value)
	case filterAnd:
		for _, child := range filter.Children {
			if !filterMatches(child, e) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func entryHasValue(e fakeEntry, attr, value string) bool {
	return slices.Contains(e.attributes[attr], value)
}

// packetString reads an OCTET STRING wherever the decoder stored it: Value for universal-class
// strings, Data for context- or application-class primitives.
func packetString(p *ber.Packet) string {
	if s, ok := p.Value.(string); ok {
		return s
	}
	if p.Data != nil {
		return p.Data.String()
	}
	return string(p.ByteValue)
}

const (
	resultCodeSuccess            = 0
	resultCodeInvalidCredentials = 49
)

func envelope(messageID int64, protoOp *ber.Packet) []byte {
	env := ber.NewSequence("LDAPMessage")
	env.AppendChild(ber.NewInteger(ber.ClassUniversal, ber.TypePrimitive, ber.TagInteger, messageID, "messageID"))
	env.AppendChild(protoOp)
	return env.Bytes()
}

func bindResponsePacket(messageID int64, code int) []byte {
	res := ber.Encode(ber.ClassApplication, ber.TypeConstructed, appBindResponse, nil, "BindResponse")
	res.AppendChild(ber.NewInteger(ber.ClassUniversal, ber.TypePrimitive, ber.TagEnumerated, int64(code), "resultCode"))
	res.AppendChild(ber.NewString(ber.ClassUniversal, ber.TypePrimitive, ber.TagOctetString, "", "matchedDN"))
	res.AppendChild(ber.NewString(ber.ClassUniversal, ber.TypePrimitive, ber.TagOctetString, "", "diagnosticMessage"))
	return envelope(messageID, res)
}

func searchEntryPacket(messageID int64, e fakeEntry, wanted map[string]bool) []byte {
	entry := ber.Encode(ber.ClassApplication, ber.TypeConstructed, appSearchResult, nil, "SearchResultEntry")
	entry.AppendChild(ber.NewString(ber.ClassUniversal, ber.TypePrimitive, ber.TagOctetString, e.dn, "objectName"))
	attrs := ber.NewSequence("attributes")
	for name, values := range e.attributes {
		if len(wanted) > 0 && !wanted[name] {
			continue
		}
		attr := ber.NewSequence("PartialAttributeList")
		attr.AppendChild(ber.NewString(ber.ClassUniversal, ber.TypePrimitive, ber.TagOctetString, name, "type"))
		vals := ber.Encode(ber.ClassUniversal, ber.TypeConstructed, ber.TagSet, nil, "vals")
		for _, v := range values {
			vals.AppendChild(ber.NewString(ber.ClassUniversal, ber.TypePrimitive, ber.TagOctetString, v, "value"))
		}
		attr.AppendChild(vals)
		attrs.AppendChild(attr)
	}
	entry.AppendChild(attrs)
	return envelope(messageID, entry)
}

func searchDonePacket(messageID int64, code int) []byte {
	done := ber.Encode(ber.ClassApplication, ber.TypeConstructed, appSearchResultDone, nil, "SearchResultDone")
	done.AppendChild(ber.NewInteger(ber.ClassUniversal, ber.TypePrimitive, ber.TagEnumerated, int64(code), "resultCode"))
	done.AppendChild(ber.NewString(ber.ClassUniversal, ber.TypePrimitive, ber.TagOctetString, "", "matchedDN"))
	done.AppendChild(ber.NewString(ber.ClassUniversal, ber.TypePrimitive, ber.TagOctetString, "", "diagnosticMessage"))
	return envelope(messageID, done)
}
