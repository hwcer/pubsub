package cosnet

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"sync"
	"testing"
	"time"
)

func TestCallWithSubscriptions(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	server := Listen(addr)
	server.ReadOnly(true)
	client := Connect(addr)
	client.Options().ClientReconnectTime = 15
	if err := client.Prepare(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	call := func(v int) error {
		var out int
		if err := client.Call(ctx, "/test/echo", v, &out); err != nil {
			return err
		}
		if v != out {
			return errors.New("reply mismatch")
		}
		return nil
	}
	if !errors.Is(call(1), ErrDisconnected) {
		t.Fatal("call before connect")
	}
	echo := func(raw json.RawMessage) (any, error) { return raw, nil }
	if server.Register("/pubsub/ping", echo) == nil {
		t.Fatal("reserved path accepted")
	}
	if err = server.Register("/test/echo", echo); err != nil {
		t.Fatal(err)
	}
	if err = server.Register("/test/error", func(json.RawMessage) (any, error) { return nil, errors.New("denied") }); err != nil {
		t.Fatal(err)
	}
	wait := make(chan struct{})
	release := make(chan struct{})
	if err = server.Register("/test/wait", func(json.RawMessage) (any, error) {
		close(wait)
		select {
		case <-release:
		case <-ctx.Done():
		}
		return 1, nil
	}); err != nil {
		t.Fatal(err)
	}
	if err = server.Start(func(string, []byte) { t.Error("read only publish delivered") }); err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	client.Subscribe([]string{"app.*"})
	received := make(chan string, 1)
	if err = client.Start(func(topic string, _ []byte) { received <- topic }); err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if err = client.Publish("upstream", []byte("blocked")); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := range 48 {
		wg.Go(func() {
			if e := call(i); e != nil {
				t.Error(e)
			}
		})
	}
	wg.Wait()
	if err = client.Call(ctx, "/test/error", nil, nil); err == nil {
		t.Fatal("remote error lost")
	}
	if err = server.Publish("app.changed", nil); err != nil {
		t.Fatal(err)
	}
	select {
	case x := <-received:
		if x != "app.changed" {
			t.Fatal(x)
		}
	case <-ctx.Done():
		t.Fatal("subscription lost")
	}
	child, stop := context.WithCancel(ctx)
	defer stop()
	done := make(chan error, 1)
	go func() { done <- client.Call(child, "/test/wait", nil, nil) }()
	select {
	case <-wait:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	stop()
	if err = <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	close(release)
	if err = call(49); err != nil {
		t.Fatal(err)
	}
	// 强制断开服务端已有的连接，等待客户端在同一传输层上重连。
	server.sockets.Heartbeat(100)
	for {
		select {
		case <-ctx.Done():
			t.Fatal("RPC not restored after reconnect")
		case <-time.After(10 * time.Millisecond):
		}
		if call(50) == nil {
			break
		}
	}
	if err = server.Publish("app.changed", nil); err != nil {
		t.Fatal(err)
	}
	select {
	case <-received:
	case <-ctx.Done():
		t.Fatal("reconnect lost subscription")
	}
	if err = client.Close(); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(call(50), ErrDisconnected) {
		t.Fatal("call after close")
	}
}

func TestDisconnectClearsPending(t *testing.T) {
	ch := make(chan rpcResult, 1)
	r := rpcClient{pending: map[int32]*pendingCall{12: {result: ch}}}
	r.disconnect(nil, nil)
	if len(r.pending) != 0 || len(ch) != 1 || !errors.Is((<-ch).err, ErrDisconnected) {
		t.Fatal("dangling call")
	}
}
