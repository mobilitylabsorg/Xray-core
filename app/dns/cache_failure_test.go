package dns

import (
	"context"
	"testing"
	"time"

	"github.com/xtls/xray-core/common/net"
	dns_feature "github.com/xtls/xray-core/features/dns"
	"golang.org/x/net/dns/dnsmessage"
)

// rcodeServer answers every query with the next of its rcodes, at once.
type rcodeServer struct {
	cache  *CacheController
	rcodes []dnsmessage.RCode
	asked  int
}

func (s *rcodeServer) getCacheController() *CacheController { return s.cache }

func (s *rcodeServer) sendQuery(_ context.Context, _ chan<- error, fqdn string, _ dns_feature.IPOption) {
	rcode := s.rcodes[min(s.asked, len(s.rcodes)-1)]
	s.asked++
	rep := &IPRecord{RCode: rcode, Expire: time.Now().Add(dns_feature.DefaultTTL * time.Second)}
	if rcode == dnsmessage.RCodeSuccess {
		rep.IP = []net.IP{{10, 8, 0, 31}}
	}
	go s.cache.updateRecord(&dnsRequest{reqType: dnsmessage.TypeA, domain: fqdn, start: time.Now()}, rep)
}

func TestFailureIsNotCached(t *testing.T) {
	ask := func(s *rcodeServer) ([]net.IP, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		ips, _, err := queryIP(ctx, s, "site.corp.test", dns_feature.IPOption{IPv4Enable: true})
		return ips, err
	}
	for _, rcode := range []dnsmessage.RCode{dnsmessage.RCodeServerFailure, dnsmessage.RCodeRefused} {
		s := &rcodeServer{cache: NewCacheController("test", false, false, 0), rcodes: []dnsmessage.RCode{rcode, dnsmessage.RCodeSuccess}}
		if _, err := ask(s); dns_feature.RCodeFromError(err) != uint16(rcode) {
			t.Fatalf("the waiting query must get %v, got %v", rcode, err)
		}
		if ips, err := ask(s); err != nil || len(ips) != 1 {
			t.Fatalf("after %v the server must be asked again: %v %v", rcode, ips, err)
		}
	}
	// That a name does not exist is an answer, and stays.
	s := &rcodeServer{cache: NewCacheController("test", false, false, 0), rcodes: []dnsmessage.RCode{dnsmessage.RCodeNameError, dnsmessage.RCodeSuccess}}
	for range 2 {
		if _, err := ask(s); dns_feature.RCodeFromError(err) != uint16(dnsmessage.RCodeNameError) {
			t.Fatalf("expected NXDOMAIN, got %v", err)
		}
	}
	if s.asked != 1 {
		t.Fatalf("NXDOMAIN was asked for %d times", s.asked)
	}
}
