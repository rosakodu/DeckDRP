package transport

import (
	"net"
	"testing"
	"time"
)

func TestReadMessageAllowsSlowFrameAfterFirstByte(t *testing.T) {
	reader, writer := net.Pipe()
	defer reader.Close()
	defer writer.Close()
	frame := NewFramedConn(reader)
	if err := reader.SetReadDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	go func() {
		_, _ = writer.Write([]byte{0})
		time.Sleep(150 * time.Millisecond)
		_, _ = writer.Write([]byte{0, 0, 3, 's', 'm', 'b'})
	}()
	got, err := frame.ReadMessage()
	if err != nil || string(got) != "smb" {
		t.Fatalf("got %q, %v", got, err)
	}
}
