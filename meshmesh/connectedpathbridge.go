package meshmesh

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"time"

	"leguru.net/m/v2/graph"
	"leguru.net/m/v2/logger"
	"leguru.net/m/v2/utils"
)

type ConnectionPathBridgeDriver interface {
	Socket2Serial(buffer *bytes.Buffer, connectedPath *ConnPathConnection, stats *EspApiConnectionStats)
}

// ConnectionPathBridge is a bridge between a socket and a connected path serial protocol
type ConnectionPathBridge struct {
	Stats           *EspApiConnectionStats
	tmpBuffer       *bytes.Buffer
	inBuffer        *bytes.Buffer
	socketOpen      bool
	socket          net.Conn
	socketWaitGroup sync.WaitGroup
	connectedPath   *ConnPathConnection
	reqAddress      MeshNodeId
	reqPort         int
	debugThisNode   bool
	timeout         time.Time
	clientClosed    func(client *ConnectionPathBridge)
	driver          ConnectionPathBridgeDriver
	replyDelayer    *firstReplyDelayer
}

// Called when the serial data is available
func (c *ConnectionPathBridge) serialDataAvailable(data []byte) {
	logger.WithFields(logger.Fields{
		"handle": c.connectedPath.handle,
		"meshid": utils.FmtNodeId(int64(c.reqAddress)),
		"len":    len(data),
		"data":   utils.EncodeToHexEllipsis(data, 10),
	}).Trace("SE-->HA")
	if c.replyDelayer != nil {
		c.replyDelayer.deviceData(append([]byte(nil), data...))
		return
	}
	c.writeSocket(data)
}

func (c *ConnectionPathBridge) writeSocket(data []byte) {
	n, err := c.socket.Write(data)
	if err != nil || n < len(data) {
		logger.WithFields(logger.Fields{"handle": c.connectedPath.handle, "err": err}).Error("serialDataAvailable error")
	}
}

// Close the bridge a prepare to dispose
func (c *ConnectionPathBridge) close() {
	c.socketOpen = false
	if c.replyDelayer != nil {
		c.replyDelayer.stop()
	}
	// Close the socket
	c.socket.Close()
	// Wait for the readFromSocketRoutine to finish
	c.socketWaitGroup.Wait()
	c.Stats.Stop()
	// Send a disconnect request to the serial connected path
	c.connectedPath.Disconnect()
	// Call the client closed callback to remove myself from the clients list
	c.clientClosed(c)

	logger.Log().Debug("ConnectionPathBridgeBase.close")
}

// Called when the handshake is finished and the connection is active
func (c *ConnectionPathBridge) connectionActive() {
	c.finishHandshake(true)
}

// Called when the connection is mark as invalid beacouse an error
func (c *ConnectionPathBridge) connectionInvalid() {
	c.close()
}

// Remove callbacks
func (c *ConnectionPathBridge) Dispose() {
	c.connectedPath.Dispose()
}

func (c *ConnectionPathBridge) startHandshake(addr MeshNodeId, port int) error {
	c.reqAddress = addr
	c.reqPort = port
	err := c.connectedPath.OpenConnectionAsync(addr, uint16(port))
	if err == nil {
		c.Stats.Start()
		if addr == MeshNodeId(0) {
			c.debugThisNode = true
			logger.WithFields(logger.Fields{"id": fmt.Sprintf("%02X", addr)}).Info("startHandshake and debug for node")
		}
	}
	return err
}

func (c *ConnectionPathBridge) finishHandshake(result bool) {
	if !result {
		logger.WithFields(logger.Fields{"addr": c.reqAddress, "port": c.reqPort, "err": nil}).
			Warning("ApiConnection.finishHandshake failed")
	} else {
		logger.WithFields(logger.Fields{"addr": c.reqAddress, "port": c.reqPort, "handle": c.connectedPath.handle}).
			Info("ApiConnection.handshake OpenConnection succesfull")
		c.driver.Socket2Serial(c.tmpBuffer, c.connectedPath, c.Stats)
		c.Stats.GotHandle(c.connectedPath.handle)
	}
}

// Go routine to read data from socket and forward it to the connected path serial protcol
// This function read form scoket and forward it to the connected path serial protcol
// If the connected path is in handshake state, the data is stored in a temporary buffer
// The temporary buffer is sent when the handshake is finished @see finishHandshake
func (c *ConnectionPathBridge) readFromSocketRoutine() {
	var n int
	var err error

	for {
		var buffer = make([]byte, 1)
		c.socket.SetReadDeadline(time.Now().Add(10 * time.Millisecond))

		n, err = c.socket.Read(buffer)
		c.Stats.ReceivedBytes(n)

		if err == io.EOF {
			logger.WithFields(logger.Fields{"handle": c.socket.RemoteAddr().String()}).Warn("ConnectionPathBridgeBase.Read connection closed by peer")
			break
		}

		if err != nil {
			if !errors.Is(err, os.ErrDeadlineExceeded) {
				logger.WithFields(logger.Fields{"handle": c.socket.RemoteAddr().String(), "err": err}).Error("ConnectionPathBridgeBase.Read error")
				break
			}
		}

		if n > 0 {
			if c.replyDelayer != nil {
				c.replyDelayer.clientData()
			}
			switch c.connectedPath.connState {
			case connPathConnectionStateHandshakeStarted:
				// FIXME check for if buffer grown outside limits
				c.tmpBuffer.WriteByte(buffer[0])
			case connPathConnectionStateActive:
				// FIXME handle error
				c.inBuffer.WriteByte(buffer[0])
			default:
				logger.WithField("state", c.connectedPath.connState).
					Error(fmt.Errorf("readed data while in wrong connection state %d", c.connectedPath.connState))
			}
		} else {
			if c.connectedPath.connState == connPathConnectionStateActive {
				// timeout reached if we have new data to send, send it now
				// tmpBuffer is sent when handshake is finished
				if c.inBuffer.Len() > 0 {
					c.driver.Socket2Serial(c.inBuffer, c.connectedPath, c.Stats)
				}
			}
		}
	}

	c.socketWaitGroup.Done()
	if c.socketOpen {
		c.close()
	}
}

// Go routine to check if the connection has timed out
func (c *ConnectionPathBridge) checkTimeoutRoutine() {
	for {
		if !c.socketOpen {
			break
		}
		if c.connectedPath.connState == connPathConnectionStateInit || c.connectedPath.connState == connPathConnectionStateHandshakeStarted {
			if time.Since(c.timeout).Milliseconds() > 3000 {
				logger.Error(fmt.Sprintf("Closing connection beacuse timeout after %dms in connPathConnectionStateInit for handle %d", time.Since(c.timeout).Milliseconds(), c.connectedPath.handle))
				c.close()
			}
		}
		time.Sleep(100 * time.Millisecond)
	}

	logger.Debug("ConnectionPathBridge.checkTimeoutRoutine exited")
}

// firstReplyHold > 0 delays the first device bytes until that long after the
// client's first byte (OTA UDP force mode); 0 disables it.
func NewConnectionPathBridge(socket net.Conn, serialProxy *ConnectedPath2Serial, network *graph.Network, addr MeshNodeId, port int, driver ConnectionPathBridgeDriver, closedCb func(*ConnectionPathBridge), firstReplyHold time.Duration) (*ConnectionPathBridge, error) {
	if !serialProxy.IsSerialConnected() {
		return nil, errors.New("serial is not open")
	}

	conn := ConnectionPathBridge{
		connectedPath: NewConnPathConnection(serialProxy, network),
		socketOpen:    true,
		socket:        socket,
		tmpBuffer:     bytes.NewBuffer([]byte{}),
		inBuffer:      bytes.NewBuffer([]byte{}),
		timeout:       time.Now(),
		clientClosed:  closedCb,
		Stats:         _allStats.Stats(addr),
		driver:        driver,
	}

	if firstReplyHold > 0 {
		conn.replyDelayer = newFirstReplyDelayer(firstReplyHold, conn.writeSocket)
	}

	conn.connectedPath.SetSerialDataAvailableCallback(conn.serialDataAvailable)
	conn.connectedPath.SetConnectionActiveCallback(conn.connectionActive)
	conn.connectedPath.SetConnectionInvalidCallback(conn.connectionInvalid)

	err := conn.startHandshake(addr, port)
	if err != nil {
		return nil, err
	}

	conn.socketWaitGroup.Add(1)
	go conn.readFromSocketRoutine()
	go conn.checkTimeoutRoutine()

	return &conn, nil
}
