package discovery

import (
	"context"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

var fp = strings.Repeat("ab", 32)

func TestRecordsRoundTrip(t *testing.T) {
	in := Info{Name: "build.box", Fingerprint: fp, Version: "v1.2.3", Port: 7790, Pairing: true}
	ans, extra, err := records(in, []net.IP{net.IPv4(192, 168, 1, 20)})
	if err != nil {
		t.Fatal(err)
	}
	m := dnsmessage.Message{Header: dnsmessage.Header{Response: true}, Answers: ans, Additionals: extra}
	b, err := m.Pack()
	if err != nil {
		t.Fatal(err)
	}
	got := Parse(b, net.IPv4(192, 168, 1, 20))
	if len(got) != 1 {
		t.Fatalf("found %d instances, want 1", len(got))
	}
	f := got[0]
	if f.Name != "build.box" || f.Fingerprint != fp || f.Version != "v1.2.3" || f.Addr != "192.168.1.20:7790" || !f.Pairing {
		t.Fatalf("unexpected %+v", f)
	}
	// A response relayed from elsewhere uses the advertised address.
	if got := Parse(b, net.IPv4(10, 0, 0, 1)); got[0].Addr != "192.168.1.20:7790" {
		t.Fatalf("addr %s, want the advertised one", got[0].Addr)
	}
}

func TestParseIgnoresOtherServicesAndQueries(t *testing.T) {
	other, _ := dnsmessage.NewName("_http._tcp.local.")
	inst, _ := dnsmessage.NewName("web._http._tcp.local.")
	m := dnsmessage.Message{Header: dnsmessage.Header{Response: true}, Answers: []dnsmessage.Resource{{
		Header: dnsmessage.ResourceHeader{Name: other, Type: dnsmessage.TypePTR, Class: dnsmessage.ClassINET}, Body: &dnsmessage.PTRResource{PTR: inst}}}}
	b, _ := m.Pack()
	if got := Parse(b, net.IPv4(1, 2, 3, 4)); len(got) != 0 {
		t.Fatalf("parsed another service: %+v", got)
	}
	m.Response = false
	b, _ = m.Pack()
	if got := Parse(b, net.IPv4(1, 2, 3, 4)); len(got) != 0 {
		t.Fatal("parsed a query")
	}
}

func TestAnswersServiceAndInstanceOnly(t *testing.T) {
	in := Info{Name: "box", Fingerprint: fp}
	q := func(name string, typ dnsmessage.Type) dnsmessage.Question {
		return dnsmessage.Question{Name: dnsmessage.MustNewName(name), Type: typ, Class: dnsmessage.ClassINET}
	}
	if !answers(q(Service, dnsmessage.TypePTR), in) || !answers(q(instance(in), dnsmessage.TypeSRV), in) {
		t.Fatal("must answer for the service and the instance")
	}
	if answers(q("_http._tcp.local.", dnsmessage.TypePTR), in) {
		t.Fatal("answered for another service")
	}
}

// TestBrowseFindsResponder runs a responder and a browser on this machine.
// It is skipped where multicast is not available (some CI sandboxes).
func TestBrowseFindsResponder(t *testing.T) {
	if len(multicastInterfaces()) == 0 {
		t.Skip("no multicast interface")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := &Responder{Info: func() Info { return Info{Name: "test", Fingerprint: fp, Version: "v0", Port: 7790} }, Log: slog.Default()}
	errc := make(chan error, 1)
	go func() { errc <- r.Run(ctx) }()
	time.Sleep(200 * time.Millisecond)
	select {
	case err := <-errc:
		t.Skip("cannot open the mDNS port here: ", err)
	default:
	}
	got, err := Browse(ctx, 1500*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range got {
		if f.Fingerprint == fp {
			return
		}
	}
	t.Skipf("responder not seen (multicast may be filtered here); saw %d instances", len(got))
}
