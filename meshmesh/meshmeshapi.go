package meshmesh

import (
	"container/list"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"syscall"
	"time"

	"github.com/go-restruct/restruct"
	"github.com/sirupsen/logrus"
	"go.bug.st/serial"
	"leguru.net/m/v2/graph"
	"leguru.net/m/v2/logger"
	pb "leguru.net/m/v2/meshmesh/pb"
	"leguru.net/m/v2/utils"
)

const defaultSessionMaxTimeoutMs = 500

// defaultSerialGuardTime is the pause after each fire-and-forget frame written to
// the coordinator (a guard for its radio retransmissions). Sessions can ask for a
// shorter one with SerialSession.GuardMs (UDP OTA data phase).
const defaultSerialGuardTime = 50 * time.Millisecond

// serialIdlePoll is how long the writer waits for new work when the queue is empty
// or a reply is pending; QueueApiSession and replies wake it earlier.
const serialIdlePoll = 50 * time.Millisecond

// serialWriteMaxStalls bounds consecutive zero-byte writes before giving up
const serialWriteMaxStalls = 100
const maxSerialInputBuffer = 8192

// Opening many USB-UART adapters toggles DTR/RTS and resets the ESP32 via the
// auto-reset capacitors. Avoid asserting those lines on open, drain boot junk
// until the UART is truly idle (boot/brownout gaps can be hundreds of ms), then
// retry init commands on the same connection — reopening would pulse DTR/RTS.
const (
	serialBootDrainMaxWait = 15 * time.Second
	serialBootIdleTime     = 800 * time.Millisecond
	serialInitMaxAttempts  = 10
	serialInitRetryWait    = 200 * time.Millisecond
	serialInitTimeoutMs    = int64(1500)
)

type serialDrainer interface {
	Read(p []byte) (int, error)
	SetReadTimeout(t time.Duration) error
	ResetInputBuffer() error
}

func drainUntilIdle(port serialDrainer, maxWait, idle time.Duration) int {
	if port == nil {
		return 0
	}

	hardDeadline := time.Now().Add(maxWait)
	lastData := time.Now()
	buf := make([]byte, 512)
	drained := 0

	// Use a slice of the idle window so we notice silence promptly, but only
	// treat the port as idle after a full idle period with no bytes.
	readTimeout := idle / 4
	if readTimeout < 50*time.Millisecond {
		readTimeout = 50 * time.Millisecond
	}
	_ = port.SetReadTimeout(readTimeout)
	for {
		if time.Now().After(hardDeadline) {
			break
		}
		n, err := port.Read(buf)
		if err != nil {
			break
		}
		if n > 0 {
			drained += n
			lastData = time.Now()
			// Boot/brownout loops can run for seconds; keep waiting for silence
			// until the hard deadline rather than giving up mid-stream.
			continue
		}
		if time.Since(lastData) >= idle {
			break
		}
	}
	_ = port.ResetInputBuffer()
	return drained
}

func retryInitCommand(attempts int, wait time.Duration, cmd func() error, betweenAttempts func()) error {
	if attempts < 1 {
		attempts = 1
	}

	var lastErr error
	for attempt := 1; attempt <= attempts; attempt++ {
		lastErr = cmd()
		if lastErr == nil {
			return nil
		}
		if attempt < attempts {
			if betweenAttempts != nil {
				betweenAttempts()
			}
			time.Sleep(wait)
		}
	}
	return lastErr
}

type SerialSession struct {
	Request      *ApiFrame
	Reply        *ApiFrame
	WaitReply1   uint8
	WaitReply2   uint8
	Wait         sync.WaitGroup
	SentTime     time.Time
	MaxTimeoutMs int64
	// GuardMs overrides defaultSerialGuardTime after a fire-and-forget frame (0 = default).
	GuardMs int
	// OnWritten, if set, is called by the writer after the frame left the serial port
	// (or was discarded because of a write error).
	OnWritten func()
}

func (session *SerialSession) guardTime() time.Duration {
	if session.GuardMs > 0 {
		return time.Duration(session.GuardMs) * time.Millisecond
	}
	return defaultSerialGuardTime
}

func (session *SerialSession) written() {
	if session.OnWritten != nil {
		session.OnWritten()
	}
}

func (session *SerialSession) IsAwaitable() bool {
	return session.WaitReply1 > 0
}

func NewSimpleSerialSession(request *ApiFrame) *SerialSession {
	s := SerialSession{Request: request, MaxTimeoutMs: defaultSessionMaxTimeoutMs}
	return &s
}

func NewSerialSession(request *ApiFrame) (*SerialSession, error) {
	w1, w2, err := request.AwaitedReply()
	if err != nil {
		return nil, err
	}
	s := SerialSession{Request: request, WaitReply1: w1, WaitReply2: w2}
	s.MaxTimeoutMs = defaultSessionMaxTimeoutMs
	s.SentTime = time.Now()
	return &s, nil
}

type FrameReceivedCallback struct {
	FrameType    uint8
	FrameSubtype uint8
	Callback     func(data any)
}

type SerialConnection struct {
	isPortOpen            bool
	port                  serial.Port
	portName              string
	baudRate              int
	isEsp8266             bool
	pulseResetOnOpen      bool
	txOneByteMs           int
	debug                 bool
	incoming              chan []byte
	session               *SerialSession
	Sessions              *list.List
	SessionsLock          sync.Mutex
	NextHandle            uint16
	LocalNode             uint32
	DiscAssociateFn       func(*DiscAssociateApiReply, *SerialConnection)
	ProtoPresentationFn   func(*pb.NodePresentationRx, *SerialConnection)
	FrameReceivedCallback []FrameReceivedCallback
	localNodeIdChangedCb  func(meshNodeId MeshNodeId, nodeInfo *pb.NodeInfo)
	lastUseTime           time.Time
	wake                  chan struct{}
}

// notifyWriter wakes the Write goroutine (new session queued or reply received).
func (serialConn *SerialConnection) notifyWriter() {
	if serialConn.wake == nil {
		return
	}
	select {
	case serialConn.wake <- struct{}{}:
	default:
	}
}

// waitWork sleeps up to d or until notifyWriter is called.
func (serialConn *SerialConnection) waitWork(d time.Duration) {
	if serialConn.wake == nil {
		time.Sleep(d)
		return
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-serialConn.wake:
	case <-t.C:
	}
}

// dispatchCallback hands an unsolicited frame to the registered callbacks.
// Returns false if nobody wants it.
func (serialConn *SerialConnection) dispatchCallback(frame *ApiFrame) bool {
	for _, callback := range serialConn.FrameReceivedCallback {
		if frame.AssertType(callback.FrameType, callback.FrameSubtype) {
			decoded, err := frame.Decode()
			if err != nil {
				logger.Log().WithField("type", fmt.Sprintf("%02X", frame.data[0])).Error("Can't decode incoming packet for callback")
			} else {
				callback.Callback(decoded)
			}
			return true
		}
	}
	return false
}

const (
	waitStartByte = iota
	escapeNextByte
	waitEndByte
	waitCrc16Byte1
	waitCrc16Byte2
	waitEndOfLine
)

func (serialConn *SerialConnection) IsConnected() bool {
	return serialConn.isPortOpen
}

func (serialConn *SerialConnection) TryReconnect() {
	if time.Since(serialConn.lastUseTime).Seconds() > 10 {
		serialConn.openPort()
	}
}

func (serialConn *SerialConnection) GetNextHandle() uint16 {
	nh := serialConn.NextHandle
	serialConn.NextHandle += 1
	// Never use handle 0
	if serialConn.NextHandle == 0 {
		serialConn.NextHandle += 1
	}
	return nh
}

func (serialConn *SerialConnection) ReadFrame(buffer []byte) {
	frame := NewApiFrame(buffer, true)
	if buffer[0] != logEventApiReply {
		logger.Log().WithFields(logrus.Fields{"len": len(frame.data), "data": hex.EncodeToString(frame.data[0:min(len(frame.data), 10)])}).Trace("From serial")
	}
	switch buffer[0] {
	case logEventApiReply:
		// Handle LOG packets first
		v, err := frame.Decode()
		if err != nil {
			logger.Log().Error("Can't decode incoming log packet 1/2")
		} else {
			lo, ok := v.(LogEventApiReply)
			if !ok {
				logger.Log().Error("Can't decode incoming log packet 2/2")
			}
			logger.Log().WithFields(logrus.Fields{"from": lo.From}).Debug(lo.Line)
		}
	case errorApiReply:
		// Coordinator rejected the request. Fail the waiter immediately instead of
		// waiting for MaxTimeoutMs on a reply type that will never arrive.
		rejected := byte(0)
		if len(frame.data) > 1 {
			rejected = frame.data[1]
		}
		logger.Log().WithField("rejectedCmd", fmt.Sprintf("0x%02X", rejected)).Warn("SerialConnection: received CMD_ERROR_REP")
		if serialConn.session != nil && serialConn.session.WaitReply1 > 0 {
			serialConn.session.Reply = nil
			serialConn.session.Wait.Done()
			serialConn.session = nil
			serialConn.notifyWriter()
		}
	default:
		// Handle session pacekts next
		if serialConn.session != nil {
			if serialConn.session.WaitReply1 > 0 {
				if frame.AssertType(serialConn.session.WaitReply1, serialConn.session.WaitReply2) {
					serialConn.session.Reply = frame
					serialConn.session.Wait.Done()
					serialConn.session = nil
					serialConn.notifyWriter()
				} else if !serialConn.dispatchCallback(frame) {
					// Unsolicited frames (connectpath data, multipath recv) can arrive
					// while a reply is pending: they go to their callbacks, not dropped.
					logger.Log().WithFields(logrus.Fields{"Type": serialConn.session.WaitReply1, "Subtype": serialConn.session.WaitReply2}).Error("Serial reply assertion failed")
				}
			}
		} else {
			if frame.AssertType(discoveryApiReply, discResetTableApiReply) {
				vv := DiscAssociateApiReply{}
				restruct.Unpack(frame.data, binary.LittleEndian, &vv)
				if serialConn.DiscAssociateFn != nil {
					serialConn.DiscAssociateFn(&vv, serialConn)
				}
			} else {
				if !serialConn.dispatchCallback(frame) {
					logger.Log().WithField("type", fmt.Sprintf("%02X", buffer[0])).Error("Unused packet received")
				}
			}
		}
	}
}

func (conn *SerialConnection) checkSessionTimeout() {
	if conn.session != nil {
		if time.Since(conn.session.SentTime).Milliseconds() > conn.session.MaxTimeoutMs {
			conn.session.Reply = nil
			if conn.session.WaitReply1 > 0 {
				conn.session.Wait.Done()
			}
			conn.session = nil
			conn.notifyWriter()
		}
	}
}

func (serialConn *SerialConnection) processSerialBuffer(buffer []byte, bufferPos int) {
	destination := make([]byte, bufferPos)
	copy(destination, buffer)
	serialConn.ReadFrame(destination)
}

func (serialConn *SerialConnection) Read() {
	var computedCrc16 uint16
	var receivedCrc16 uint16
	var inputBufferPos int
	inputBuffer := make([]byte, maxSerialInputBuffer)
	var decodeState int = waitStartByte
	serialConn.port.ResetInputBuffer()

	for serialConn.isPortOpen {
		var buffer = make([]byte, 1)
		// Read a byte from serial with a timout of a time slot
		serialConn.port.SetReadTimeout(50 * time.Millisecond)
		n, err := serialConn.port.Read(buffer)
		if err != nil {
			logger.Log().WithField("err", err).Warn("SerialConnection.Read: error reading from serial port")
			break
		}

		if n == 0 {
			// We don't receive any data check if we want a reply
			serialConn.checkSessionTimeout()
		} else if n > 0 {
			b := buffer[0]
			switch decodeState {
			case waitStartByte:
				switch b {
				case startApiFrameCrc16:
					inputBufferPos = 0
					computedCrc16 = 0
					decodeState = waitEndByte
				default:
					logger.Log().WithField("b", fmt.Sprintf("0x%02X ", b)).Error("serial error: received a character outside a frame")
				}
			case escapeNextByte:
				decodeState = waitEndByte
				// And escaped byte is take as is not used for commands.
				inputBuffer[inputBufferPos] = b
				computedCrc16 = crc16Byte(computedCrc16, b)
				inputBufferPos += 1
			case waitCrc16Byte1:
				receivedCrc16 = uint16(b) << 8
				decodeState = waitCrc16Byte2
			case waitCrc16Byte2:
				receivedCrc16 = receivedCrc16 | uint16(b)
				if receivedCrc16 == computedCrc16 {
					decodeState = waitStartByte
					serialConn.processSerialBuffer(inputBuffer, inputBufferPos)
					inputBufferPos = 0
				} else {
					decodeState = waitStartByte
					logger.Log().WithFields(logrus.Fields{"len": inputBufferPos, "data": hex.EncodeToString(inputBuffer[0:min(inputBufferPos, 10)])}).Trace("From serial")
					logger.Log().WithFields(logrus.Fields{"receivedCrc16": receivedCrc16, "computedCrc16": computedCrc16}).Error("serial error: crc16 mismatch")
					inputBufferPos = 0
				}
			case waitEndByte:
				switch b {
				case stopApiFrame:
					// Wait for two more bytes to complete the crc16
					decodeState = waitCrc16Byte1
				case escapeApiFrame:
					decodeState = escapeNextByte
					computedCrc16 = crc16Byte(computedCrc16, b)
				default:
					inputBuffer[inputBufferPos] = b
					inputBufferPos += 1
					computedCrc16 = crc16Byte(computedCrc16, b)
				}
			case waitEndOfLine:
				if b == stopLogMsg {
					destination := make([]byte, inputBufferPos)
					copy(destination, inputBuffer)
					fmt.Println("==> " + string(destination))
					decodeState = waitStartByte
				} else {
					inputBuffer[inputBufferPos] = b
					inputBufferPos += 1
				}
			default:
				logger.Log().WithField("state", decodeState).Error("serial error: unexpected state")
				decodeState = waitStartByte
				inputBufferPos = 0
			}

			if inputBufferPos >= 1500 {
				logger.Log().WithFields(logrus.Fields{"buffer": hex.EncodeToString(inputBuffer)}).Error("Buffer overflow")
				decodeState = waitStartByte
				inputBufferPos = 0
			}
		}
	}

	if serialConn.isPortOpen {
		logger.Log().Warn("SerialConnection.Read: closing serial port")
		serialConn.closePort()
	}

	logger.Log().Warn("SerialConnection.Read go routine terminated")
}

func (serialConn *SerialConnection) Write() {
	for serialConn.isPortOpen {
		if !serialConn.writeNext() {
			break
		}
	}

	if serialConn.isPortOpen {
		serialConn.closePort()
	}

	logger.Log().Warn("SerialConnection.Write go routine terminated")
}

// writeNext runs one step of the writer: wait for work, or write the next queued
// session and apply its guard time. Returns false on a serial write error.
func (serialConn *SerialConnection) writeNext() bool {
	if serialConn.session != nil {
		// We are busy waiting for a reply: wait until it arrives or a time slot passes
		serialConn.waitWork(serialIdlePoll)
		return true
	}

	serialConn.SessionsLock.Lock()
	if serialConn.Sessions.Len() == 0 {
		serialConn.SessionsLock.Unlock()
		// Idle and no more work to do: wait for new work or a time slot
		serialConn.waitWork(serialIdlePoll)
		return true
	}
	element := serialConn.Sessions.Front().Value
	serialConn.Sessions.Remove(serialConn.Sessions.Front())
	serialConn.SessionsLock.Unlock()

	session, ok := element.(*SerialSession)
	if !ok || session == nil {
		logger.Log().WithFields(logrus.Fields{"queue": serialConn.Sessions.Len(), "val": element}).Error("got invalid session")
		time.Sleep(serialIdlePoll)
		return true
	}

	b := session.Request.Output()
	level := logger.Log().GetLevel()
	if level >= logrus.TraceLevel {
		logger.Log().WithFields(logrus.Fields{"len": len(b), "data": hex.EncodeToString(b[0:min(len(b), 32)])}).Trace("To serial")
	}

	writed, err := serialConn.writeAll(b)
	if err == nil && session.GuardMs > 0 {
		// Fast-path sessions (UDP OTA) pace on the real line rate: wait until the
		// frame left the UART, so the guard starts after the last byte and the
		// kernel tty buffer never hides a backlog from the caller's queue bound.
		if derr := serialConn.port.Drain(); derr != nil {
			logger.Log().WithField("err", derr).Debug("Serial drain failed")
		}
	}
	session.written()

	if err != nil {
		logger.Log().WithFields(logrus.Fields{"err": err, "sent": writed, "want": len(b)}).Error("Write to serial port error")
		return false
	}

	if session.WaitReply1 > 0 {
		// If we need a reply mark we as busy
		session.SentTime = time.Now()
		serialConn.session = session
	} else {
		// Guard time before the next session, for the coordinator radio retransmissions
		time.Sleep(session.guardTime())
	}
	return true
}

// writeAll writes the whole frame. A blocking tty write can return early (a
// signal such as Go's async preemption interrupts it), so short writes and
// EINTR are retried; a write that makes no progress several times is an error.
func (serialConn *SerialConnection) writeAll(b []byte) (int, error) {
	total := 0
	stalls := 0
	for total < len(b) {
		n, err := serialConn.port.Write(b[total:])
		total += n
		if err != nil {
			if errors.Is(err, syscall.EINTR) || errors.Is(err, syscall.EAGAIN) {
				err = nil
			} else {
				return total, err
			}
		}
		if n == 0 {
			stalls++
			if stalls > serialWriteMaxStalls {
				return total, fmt.Errorf("serial write stalled after %d of %d bytes", total, len(b))
			}
			time.Sleep(time.Millisecond)
		} else {
			stalls = 0
		}
	}
	return total, nil
}

func (serialConn *SerialConnection) QueueApiSession(session *SerialSession) {
	serialConn.SessionsLock.Lock()
	serialConn.Sessions.PushBack(session)
	serialConn.SessionsLock.Unlock()
	serialConn.notifyWriter()
}

func (serialConn *SerialConnection) SendApi(cmd any) error {
	if !serialConn.isPortOpen {
		return errors.New("port is not open")
	}

	frame, err := NewApiFrameFromStruct(cmd, DirectProtocol, 0, nil)
	if err != nil {
		return err
	}

	session := NewSimpleSerialSession(frame)
	serialConn.QueueApiSession(session)
	return nil
}

func (serialConn *SerialConnection) sendReceiveApiProt(session *SerialSession) (any, error) {
	if !serialConn.isPortOpen {
		return nil, errors.New("port is not open")
	}

	if session.IsAwaitable() {
		session.Wait.Add(1)
	}
	serialConn.QueueApiSession(session)
	if session.IsAwaitable() {
		session.Wait.Wait()
	}

	if session.Reply == nil {
		return nil, errors.New("reply timeout")
	} else {
		return session.Reply.Decode()
	}
}

func (serialConn *SerialConnection) SendReceiveApiProt(cmd any, protocol MeshProtocol, target MeshNodeId, network *graph.Network) (any, error) {
	if target == 0 {
		protocol = DirectProtocol
	}
	frame, err := NewApiFrameFromStruct(cmd, protocol, target, network)
	if err != nil {
		return nil, err
	}

	session, err := NewSerialSession(frame)
	if err != nil {
		return nil, err
	}

	return serialConn.sendReceiveApiProt(session)
}

func (serialConn *SerialConnection) SendReceiveApiProtTimeout(cmd interface{}, protocol MeshProtocol, target MeshNodeId, network *graph.Network, timeoutMs int64) (any, error) {
	if target == 0 {
		protocol = DirectProtocol
	}
	frame, err := NewApiFrameFromStruct(cmd, protocol, target, network)
	if err != nil {
		return nil, err
	}

	session, err := NewSerialSession(frame)
	if err != nil {
		return nil, err
	}

	session.MaxTimeoutMs = timeoutMs
	return serialConn.sendReceiveApiProt(session)
}

func (serialConn *SerialConnection) SendReceiveApi(cmd interface{}) (interface{}, error) {
	return serialConn.SendReceiveApiProt(cmd, DirectProtocol, 0, nil)
}

func (serialConn *SerialConnection) closePort() error {
	if !serialConn.isPortOpen {
		logger.Log().Info("SerialConnection.Close: port is not open")
		return errors.New("port is not open")
	}

	logger.Log().Trace("SerialConnection.Close: closing serial port")
	err := serialConn.port.Close()
	serialConn.lastUseTime = time.Now()
	serialConn.isPortOpen = false
	serialConn.LocalNode = 0
	return err
}

func (serialConn *SerialConnection) SetLocalNodeIdChangedCb(cb func(meshNodeId MeshNodeId, nodeInfo *pb.NodeInfo)) {
	serialConn.localNodeIdChangedCb = cb
}

func (serialConn *SerialConnection) pulseReset() error {
	if serialConn.port == nil {
		return nil
	}

	if err := serialConn.port.SetRTS(true); err != nil {
		return err
	}
	if err := serialConn.port.SetDTR(false); err != nil {
		return err
	}
	time.Sleep(100 * time.Millisecond)

	if err := serialConn.port.SetRTS(false); err != nil {
		return err
	}
	if err := serialConn.port.SetDTR(false); err != nil {
		return err
	}
	time.Sleep(200 * time.Millisecond)

	return nil
}

func (serialConn *SerialConnection) sendInitCommand(cmd any) (any, error) {
	return serialConn.SendReceiveApiProtTimeout(cmd, DirectProtocol, 0, nil, serialInitTimeoutMs)
}

func (serialConn *SerialConnection) handshakeEcho() error {
	attempt := 0
	return retryInitCommand(serialInitMaxAttempts, serialInitRetryWait, func() error {
		attempt++
		reply, err := serialConn.sendInitCommand(EchoApiRequest{Echo: "CIAO"})
		if err != nil {
			logger.Log().WithError(err).WithField("attempt", attempt).Warn("SerialConnection.openPort: echo handshake failed")
			return err
		}
		echo, ok := reply.(EchoApiReply)
		if !ok {
			err = errors.New("invalid echo reply type")
			logger.Log().WithError(err).WithField("attempt", attempt).Warn("SerialConnection.openPort: echo handshake failed")
			return err
		}
		if echo.Echo != "CIAO" {
			err = errors.New("invalid echo reply")
			logger.Log().WithError(err).WithField("attempt", attempt).Warn("SerialConnection.openPort: echo handshake failed")
			return err
		}
		if attempt > 1 {
			logger.Log().WithField("attempt", attempt).Info("SerialConnection.openPort: echo handshake succeeded after retry")
		}
		return nil
	}, func() {
		if serialConn.port != nil {
			_ = serialConn.port.ResetInputBuffer()
		}
	})
}

func (serialConn *SerialConnection) initCommandWithRetry(name string, cmd any, check func(any) error) (any, error) {
	var reply any
	attempt := 0
	err := retryInitCommand(serialInitMaxAttempts, serialInitRetryWait, func() error {
		attempt++
		var err error
		reply, err = serialConn.sendInitCommand(cmd)
		if err != nil {
			logger.Log().WithError(err).WithFields(logrus.Fields{"attempt": attempt, "cmd": name}).Warn("SerialConnection.openPort: init command failed")
			return err
		}
		if err := check(reply); err != nil {
			logger.Log().WithError(err).WithFields(logrus.Fields{"attempt": attempt, "cmd": name}).Warn("SerialConnection.openPort: init command failed")
			return err
		}
		return nil
	}, func() {
		if serialConn.port != nil {
			_ = serialConn.port.ResetInputBuffer()
		}
	})
	return reply, err
}

func (serialConn *SerialConnection) openPort() error {
	if serialConn.isPortOpen {
		logger.Log().Info("SerialConnection.openPort: port already open")
		return errors.New("port already open")
	}

	var err error
	mode := &serial.Mode{BaudRate: serialConn.baudRate}
	if !serialConn.pulseResetOnOpen {
		// Default Open() asserts DTR/RTS. Changing them afterward still pulses EN
		// through the auto-reset capacitors and restarts boot + brownout loops.
		mode.InitialStatusBits = &serial.ModemOutputBits{DTR: false, RTS: false}
	}
	serialConn.port, err = serial.Open(serialConn.portName, mode)
	if err != nil {
		return err
	}

	if serialConn.pulseResetOnOpen {
		logger.Log().Info("SerialConnection.openPort: pulse reset started")
		if err := serialConn.pulseReset(); err != nil {
			logger.Log().WithError(err).Warn("SerialConnection.openPort: pulse reset failed")
		}
	}

	drainBoot := func(reason string) {
		drained := drainUntilIdle(serialConn.port, serialBootDrainMaxWait, serialBootIdleTime)
		if drained > 0 {
			logger.Log().WithFields(logrus.Fields{"bytes": drained, "reason": reason}).Info("SerialConnection.openPort: drained boot data")
		}
	}
	drainBoot("port open")

	serialConn.isPortOpen = true

	go serialConn.Write()
	go serialConn.Read()

	if err := serialConn.handshakeEcho(); err != nil {
		// Device may already have been hung before open (no DTR/RTS edge). One
		// controlled reset, then drain + handshake again on the same port.
		if !serialConn.pulseResetOnOpen {
			logger.Log().WithError(err).Warn("SerialConnection.openPort: echo failed without reset, pulsing reset once")
			// Stop IO goroutines before reset so boot junk is drained, not parsed.
			serialConn.isPortOpen = false
			time.Sleep(120 * time.Millisecond)
			if resetErr := serialConn.pulseReset(); resetErr != nil {
				logger.Log().WithError(resetErr).Warn("SerialConnection.openPort: pulse reset failed")
				if serialConn.port != nil {
					_ = serialConn.port.Close()
					serialConn.port = nil
				}
				return err
			}
			drainBoot("recovery reset")
			serialConn.isPortOpen = true
			go serialConn.Write()
			go serialConn.Read()
			if err2 := serialConn.handshakeEcho(); err2 != nil {
				serialConn.closePort()
				return err2
			}
		} else {
			serialConn.closePort()
			return err
		}
	}

	reply2, err := serialConn.initCommandWithRetry("NodeId", NodeIdApiRequest{}, func(reply any) error {
		if _, ok := reply.(NodeIdApiReply); !ok {
			return errors.New("invalid nodeid reply")
		}
		return nil
	})
	if err != nil {
		serialConn.closePort()
		return err
	}
	nodeid := reply2.(NodeIdApiReply)

	// FirmRev is implemented in the ESPHome meshmesh component and can return
	// CMD_ERROR_REP during early boot (handler not registered yet) or on some builds.
	// Do not fail openPort solely because of that — NodeId is enough to be online.
	firmrev := FirmRevApiReply{}
	firmRevErr := retryInitCommand(3, serialInitRetryWait, func() error {
		reply, err := serialConn.sendInitCommand(FirmRevApiRequest{})
		if err != nil {
			return err
		}
		fr, ok := reply.(FirmRevApiReply)
		if !ok {
			return errors.New("invalid firmware reply")
		}
		firmrev = fr
		return nil
	}, func() {
		if serialConn.port != nil {
			_ = serialConn.port.ResetInputBuffer()
		}
	})
	if firmRevErr != nil {
		logger.Log().WithError(firmRevErr).Warn("SerialConnection.openPort: FirmRev unavailable, continuing")
	}

	var nodeInfo *pb.NodeInfo
	tryProto := firmRevErr != nil || utils.RevisionToInteger(utils.TruncateZeros(firmrev.Revision)) > 1004002
	if tryProto {
		reply4, protoErr := serialConn.SendReceiveApi(ProtoNodeInfoApiRequest{})
		if protoErr != nil {
			logger.Log().WithError(protoErr).Warn("SerialConnection.openPort: failed to send proto node info api request")
		} else if info, ok := reply4.(*pb.NodeInfo); ok {
			nodeInfo = info
			logger.Log().WithFields(logrus.Fields{"friendlyName": nodeInfo.FriendlyName, "firmwareVersion": nodeInfo.FirmwareVersion}).Info("Node info received")
			logger.Log().WithFields(logrus.Fields{"macAddress": nodeInfo.MacAddress, "platform": nodeInfo.Platform}).Info("Node info received")
			logger.Log().WithFields(logrus.Fields{"board": nodeInfo.Board, "compileTime": nodeInfo.CompileTime}).Info("Node info received")
			logger.Log().WithFields(logrus.Fields{"libVersion": nodeInfo.LibVersion, "nodeType": nodeInfo.NodeType}).Info("Node info received")
		}
	}

	serialConn.LocalNode = uint32(nodeid.Serial)

	if serialConn.LocalNode != uint32(nodeid.Serial) {
		if serialConn.localNodeIdChangedCb != nil {
			serialConn.localNodeIdChangedCb(nodeid.Serial, nodeInfo)
		}
	}

	return nil
}

func (serialConn *SerialConnection) AddFrameReceivedCallback(frameType uint8, frameSubtype uint8, callback func(data any)) {
	serialConn.FrameReceivedCallback = append(serialConn.FrameReceivedCallback, FrameReceivedCallback{FrameType: frameType, FrameSubtype: frameSubtype, Callback: callback})
}

func NewSerial(portName string, baudRate int, isEsp8266 bool, pulseResetOnOpen bool, debug bool) (*SerialConnection, error) {
	serial := &SerialConnection{
		isPortOpen:       false,
		port:             nil,
		portName:         portName,
		baudRate:         baudRate,
		isEsp8266:        isEsp8266,
		pulseResetOnOpen: pulseResetOnOpen,
		txOneByteMs:      int(float32(8) / float32(baudRate) * 1000000.0),
		debug:            debug,
		incoming:         make(chan []byte),
		Sessions:         list.New(),
		NextHandle:       1,
		lastUseTime:      time.Now(),
		wake:             make(chan struct{}, 1),
	}

	return serial, serial.openPort()
}
