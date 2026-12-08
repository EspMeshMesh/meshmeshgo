package meshmesh

import (
	"sync"

	"github.com/charmbracelet/log"
	"golang.org/x/exp/slices"
	"leguru.net/m/v2/graph"
	"leguru.net/m/v2/logger"
	"leguru.net/m/v2/utils"
)

func (m *MultiSocketServer) Stats() *EspApiStats {
	return m.espApiStats
}

func (m *MultiSocketServer) PrintStats() {
	m.espApiStats.PrintStats()
}

func (m *MultiSocketServer) ShutdownServer(addr MeshNodeId) {
	m.closeUdpOtaProxy(addr)
	// ShutDown removes the server from m.Servers through listenerClosed, so
	// collect first: ranging over the slice while it shrinks skipped the OTA
	// server, which then blocked the node's servers from being recreated.
	toClose := make([]*SocketServer, 0, 2)
	for _, server := range m.Servers {
		if server.Address == addr {
			toClose = append(toClose, server)
		}
	}
	for _, server := range toClose {
		server.ShutDown()
	}
}

func (m *MultiSocketServer) StarPathProtocol(starpath *StarPath) {
	m.starPathNetwork = starpath.network
	m.starPathNetwork.AddNetworkChangedCallback(m.networkChanged)
	m.networkChanged(m.starPathNetwork, false)
}

func (m *MultiSocketServer) serverAddressExists(nodeId MeshNodeId) bool {
	for _, server := range m.Servers {
		if server.Address == nodeId {
			return true
		}
	}
	return false
}

func (m *MultiSocketServer) listenerClosed(server *SocketServer) {
	idx := slices.Index(m.Servers, server)
	if idx >= 0 {
		m.Servers = append(m.Servers[:idx], m.Servers[idx+1:]...)
	}
	logger.WithFields(logger.Fields{"server": utils.FmtNodeId(int64(server.Address))}).Debug("MultiSocketServer.listenerClosed: removing server")
}

func (m *MultiSocketServer) createApiAndOtaServers(nodeId MeshNodeId, network *graph.Network) {
	configApi := m.config
	configApi.RemotePort = fixedApiRemotePort

	server, err := NewSocketServer(m.serialProxy, network, nodeId, &configApi, m.listenerClosed)
	if err != nil {
		log.Error(err)
	} else {
		m.Servers = append(m.Servers, server)
	}

	configOta := m.config
	configOta.BindPort = fixedOtaRemotePort
	configOta.RemotePort = fixedOtaRemotePort
	serverOta, err := NewSocketServer(m.serialProxy, network, nodeId, &configOta, m.listenerClosed)
	if err != nil {
		log.Error(err)
	} else {
		m.Servers = append(m.Servers, serverOta)
		m.startUdpOtaProxy(nodeId, serverOta.GetListenAddress(), network)
	}
}

// startUdpOtaProxy listens for the ESPHome OTA UDP data phase next to the TCP OTA server.
func (m *MultiSocketServer) startUdpOtaProxy(nodeId MeshNodeId, listenAddress string, network *graph.Network) {
	if NormalizeOtaUdpMode(m.config.OtaUdpMode) == OtaUdpModeOff || m.serialProxy == nil {
		return
	}
	m.closeUdpOtaProxy(nodeId)
	guard := otaUdpGuardMs(m.config.OtaUdpGuardMs, m.serialProxy.IsEsp8266())
	sender := &serialMultipathSender{serial: m.serialProxy.serial, guardMs: guard}
	proxy, err := NewUdpOtaProxy(nodeId, listenAddress, sender, meshPathFn(network))
	if err != nil {
		logger.WithFields(logger.Fields{"node": utils.FmtNodeId(int64(nodeId)), "err": err}).Error("Can't start the OTA UDP proxy")
		return
	}
	m.udpProxiesLock.Lock()
	m.udpProxies[nodeId] = proxy
	m.udpProxiesLock.Unlock()
}

func (m *MultiSocketServer) closeUdpOtaProxy(nodeId MeshNodeId) {
	m.udpProxiesLock.Lock()
	proxy, ok := m.udpProxies[nodeId]
	delete(m.udpProxies, nodeId)
	m.udpProxiesLock.Unlock()
	if ok {
		proxy.Close()
	}
}

// handleMultipathRecv dispatches CMD_MULTIPATH_RECV frames to the node's OTA UDP proxy.
func (m *MultiSocketServer) handleMultipathRecv(data any) {
	r, ok := data.(MultiPathRecvApiReply)
	if !ok {
		return
	}
	if r.Port != meshOtaUdpPort {
		logger.WithFields(logger.Fields{"from": utils.FmtNodeId(int64(r.Source)), "port": r.Port}).Debug("multipath recv on unhandled port")
		return
	}
	m.udpProxiesLock.Lock()
	proxy := m.udpProxies[r.Source]
	m.udpProxiesLock.Unlock()
	if proxy == nil {
		logger.WithFields(logger.Fields{"from": utils.FmtNodeId(int64(r.Source))}).Debug("OTA UDP reply for a node without proxy")
		return
	}
	proxy.HandleMeshReply(&r)
}

func (m *MultiSocketServer) networkChanged(network *graph.Network, noBackup bool) {
	logger.WithFields(logger.Fields{"network": network.NetworkId()}).Info("MultiSocketServer.networkChanged")
	nodes := network.Nodes()
	for nodes.Next() {
		node := nodes.Node().(graph.NodeDevice)
		wantServer := node.Device().InUse() && !network.IsLocalDevice(node) && !node.Device().DeepSleep()
		hasServer := m.serverAddressExists(MeshNodeId(node.ID()))
		//logger.WithFields(logger.Fields{"node": node.Device().Name(), "wantServer": wantServer, "hasServer": hasServer}).Info("MultiSocketServer.networkChanged")

		if wantServer && !hasServer {
			logger.WithFields(logger.Fields{"nodeId": utils.FmtNodeId(int64(node.ID())), "network": network.NetworkId()}).Debug("MultiSocketServer.networkChanged: adding new node server")
			m.createApiAndOtaServers(MeshNodeId(node.ID()), network)
		} else if !wantServer && hasServer {
			logger.WithFields(logger.Fields{"nodeId": utils.FmtNodeId(int64(node.ID())), "network": network.NetworkId()}).Debug("MultiSocketServer.networkChanged: removing node server")
			m.ShutdownServer(MeshNodeId(node.ID()))
		}
	}

	oldnodes := make([]MeshNodeId, 0)
	for _, server := range m.Servers {
		addr := server.Address
		if m.mainNetwork.Node(int64(addr)) == nil && m.starPathNetwork.Node(int64(addr)) == nil {
			oldnodes = append(oldnodes, addr)
		}
	}
	for _, addr := range oldnodes {
		m.ShutdownServer(addr)
	}
}

type ServerApiConfig struct {
	// OtaUdpMode: force (default), auto or off. See udpotaproxy.go.
	OtaUdpMode string
	// OtaUdpGuardMs: serial guard time after each OTA UDP datagram, 0 = 5 ms ESP32 / 20 ms ESP8266 coordinator.
	OtaUdpGuardMs   int
	BindAddress     string
	BindPort        int
	RemotePort      int
	BasePortOffset  int
	SizeOfPortsPool int
}

type MultiSocketServer struct {
	espApiStats     *EspApiStats
	serialProxy     *ConnectedPath2Serial
	starPathNetwork *graph.Network
	mainNetwork     *graph.Network
	config          ServerApiConfig
	Servers         []*SocketServer
	udpProxies      map[MeshNodeId]*UdpOtaProxy
	udpProxiesLock  sync.Mutex
}

func NewMultiSocketServer(serialProxy *ConnectedPath2Serial, config ServerApiConfig) *MultiSocketServer {
	_allStats = NewEspApiStats()
	config.OtaUdpMode = NormalizeOtaUdpMode(config.OtaUdpMode)
	multisrv := &MultiSocketServer{serialProxy: serialProxy, espApiStats: _allStats, config: config, udpProxies: map[MeshNodeId]*UdpOtaProxy{}}
	serialProxy.ClearConnections()
	if config.OtaUdpMode != OtaUdpModeOff {
		serialProxy.serial.AddFrameReceivedCallback(multipathRecvApiReply, 0, multisrv.handleMultipathRecv)
	}
	logger.WithFields(logger.Fields{"mode": config.OtaUdpMode, "guardMs": otaUdpGuardMs(config.OtaUdpGuardMs, serialProxy.IsEsp8266())}).Info("ESPHome OTA UDP data phase")

	multisrv.mainNetwork = graph.GetMainNetwork()
	multisrv.mainNetwork.AddNetworkChangedCallback(multisrv.networkChanged)
	multisrv.networkChanged(multisrv.mainNetwork, false)
	return multisrv
}
