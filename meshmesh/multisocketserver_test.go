package meshmesh

import (
	"net"
	"testing"
)

func newListeningTestServer(t *testing.T, m *MultiSocketServer, addr MeshNodeId) *SocketServer {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return &SocketServer{Address: addr, listener: l, listenAddress: l.Addr().String(), listnerClosed: m.listenerClosed}
}

// ShutDown removes the server from m.Servers synchronously; ShutdownServer must
// still reach every server of the node (API and OTA), not skip the shifted one.
func TestShutdownServerClosesAllServersOfNode(t *testing.T) {
	m := &MultiSocketServer{udpProxies: map[MeshNodeId]*UdpOtaProxy{}}
	api := newListeningTestServer(t, m, 0xB56EC4)
	ota := newListeningTestServer(t, m, 0xB56EC4)
	other := newListeningTestServer(t, m, 0xC0E5A8)
	defer other.listener.Close()
	m.Servers = []*SocketServer{api, ota, other}

	m.ShutdownServer(0xB56EC4)

	if !api.hasShutdown || !ota.hasShutdown {
		t.Fatalf("shutdown api=%v ota=%v, want both", api.hasShutdown, ota.hasShutdown)
	}
	if other.hasShutdown {
		t.Fatal("other node's server was shut down")
	}
	if len(m.Servers) != 1 || m.Servers[0] != other {
		t.Fatalf("servers left %d, want only the other node", len(m.Servers))
	}
	if m.serverAddressExists(0xB56EC4) {
		t.Fatal("node still has a server, it would not be recreated on rejoin")
	}
}
