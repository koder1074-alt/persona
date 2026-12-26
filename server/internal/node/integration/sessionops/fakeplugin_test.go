package sessionops_test

import (
	"context"
	"encoding/json"
	"net"
	"slices"
	"sync"

	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

// plugin is a plugin runtime's process as its hello describes it. Connecting it again is the same process reconnecting.
type plugin struct {
	id     string          // the runtime id, and the agent its sessions run
	caps   map[string]bool // what the hello declares: "start", "send", "interrupt", "close", …
	answer func(c *pluginConn, method string, params json.RawMessage) (any, error)
}

// pluginConn is one connection of a plugin to the node.
type pluginConn struct {
	n    *testNode
	id   string
	conn net.Conn
	peer *rpc.Peer

	mu  sync.Mutex
	got map[string][]string // the parameters of the requests the node sent it, by method
}

// connect dials the node's runtime socket and says hello.
func (n *testNode) connect(p plugin) *pluginConn {
	n.t.Helper()
	conn, err := net.Dial("unix", n.socket)
	if err != nil {
		n.t.Fatal(err)
	}
	c := &pluginConn{n: n, id: p.id, conn: conn, peer: rpc.New("plugin", conn), got: map[string][]string{}}
	c.peer.OnRequest = func(_ context.Context, method string, params json.RawMessage) (any, error) {
		c.mu.Lock()
		c.got[method] = append(c.got[method], string(params))
		c.mu.Unlock()
		if p.answer == nil {
			return map[string]any{"ok": true}, nil
		}
		return p.answer(c, method, params)
	}
	var done sync.WaitGroup
	done.Go(func() { _ = c.peer.Serve(n.ctx, conn) })
	n.t.Cleanup(func() { _ = conn.Close(); done.Wait() })
	caps := map[string]bool{"driver_spi": true}
	for name, has := range p.caps {
		caps[name] = has
	}
	ctx, cancel := context.WithTimeout(n.ctx, patience)
	defer cancel()
	if err := c.peer.Call(ctx, "runtime.hello", map[string]any{
		"runtime": p.id, "agent": p.id, "name": p.id, "instance": p.id + "-process", "version": "test", "caps": caps,
		"driver": proto.DriverDescriptorWire{Version: 1, DisplayName: p.id, RuntimeID: proto.DriverRuntimeID(p.id)},
	}, nil); err != nil {
		n.t.Fatalf("runtime.hello: %v", err)
	}
	return c
}

// list says which sessions run in the plugin now and waits until the manager sees them there.
func (c *pluginConn) list(sessions ...string) {
	c.n.t.Helper()
	rows := make([]map[string]any, 0, len(sessions))
	for _, id := range sessions {
		rows = append(rows, map[string]any{"session_id": id, "agent": c.id, "status": proto.StatusWorking, "cwd": "/w"})
	}
	if err := c.peer.Notify("runtime.sessions", map[string]any{"sessions": rows}); err != nil {
		c.n.t.Fatal(err)
	}
	for _, id := range sessions {
		c.n.untilRow(id+" in "+c.id, id, func(s proto.Session) bool { return s.Agent == c.id && s.Status == proto.StatusWorking })
	}
}

// asked is the parameters of each request of this method the connection got.
func (c *pluginConn) asked(method string) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.got[method])
}
