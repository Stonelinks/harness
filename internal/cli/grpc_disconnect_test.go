package cli

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/Stonelinks/harness"
	pb "github.com/Stonelinks/harness/harness/v1"
)

type droppingWriter struct {
	net.Conn
	drop *atomic.Bool
}

func (w droppingWriter) Write(data []byte) (int, error) {
	if w.drop.Load() {
		return len(data), nil
	}
	return w.Conn.Write(data)
}

// Keep both TCP sockets open after the link stops passing traffic, as can
// happen when a laptop sleeps with an SSH forward up.
func lossProxy(t *testing.T, target string) (string, *atomic.Bool) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	drop := new(atomic.Bool)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		client, err := l.Accept()
		if err != nil {
			return
		}
		defer func() { _ = client.Close() }()
		var dialer net.Dialer
		server, err := dialer.DialContext(ctx, "tcp", target)
		if err != nil {
			return
		}
		defer func() { _ = server.Close() }()
		// Do not relay either FIN: the opposite endpoint sees a silent socket.
		go func() { _, _ = io.Copy(droppingWriter{server, drop}, client) }()
		go func() { _, _ = io.Copy(droppingWriter{client, drop}, server) }()
		<-ctx.Done()
	}()
	t.Cleanup(func() { cancel(); _ = l.Close(); <-done })
	return l.Addr().String(), drop
}

func TestLostCallerStopsAgent(t *testing.T) {
	for _, name := range []string{"cancel", "silent tunnel"} {
		t.Run(name, func(t *testing.T) {
			d := testDaemon(t)
			addr := d.addr
			var drop *atomic.Bool
			if name == "silent tunnel" {
				addr, drop = lossProxy(t, addr)
			}
			conn, err := dialDaemon(addr)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = conn.Close() }()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			stream, err := pb.NewDelegationClient(conn).Run(ctx)
			if err != nil {
				t.Fatal(err)
			}
			start := newTurn(harness.Resolution{Harness: "fake", Model: "m1"}, t.TempDir(), "go", false)
			if err := stream.Send(&pb.RunRequest{Value: &pb.RunRequest_Start{Start: start}}); err != nil {
				t.Fatal(err)
			}
			for {
				msg, err := stream.Recv()
				if err != nil {
					t.Fatal(err)
				}
				if msg.GetPermission() != nil {
					break
				}
			}
			data, err := os.ReadFile(d.pidFile)
			if err != nil {
				t.Fatal(err)
			}
			pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
			if err != nil {
				t.Fatal(err)
			}
			timeout := 5 * time.Second
			if drop == nil {
				cancel()
			} else {
				drop.Store(true)
				timeout = 55 * time.Second
			}
			for deadline := time.Now().Add(timeout); ; time.Sleep(50 * time.Millisecond) {
				if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("agent %d survived loss of its caller", pid)
				}
			}
		})
	}
}
