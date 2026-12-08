//go:build live

package meshmesh

import (
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	"leguru.net/m/v2/logger"
)

func TestLiveNewSerialUSB0(t *testing.T) {
	logger.Log().SetLevel(logrus.InfoLevel)
	time.Sleep(300 * time.Millisecond)

	c, err := NewSerial("/dev/ttyUSB0", 115200, false, false, true)
	if err != nil {
		t.Fatalf("NewSerial failed: %v", err)
	}
	defer c.closePort()

	if !c.IsConnected() || c.LocalNode == 0 {
		t.Fatalf("bad connection connected=%v local=%d", c.IsConnected(), c.LocalNode)
	}
	t.Logf("connected local=0x%X", c.LocalNode)

	reply, err := c.SendReceiveApi(EchoApiRequest{Echo: "PING"})
	if err != nil {
		t.Fatalf("post-init echo failed: %v", err)
	}
	echo, ok := reply.(EchoApiReply)
	if !ok || echo.Echo != "PING" {
		t.Fatalf("unexpected echo reply: %#v", reply)
	}
}

func TestLiveNewSerialUSB4(t *testing.T) {
	logger.Log().SetLevel(logrus.InfoLevel)
	time.Sleep(300 * time.Millisecond)

	// This board brownouts when WiFi starts; openPort must still complete in the
	// short API window after reset. Post-init traffic may fail afterward.
	c, err := NewSerial("/dev/ttyUSB4", 115200, false, false, true)
	if err != nil {
		t.Fatalf("NewSerial failed: %v", err)
	}
	defer c.closePort()

	if !c.IsConnected() || c.LocalNode == 0 {
		t.Fatalf("bad connection connected=%v local=%d", c.IsConnected(), c.LocalNode)
	}
	t.Logf("connected local=0x%X", c.LocalNode)
}
