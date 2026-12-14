package cosnet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/hwcer/cosgo/values"
	"github.com/hwcer/cosnet"
	"github.com/hwcer/cosnet/message"
)

var (
	ErrDisconnected = errors.New("pubsub: RPC disconnected")
	ErrBusy         = errors.New("pubsub: too many pending calls")
	rpcPath         = regexp.MustCompile("^/[a-z0-9_-]+(/[a-z0-9_-]+)*$")
)

func validRPCPath(path string) bool {
	return rpcPath.MatchString(path) && path != basePath && !strings.HasPrefix(path, basePath+"/")
}

// Register 在 Start 前注册单播 JSON 路由。只读模式只禁止 Publish，
// 业务必须自行鉴权。处理器在连接读协程执行，不得阻塞或保留原始包体。
func (t *ServerTransport) Register(path string, handler func(json.RawMessage) (any, error)) error {
	if !validRPCPath(path) || handler == nil {
		return fmt.Errorf("pubsub: invalid RPC handler or path %q", path)
	}
	return t.sockets.Register(func(c *cosnet.Context) any {
		if c.Message.Index() == 0 || c.Message.Flag().Has(message.FlagConfirm|message.FlagNoreply) {
			return errors.New("pubsub: invalid RPC request")
		}
		data, err := handler(c.Message.Body())
		if err != nil {
			return err
		}
		// *values.Message 实现了 error，serialize 会按失败处理，成功回包传值。
		return values.Message{Data: data}
	}, path)
}

type rpcClient struct {
	mu      sync.Mutex
	socket  *cosnet.Socket
	next    int32
	pending map[int32]*pendingCall
}

type pendingCall struct {
	path   string
	result chan rpcResult
}
type rpcResult struct {
	msg values.Message
	err error
}

func (r *rpcClient) connected(socket *cosnet.Socket) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.socket = socket
	r.pending = make(map[int32]*pendingCall)
}

func (r *rpcClient) disconnect(_ *cosnet.Socket, _ any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.socket = nil
	for _, call := range r.pending {
		call.result <- rpcResult{err: ErrDisconnected}
	}
	r.pending = nil
}

// 未注册的确认包走 EventTypeMessage。连接重建后序号继续递增，迟到的确认包不再有等待者。
func (r *rpcClient) confirm(socket *cosnet.Socket, v any) {
	m, ok := v.(message.Message)
	if !ok || !m.Flag().Has(message.FlagConfirm) || m.Index() == 0 {
		return
	}
	path, _, err := m.Path()
	if err != nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	call := r.pending[m.Index()]
	if socket != r.socket || call == nil || path != call.path {
		return
	}
	delete(r.pending, m.Index())
	var res rpcResult
	res.err = json.Unmarshal(m.Body(), &res.msg)
	call.result <- res
}

// Call 在现有连接上请求单播响应，不重放失败调用。未设置超时时默认等待 3 秒。
// 同一连接最多等待 256 笔，写队列满时立即失败。
func (t *ClientTransport) Call(ctx context.Context, path string, args, reply any) error {
	if !validRPCPath(path) {
		return fmt.Errorf("pubsub: invalid RPC path %q", path)
	}
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
	}
	body, err := json.Marshal(args)
	if err != nil {
		return err
	}
	r := &t.rpc
	call := &pendingCall{path: path, result: make(chan rpcResult, 1)}
	index, err := r.send(ctx, call, body)
	if err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		r.mu.Lock()
		delete(r.pending, index)
		r.mu.Unlock()
		return ctx.Err()
	case res := <-call.result:
		if res.err != nil {
			return res.err
		}
		if res.msg.Code != 0 {
			return &res.msg
		}
		if reply == nil {
			return nil
		}
		return res.msg.Unmarshal(reply)
	}
}

func (r *rpcClient) send(ctx context.Context, call *pendingCall, body []byte) (int32, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if r.socket == nil {
		return 0, ErrDisconnected
	}
	if len(r.pending) >= 256 {
		return 0, ErrBusy
	}
	for {
		r.next++
		if r.next != 0 && r.pending[r.next] == nil {
			break
		}
	}
	// 只在锁内非阻塞入队，断线回调负责清理该代所有等待者。
	if err := r.socket.SendWithMagic(message.MagicNumberPathJson, 0, r.next, call.path, body, false); err != nil {
		return 0, err
	}
	r.pending[r.next] = call
	return r.next, nil
}
