package main

import (
	"context"
	"net"
	"os"

	"github.com/egmacke/agent-workstream/internal/app"
	"github.com/egmacke/agent-workstream/internal/discovery"
	"github.com/egmacke/agent-workstream/internal/web"
)

// envNoDiscovery turns off advertising this instance on the local network.
const envNoDiscovery = "AGENT_WORKSTREAM_NO_DISCOVERY"

// startDiscovery advertises the peer listener with mDNS when it is on a
// network address, so other instances on the LAN list this one under
// Settings → Remote → Nearby. Being found grants nothing; pairing needs the
// PIN shown here.
func startDiscovery(ctx context.Context, srv *web.Server, a *app.App, addr net.Addr) {
	ta, ok := addr.(*net.TCPAddr)
	if !ok || ta.IP.IsLoopback() || os.Getenv(envNoDiscovery) != "" {
		return
	}
	r := &discovery.Responder{Log: a.Log, Info: func() discovery.Info {
		return discovery.Info{Name: a.Claude.Host(), Fingerprint: srv.Peer.Fingerprint, Version: version, Port: ta.Port, Pairing: srv.PairingOpen()}
	}}
	go func() {
		if err := r.Run(ctx); err != nil {
			a.Log.Warn("not advertising on the local network", "err", err)
		}
	}()
	a.Log.Info("advertising on the local network (mDNS)", "service", discovery.Service)
}
