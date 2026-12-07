// Package discovery finds other agent-workstream instances on the local
// network with multicast DNS service discovery (RFC 6762 and RFC 6763).
//
// An instance whose peer listener is on a network address advertises the
// service _agent-workstream._tcp.local. Its record carries the listener's
// port, the certificate fingerprint, the version, a display name and
// whether it is accepting pairing now. None of this is secret: being found
// grants nothing, and pairing still needs the PIN the other instance shows.
//
// Everything runs inside agent-workstream; no system mDNS daemon is used or
// needed. It shares port 5353 with one (such as Avahi) when one is running.
package discovery

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/dns/dnsmessage"
	"golang.org/x/net/ipv4"
)

// Service is the DNS-SD service type.
const Service = "_agent-workstream._tcp.local."

var group = &net.UDPAddr{IP: net.IPv4(224, 0, 0, 251), Port: 5353}

// Info is what an instance advertises about itself.
type Info struct {
	Name        string
	Fingerprint string
	Version     string
	Port        int
	Pairing     bool // accepting pairing now
}

// Found is an instance seen on the network.
type Found struct {
	Name        string    `json:"name"`
	Fingerprint string    `json:"fingerprint"`
	Version     string    `json:"version,omitempty"`
	Addr        string    `json:"addr"` // host:port of its peer listener
	Pairing     bool      `json:"pairing"`
	Seen        time.Time `json:"seen"`
}

const ttl = 120

// instance is the DNS-SD instance name: a readable label, made unique by a
// prefix of the fingerprint.
func instance(in Info) string {
	n := strings.Map(func(r rune) rune {
		if r == '.' || r < ' ' || r == '\\' {
			return '-'
		}
		return r
	}, in.Name)
	if len(n) > 40 {
		n = n[:40]
	}
	if n == "" {
		n = "agent-workstream"
	}
	return n + " " + short(in.Fingerprint) + "." + Service
}

func short(fp string) string {
	if len(fp) > 8 {
		return fp[:8]
	}
	return fp
}

func hostName(in Info) string { return "aw-" + short(in.Fingerprint) + ".local." }

// records builds the answer (PTR) and the additional records (SRV, TXT, A)
// that describe this instance.
func records(in Info, addrs []net.IP) (answer []dnsmessage.Resource, extra []dnsmessage.Resource, err error) {
	svc, err := dnsmessage.NewName(Service)
	if err != nil {
		return nil, nil, err
	}
	inst, err := dnsmessage.NewName(instance(in))
	if err != nil {
		return nil, nil, err
	}
	host, err := dnsmessage.NewName(hostName(in))
	if err != nil {
		return nil, nil, err
	}
	// Records only this instance owns carry the cache-flush bit.
	const flush = dnsmessage.Class(0x8000) | dnsmessage.ClassINET
	pairing := "0"
	if in.Pairing {
		pairing = "1"
	}
	answer = []dnsmessage.Resource{{Header: dnsmessage.ResourceHeader{Name: svc, Type: dnsmessage.TypePTR, Class: dnsmessage.ClassINET, TTL: ttl},
		Body: &dnsmessage.PTRResource{PTR: inst}}}
	extra = []dnsmessage.Resource{
		{Header: dnsmessage.ResourceHeader{Name: inst, Type: dnsmessage.TypeSRV, Class: flush, TTL: ttl},
			Body: &dnsmessage.SRVResource{Port: uint16(in.Port), Target: host}},
		{Header: dnsmessage.ResourceHeader{Name: inst, Type: dnsmessage.TypeTXT, Class: flush, TTL: ttl},
			Body: &dnsmessage.TXTResource{TXT: []string{"txtvers=1", "name=" + in.Name, "fp=" + in.Fingerprint, "v=" + in.Version, "pair=" + pairing}}},
	}
	for _, ip := range addrs {
		if v4 := ip.To4(); v4 != nil {
			extra = append(extra, dnsmessage.Resource{Header: dnsmessage.ResourceHeader{Name: host, Type: dnsmessage.TypeA, Class: flush, TTL: ttl},
				Body: &dnsmessage.AResource{A: [4]byte(v4)}})
		}
	}
	return answer, extra, nil
}

// answers reports whether a query asks for this service or this instance.
func answers(q dnsmessage.Question, in Info) bool {
	name := strings.ToLower(q.Name.String())
	switch q.Type {
	case dnsmessage.TypePTR, dnsmessage.TypeALL:
		if name == Service {
			return true
		}
	}
	return name == strings.ToLower(instance(in))
}

// Responder answers queries for this instance and announces it when it
// starts and whenever what it advertises changes.
type Responder struct {
	Info func() Info // read on every answer, so the pairing flag is current
	Log  *slog.Logger
}

// Run serves until ctx ends. It returns an error only when the multicast
// socket cannot be opened.
func (r *Responder) Run(ctx context.Context) error {
	conn, err := net.ListenMulticastUDP("udp4", nil, group)
	if err != nil {
		return fmt.Errorf("mDNS: %w", err)
	}
	pc := ipv4.NewPacketConn(conn)
	for _, ifi := range multicastInterfaces() {
		_ = pc.JoinGroup(&ifi, &net.UDPAddr{IP: group.IP})
	}
	_ = pc.SetMulticastLoopback(true)
	go func() { <-ctx.Done(); _ = conn.Close() }()

	send := func(to *net.UDPAddr, id uint16, qs []dnsmessage.Question) {
		ans, extra, err := records(r.Info(), localAddrs())
		if err != nil {
			r.Log.Debug("mDNS records", "err", err)
			return
		}
		m := dnsmessage.Message{Header: dnsmessage.Header{ID: id, Response: true, Authoritative: true}, Questions: qs, Answers: ans, Additionals: extra}
		b, err := m.Pack()
		if err != nil {
			r.Log.Debug("mDNS pack", "err", err)
			return
		}
		if to == group {
			r.multicast(pc, b)
			return
		}
		_, _ = conn.WriteToUDP(b, to)
	}
	// Announce, and again whenever the advertised details change.
	go func() {
		last := r.Info()
		send(group, 0, nil)
		t := time.NewTicker(2 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if now := r.Info(); now != last {
					last = now
					send(group, 0, nil)
				}
			}
		}
	}()

	buf := make([]byte, 9000)
	for {
		n, from, err := conn.ReadFromUDP(buf)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			continue
		}
		var m dnsmessage.Message
		if m.Unpack(buf[:n]) != nil || m.Response {
			continue
		}
		in := r.Info()
		if !slices.ContainsFunc(m.Questions, func(q dnsmessage.Question) bool { return answers(q, in) }) {
			continue
		}
		if from.Port != group.Port {
			// A one-shot query from an ordinary socket: answer it directly,
			// echoing its id and question (RFC 6762 section 6.7).
			send(from, m.ID, m.Questions)
		} else {
			send(group, 0, nil)
		}
	}
}

// multicast sends b on every multicast interface.
func (r *Responder) multicast(pc *ipv4.PacketConn, b []byte) {
	ifs := multicastInterfaces()
	if len(ifs) == 0 {
		_, _ = pc.WriteTo(b, nil, group)
		return
	}
	for _, ifi := range ifs {
		_ = pc.SetMulticastInterface(&ifi)
		_, _ = pc.WriteTo(b, nil, group)
	}
}

// Browse asks the network for instances and collects answers for wait.
func Browse(ctx context.Context, wait time.Duration) ([]Found, error) {
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{})
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	svc, _ := dnsmessage.NewName(Service)
	q := dnsmessage.Message{Header: dnsmessage.Header{ID: 0}, Questions: []dnsmessage.Question{{Name: svc, Type: dnsmessage.TypePTR, Class: dnsmessage.ClassINET}}}
	b, err := q.Pack()
	if err != nil {
		return nil, err
	}
	pc := ipv4.NewPacketConn(conn)
	_ = pc.SetMulticastLoopback(true)
	ifs := multicastInterfaces()
	ask := func() {
		if len(ifs) == 0 {
			_, _ = conn.WriteToUDP(b, group)
		}
		for _, ifi := range ifs {
			_ = pc.SetMulticastInterface(&ifi)
			_, _ = pc.WriteTo(b, nil, group)
		}
	}
	ask()
	deadline := time.Now().Add(wait)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	// Ask once more halfway, in case the first query was lost.
	again := time.AfterFunc(wait/2, ask)
	defer again.Stop()
	_ = conn.SetReadDeadline(deadline)
	found := map[string]Found{}
	buf := make([]byte, 9000)
	for {
		n, from, err := conn.ReadFromUDP(buf)
		if err != nil {
			break
		}
		for _, f := range Parse(buf[:n], from.IP) {
			found[f.Fingerprint] = f
		}
	}
	out := make([]Found, 0, len(found))
	for _, f := range found {
		out = append(out, f)
	}
	slices.SortFunc(out, func(a, b Found) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

// Parse reads the instances described in one mDNS response. src is the
// address the response came from; it is used as the instance's address
// when it is one the instance advertises, since it is known to be reachable.
func Parse(b []byte, src net.IP) []Found {
	var m dnsmessage.Message
	if m.Unpack(b) != nil || !m.Response {
		return nil
	}
	all := append(append(m.Answers, m.Authorities...), m.Additionals...)
	type inst struct {
		port   int
		target string
		txt    map[string]string
	}
	insts := map[string]*inst{}
	get := func(n string) *inst {
		n = strings.ToLower(n)
		if insts[n] == nil {
			insts[n] = &inst{txt: map[string]string{}}
		}
		return insts[n]
	}
	hosts := map[string][]net.IP{}
	var names []string
	for _, rr := range all {
		name := rr.Header.Name.String()
		switch body := rr.Body.(type) {
		case *dnsmessage.PTRResource:
			if strings.EqualFold(name, Service) {
				names = append(names, strings.ToLower(body.PTR.String()))
			}
		case *dnsmessage.SRVResource:
			i := get(name)
			i.port, i.target = int(body.Port), strings.ToLower(body.Target.String())
		case *dnsmessage.TXTResource:
			i := get(name)
			for _, kv := range body.TXT {
				if k, v, ok := strings.Cut(kv, "="); ok {
					i.txt[k] = v
				}
			}
		case *dnsmessage.AResource:
			h := strings.ToLower(name)
			hosts[h] = append(hosts[h], net.IP(body.A[:]))
		}
	}
	var out []Found
	for _, n := range names {
		i := insts[n]
		if i == nil || i.port == 0 || len(i.txt["fp"]) != 64 {
			continue
		}
		ip := src
		if ips := hosts[i.target]; len(ips) > 0 && (src == nil || !slices.ContainsFunc(ips, src.Equal)) {
			ip = ips[0]
		}
		if ip == nil {
			continue
		}
		name := i.txt["name"]
		if name == "" {
			name, _, _ = strings.Cut(n, ".")
		}
		out = append(out, Found{Name: name, Fingerprint: strings.ToLower(i.txt["fp"]), Version: i.txt["v"],
			Addr: net.JoinHostPort(ip.String(), strconv.Itoa(i.port)), Pairing: i.txt["pair"] == "1", Seen: time.Now()})
	}
	return out
}

func multicastInterfaces() []net.Interface {
	ifs, _ := net.Interfaces()
	var out []net.Interface
	for _, ifi := range ifs {
		if ifi.Flags&net.FlagUp != 0 && ifi.Flags&net.FlagMulticast != 0 && ifi.Flags&net.FlagLoopback == 0 {
			out = append(out, ifi)
		}
	}
	return out
}

func localAddrs() []net.IP {
	var out []net.IP
	for _, ifi := range multicastInterfaces() {
		addrs, _ := ifi.Addrs()
		for _, a := range addrs {
			if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil && !n.IP.IsLoopback() {
				out = append(out, n.IP.To4())
			}
		}
	}
	return out
}
