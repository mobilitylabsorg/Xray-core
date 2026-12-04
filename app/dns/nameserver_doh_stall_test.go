package dns_test

import (
	"context"
	"io"
	stdnet "net"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"testing"
	"time"

	. "github.com/xtls/xray-core/app/dns"
	"github.com/xtls/xray-core/common/net"
	dns_feature "github.com/xtls/xray-core/features/dns"
	"golang.org/x/net/dns/dnsmessage"
	"golang.org/x/net/http2"
)

// stallConn stops reading once frozen: the server never sees another
// request on it, as when a NAT forgets a connection without a RST.
type stallConn struct {
	stdnet.Conn
	frozen chan struct{}
	closed chan struct{}
}

func (c *stallConn) Read(b []byte) (int, error) {
	select {
	case <-c.frozen:
		<-c.closed
		return 0, io.EOF
	default:
	}
	return c.Conn.Read(b)
}

// stallServer is an h2c DoH server whose connections can be frozen.
type stallServer struct {
	listener stdnet.Listener
	mu       sync.Mutex
	conns    []*stallConn
	accepted int
	done     chan struct{}
}

func newStallServer(t *testing.T) *stallServer {
	listener, err := stdnet.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &stallServer{listener: listener, done: make(chan struct{})}
	h2 := &http2.Server{}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			sc := &stallConn{Conn: conn, frozen: make(chan struct{}), closed: s.done}
			s.mu.Lock()
			s.conns = append(s.conns, sc)
			s.accepted++
			s.mu.Unlock()
			go h2.ServeConn(sc, &http2.ServeConnOpts{Handler: http.HandlerFunc(answer)})
		}
	}()
	t.Cleanup(func() {
		close(s.done)
		listener.Close()
	})
	return s
}

// freeze stalls every connection open now; new ones are served.
func (s *stallServer) freeze() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, conn := range s.conns {
		close(conn.frozen)
	}
	s.conns = nil
}

func (s *stallServer) acceptedConns() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.accepted
}

// answer gives 10.0.0.1 to every A question.
func answer(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var query dnsmessage.Message
	if err := query.Unpack(body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	reply := dnsmessage.Message{
		Header:    dnsmessage.Header{ID: query.ID, Response: true, RecursionAvailable: true},
		Questions: query.Questions,
	}
	for _, q := range query.Questions {
		if q.Type == dnsmessage.TypeA {
			reply.Answers = append(reply.Answers, dnsmessage.Resource{
				Header: dnsmessage.ResourceHeader{Name: q.Name, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET, TTL: 60},
				Body:   &dnsmessage.AResource{A: [4]byte{10, 0, 0, 1}},
			})
		}
	}
	packed, err := reply.Pack()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/dns-message")
	w.Write(packed)
}

func lookup(s *DoHNameServer, domain string, timeout time.Duration) ([]net.IP, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	ips, _, err := s.QueryIP(ctx, domain, dns_feature.IPOption{IPv4Enable: true})
	return ips, err
}

// A connection that stops answering costs one query, not every query until
// the HTTP/2 ping gives up on it.
func TestDOHNameServerRecoversFromStalledConn(t *testing.T) {
	server := newStallServer(t)
	port := server.listener.Addr().(*stdnet.TCPAddr).Port
	u, err := url.Parse("https+local://127.0.0.1:" + strconv.Itoa(port) + "/dns-query")
	if err != nil {
		t.Fatal(err)
	}
	// h2c: the test server speaks HTTP/2 without TLS. Caching off, so that
	// every lookup reaches the server.
	s := NewDoHNameServer(u, nil, true, true, false, 0, net.IP(nil))

	if ips, err := lookup(s, "one.example", 2*time.Second); err != nil || len(ips) == 0 {
		t.Fatalf("first lookup: %v %v", ips, err)
	}
	if got := server.acceptedConns(); got != 1 {
		t.Fatalf("connections after the first lookup: %d, want 1", got)
	}

	server.freeze()
	if _, err := lookup(s, "two.example", 500*time.Millisecond); err == nil {
		t.Fatal("a lookup over the stalled connection succeeded")
	}

	ips, err := lookup(s, "three.example", 2*time.Second)
	if err != nil || len(ips) == 0 {
		t.Fatalf("lookup after the stall: %v %v", ips, err)
	}
	if got := server.acceptedConns(); got != 2 {
		t.Fatalf("connections after the stall: %d, want 2 (a fresh one)", got)
	}
}
