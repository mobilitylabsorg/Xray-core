package tun

import (
	"testing"
	"time"

	"github.com/xtls/xray-core/common/buf"
	"github.com/xtls/xray-core/common/net"
)

// BenchmarkUDPNewSession measures what one new UDP flow costs the
// inbound while it stays open: QUIC and DNS open many short flows, and each
// one lives until the connection idle timeout.
func BenchmarkUDPNewSession(b *testing.B) {
	u := newUdpConnectionHandler(func(conn net.Conn, dest net.Destination) {}, nil)
	dst := net.UDPDestination(net.ParseAddress("1.1.1.1"), 443)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		src := net.UDPDestination(net.IPAddress([]byte{10, byte(i >> 16), byte(i >> 8), byte(i)}), net.Port(1024+i%60000))
		u.HandlePacket(src, dst, &buf.Buffer{})
	}
}

func TestPacketQueueOrderAndClose(t *testing.T) {
	q := newPacketQueue(udpQueueLimit)
	for i := 0; i < 3; i++ {
		b := buf.New()
		b.WriteByte(byte(i))
		if !q.push(b) {
			t.Fatalf("push %d rejected", i)
		}
	}
	for i := 0; i < 3; i++ {
		b, ok := q.pop()
		if !ok || b.Byte(0) != byte(i) {
			t.Fatalf("pop %d: got %v, %v", i, b, ok)
		}
		b.Release()
	}
	q.close()
	if _, ok := q.pop(); ok {
		t.Fatal("pop after close returned a packet")
	}
	if q.push(&buf.Buffer{}) {
		t.Fatal("push after close accepted")
	}
}

func TestPacketQueueLimit(t *testing.T) {
	q := newPacketQueue(udpQueueLimit)
	for i := 0; i < udpQueueLimit; i++ {
		if !q.push(&buf.Buffer{}) {
			t.Fatalf("push %d rejected below the limit", i)
		}
	}
	if q.push(&buf.Buffer{}) {
		t.Fatal("push above the limit accepted")
	}
}

func TestPacketQueueCloseUnblocksReader(t *testing.T) {
	q := newPacketQueue(udpQueueLimit)
	done := make(chan bool)
	go func() {
		_, ok := q.pop()
		done <- ok
	}()
	q.close()
	select {
	case ok := <-done:
		if ok {
			t.Fatal("blocked pop returned a packet after close")
		}
	case <-time.After(time.Second):
		t.Fatal("close did not wake the reader")
	}
}

func TestPacketQueueDropsDrainedStorage(t *testing.T) {
	q := newPacketQueue(udpQueueLimit)
	for i := 0; i < 100; i++ {
		q.push(&buf.Buffer{})
	}
	for i := 0; i < 100; i++ {
		q.pop()
	}
	if q.items != nil {
		t.Fatalf("drained queue still holds %d slots", cap(q.items))
	}
}

// A port that another socket used a moment ago: DNS and the rest do not get each other's flow, the rest is FullCone.
func TestUDPReusedPortKeepsDNSApart(t *testing.T) {
	opened := make(chan net.Destination, 8)
	u := newUdpConnectionHandler(func(_ net.Conn, dst net.Destination) { opened <- dst }, nil)
	address := func(ip string, port net.Port) net.Destination { return net.UDPDestination(net.ParseAddress(ip), port) }
	send := func(src, dst net.Destination) {
		b := buf.New()
		b.Write([]byte("x"))
		u.HandlePacket(src, dst, b)
	}
	expect := func(what string, dst net.Destination) {
		t.Helper()
		select {
		case got := <-opened:
			if got != dst {
				t.Fatalf("%s: a flow to %v instead of %v", what, got, dst)
			}
		case <-time.After(time.Second):
			t.Fatalf("%s: no flow of its own", what)
		}
	}
	dns, quic, other := address("1.1.1.1", 53), address("203.0.113.7", 443), address("203.0.113.8", 3478)

	src := address("172.19.0.1", 40000)
	send(src, quic)
	expect("first", quic)
	send(src, dns)
	expect("a query from the port of another flow", dns)

	src = address("172.19.0.1", 40001)
	send(src, dns)
	expect("first", dns)
	send(src, quic)
	expect("another flow from the port of a query", quic)

	send(src, other)
	send(src, dns)
	select {
	case got := <-opened:
		t.Fatalf("one more flow, to %v", got)
	case <-time.After(50 * time.Millisecond):
	}
	if len(u.udpConns) != 4 {
		t.Fatalf("%d flows", len(u.udpConns))
	}
	for _, conn := range u.udpConns {
		u.connectionFinished(conn)
	}
	if len(u.udpConns) != 0 {
		t.Fatalf("%d flows left", len(u.udpConns))
	}
}
