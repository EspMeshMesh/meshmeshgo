package meshmesh

import (
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"leguru.net/m/v2/graph"
	"leguru.net/m/v2/logger"
	"leguru.net/m/v2/utils"
)

// ESPHome (>= 2026.11) OTA UDP data phase over the mesh.
//
// espota2 keeps the TCP handshake on the node's virtual IP (connectpath tunnel)
// and then sends its UDP datagrams to the same IP:port. The proxy listens on
// that UDP address and forwards each datagram unchanged as one multipath frame
// (CMD_MULTIPATH_SEND) to mesh port 0xA7 of the node; the device answers over
// multipath, the coordinator hands the answer to the host as CMD_MULTIPATH_RECV
// (0x77) and the proxy writes it back to the latest espota2 client. Reliability,
// ordering and windowing are ESPHome's own.

const (
	meshOtaUdpPort       uint16 = 0xA7
	maxOtaUdpDatagram           = 1232 // UDP_HEADER_SIZE 9 + UDP_MAX_PAYLOAD 1223
	otaUdpMaxQueued             = 8    // datagrams waiting for the serial writer
	otaUdpGuardEsp32Ms          = 5
	otaUdpGuardEsp8266Ms        = 20
)

// OtaUdpMode selects how meshmeshgo handles the ESPHome OTA UDP data phase.
const (
	OtaUdpModeForce = "force" // UDP proxy on, and hold the first TCP reply so espota2 picks UDP
	OtaUdpModeAuto  = "auto"  // UDP proxy on, espota2 decides by itself
	OtaUdpModeOff   = "off"   // no UDP proxy: espota2 falls back to TCP
)

// otaFirstReplyHold makes espota2 measure a plaintext exchange slower than its
// UDP_SLOW_EXCHANGE (0.75 s), which is what makes it ask for the UDP data phase.
const otaFirstReplyHold = 800 * time.Millisecond

// NormalizeOtaUdpMode returns a valid mode, defaulting to force.
func NormalizeOtaUdpMode(mode string) string {
	switch mode {
	case OtaUdpModeForce, OtaUdpModeAuto, OtaUdpModeOff:
		return mode
	case "":
		return OtaUdpModeForce
	default:
		logger.WithFields(logger.Fields{"mode": mode}).Warn("unknown OtaUdpMode, using force")
		return OtaUdpModeForce
	}
}

// MultipathSender queues one multipath frame for the coordinator. onWritten is
// called once the frame has been written to the serial port.
type MultipathSender interface {
	SendMultipath(target MeshNodeId, port uint16, path []uint32, payload []byte, onWritten func()) error
}

// serialMultipathSender sends fire-and-forget CMD_MULTIPATH_SEND frames with a short guard time.
type serialMultipathSender struct {
	serial  *SerialConnection
	guardMs int
}

func (s *serialMultipathSender) SendMultipath(target MeshNodeId, port uint16, path []uint32, payload []byte, onWritten func()) error {
	if s.serial == nil || !s.serial.IsConnected() {
		return errors.New("serial is not open")
	}
	req := MultiPathRequest{Id: multipathRequest, Target: target, Port: port, PathLen: uint8(len(path)), Path: path, Payload: payload}
	frame, err := NewApiFrameFromStruct(req, DirectProtocol, 0, nil)
	if err != nil {
		return err
	}
	session := NewSimpleSerialSession(frame)
	session.GuardMs = s.guardMs
	session.OnWritten = onWritten
	s.serial.QueueApiSession(session)
	return nil
}

// otaUdpGuardMs returns the serial guard time for OTA datagrams.
func otaUdpGuardMs(configured int, isEsp8266 bool) int {
	if configured > 0 {
		return configured
	}
	if isEsp8266 {
		return otaUdpGuardEsp8266Ms
	}
	return otaUdpGuardEsp32Ms
}

// meshPathFn returns the repeaters (coordinator and target excluded) to reach node.
func meshPathFn(network *graph.Network) func(MeshNodeId) ([]uint32, error) {
	return func(node MeshNodeId) ([]uint32, error) {
		if network == nil {
			return nil, errors.New("network graph not initialized")
		}
		device, err := network.GetNodeDevice(int64(node))
		if err != nil {
			return nil, err
		}
		path, _, err := network.GetPath(device)
		if err != nil {
			return nil, err
		}
		if len(path) < 2 {
			return nil, errors.New("target is the local node")
		}
		repeaters := make([]uint32, len(path)-2)
		for i, p := range path[1 : len(path)-1] {
			repeaters[i] = uint32(p)
		}
		return repeaters, nil
	}
}

type UdpOtaProxy struct {
	node       MeshNodeId
	conn       *net.UDPConn
	sender     MultipathSender
	pathFn     func(MeshNodeId) ([]uint32, error)
	mu         sync.Mutex
	lastClient *net.UDPAddr
	queued     atomic.Int32
	closed     atomic.Bool
	done       chan struct{}

	// counters
	fromClient   atomic.Uint64
	toMesh       atomic.Uint64
	fromMesh     atomic.Uint64
	dropOversize atomic.Uint64
	dropQueue    atomic.Uint64
	dropNoPath   atomic.Uint64
	dropNoClient atomic.Uint64
}

// NewUdpOtaProxy listens on listenAddr (udp4, e.g. "127.181.110.196:3232").
func NewUdpOtaProxy(node MeshNodeId, listenAddr string, sender MultipathSender, pathFn func(MeshNodeId) ([]uint32, error)) (*UdpOtaProxy, error) {
	addr, err := net.ResolveUDPAddr("udp4", listenAddr)
	if err != nil {
		return nil, err
	}
	conn, err := net.ListenUDP("udp4", addr)
	if err != nil {
		return nil, err
	}
	p := &UdpOtaProxy{node: node, conn: conn, sender: sender, pathFn: pathFn, done: make(chan struct{})}
	logger.WithFields(logger.Fields{"node": utils.FmtNodeId(int64(node)), "bind": conn.LocalAddr().String()}).Debug("UdpOtaProxy listening")
	go p.readLoop()
	return p, nil
}

func (p *UdpOtaProxy) LocalAddr() *net.UDPAddr {
	return p.conn.LocalAddr().(*net.UDPAddr)
}

func (p *UdpOtaProxy) readLoop() {
	defer close(p.done)
	buf := make([]byte, 2048)
	for {
		n, client, err := p.conn.ReadFromUDP(buf)
		if err != nil {
			if !p.closed.Load() && !errors.Is(err, net.ErrClosed) {
				logger.WithFields(logger.Fields{"node": utils.FmtNodeId(int64(p.node)), "err": err}).Error("UdpOtaProxy read error")
			}
			return
		}
		p.fromClient.Add(1)
		p.setClient(client)

		if n > maxOtaUdpDatagram {
			p.dropOversize.Add(1)
			logger.WithFields(logger.Fields{"node": utils.FmtNodeId(int64(p.node)), "len": n}).Warn("UdpOtaProxy: datagram too big for the mesh, dropped")
			continue
		}
		if p.queued.Load() >= otaUdpMaxQueued {
			// The serial link is the bottleneck; ESPHome retransmits what we drop here.
			p.dropQueue.Add(1)
			continue
		}
		path, err := p.pathFn(p.node)
		if err != nil {
			p.dropNoPath.Add(1)
			logger.WithFields(logger.Fields{"node": utils.FmtNodeId(int64(p.node)), "err": err}).Warn("UdpOtaProxy: no mesh path, dropped")
			continue
		}
		payload := append([]byte(nil), buf[:n]...)
		p.queued.Add(1)
		err = p.sender.SendMultipath(p.node, meshOtaUdpPort, path, payload, func() { p.queued.Add(-1) })
		if err != nil {
			p.queued.Add(-1)
			logger.WithFields(logger.Fields{"node": utils.FmtNodeId(int64(p.node)), "err": err}).Warn("UdpOtaProxy: send failed")
			continue
		}
		p.toMesh.Add(1)
	}
}

func (p *UdpOtaProxy) setClient(client *net.UDPAddr) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.lastClient == nil || p.lastClient.String() != client.String() {
		logger.WithFields(logger.Fields{"node": utils.FmtNodeId(int64(p.node)), "client": client.String()}).Info("UdpOtaProxy: new OTA UDP client")
		p.lastClient = client
	}
}

// HandleMeshReply writes a device datagram (CMD_MULTIPATH_RECV payload) to the latest client.
func (p *UdpOtaProxy) HandleMeshReply(r *MultiPathRecvApiReply) {
	p.fromMesh.Add(1)
	p.mu.Lock()
	client := p.lastClient
	p.mu.Unlock()
	if client == nil {
		p.dropNoClient.Add(1)
		return
	}
	if _, err := p.conn.WriteToUDP(r.Payload, client); err != nil {
		logger.WithFields(logger.Fields{"node": utils.FmtNodeId(int64(p.node)), "err": err}).Warn("UdpOtaProxy: write to client failed")
	}
}

func (p *UdpOtaProxy) logStats() {
	if p.fromClient.Load() == 0 && p.fromMesh.Load() == 0 {
		return
	}
	logger.WithFields(logger.Fields{
		"node":         utils.FmtNodeId(int64(p.node)),
		"fromClient":   p.fromClient.Load(),
		"toMesh":       p.toMesh.Load(),
		"fromMesh":     p.fromMesh.Load(),
		"dropOversize": p.dropOversize.Load(),
		"dropQueue":    p.dropQueue.Load(),
		"dropNoPath":   p.dropNoPath.Load(),
		"dropNoClient": p.dropNoClient.Load(),
	}).Info("UdpOtaProxy stats")
}

func (p *UdpOtaProxy) Close() {
	if p.closed.Swap(true) {
		return
	}
	p.conn.Close()
	<-p.done
	p.logStats()
}

// firstReplyDelayer holds the first device bytes of a TCP OTA session until
// hold has passed since the client's first byte (OtaUdpMode force). Bytes are
// never changed or reordered, only delayed.
type firstReplyDelayer struct {
	hold        time.Duration
	write       func([]byte)
	mu          sync.Mutex
	clientStart time.Time
	pending     []byte
	timer       *time.Timer
	released    bool
}

func newFirstReplyDelayer(hold time.Duration, write func([]byte)) *firstReplyDelayer {
	return &firstReplyDelayer{hold: hold, write: write, released: hold <= 0}
}

// clientData marks the time of the first client byte.
func (d *firstReplyDelayer) clientData() {
	d.mu.Lock()
	if d.clientStart.IsZero() {
		d.clientStart = time.Now()
	}
	d.mu.Unlock()
}

// deviceData writes data now, or queues it behind the held first reply.
func (d *firstReplyDelayer) deviceData(data []byte) {
	d.mu.Lock()
	if d.released {
		d.mu.Unlock()
		d.write(data)
		return
	}
	d.pending = append(d.pending, data...)
	if d.timer == nil {
		start := d.clientStart
		if start.IsZero() {
			start = time.Now()
		}
		wait := d.hold - time.Since(start)
		if wait < 0 {
			wait = 0
		}
		d.timer = time.AfterFunc(wait, d.flush)
	}
	d.mu.Unlock()
}

func (d *firstReplyDelayer) flush() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.pending) > 0 {
		d.write(d.pending)
		d.pending = nil
	}
	d.released = true
}

func (d *firstReplyDelayer) stop() {
	d.mu.Lock()
	if d.timer != nil {
		d.timer.Stop()
	}
	d.released = true
	d.pending = nil
	d.mu.Unlock()
}
