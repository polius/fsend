package fsend_test

import (
	"net"
	"sync"
)

type dropController struct {
	mu     sync.Mutex
	conns  []*countingConn
	total  int64
	dropAt int64
	fired  bool
}

type countingConn struct {
	net.PacketConn
	c *dropController
}

func (c *dropController) wrap(pc net.PacketConn) net.PacketConn {
	cc := &countingConn{PacketConn: pc, c: c}
	c.mu.Lock()
	c.conns = append(c.conns, cc)
	c.mu.Unlock()
	return cc
}

func (cc *countingConn) add(n int) {
	cc.c.mu.Lock()
	if cc.c.fired {
		cc.c.mu.Unlock()
		return
	}
	cc.c.total += int64(n)
	if cc.c.total < cc.c.dropAt {
		cc.c.mu.Unlock()
		return
	}
	cc.c.mu.Unlock()
	cc.c.fire()
}

func (c *dropController) fire() {
	c.mu.Lock()
	if c.fired {
		c.mu.Unlock()
		return
	}
	c.fired = true
	conns := append([]*countingConn(nil), c.conns...)
	c.mu.Unlock()
	for _, cc := range conns {
		_ = cc.Close()
	}
}

func (cc *countingConn) ReadFrom(p []byte) (int, net.Addr, error) {
	n, addr, err := cc.PacketConn.ReadFrom(p)
	if err == nil {
		cc.add(n)
	}
	return n, addr, err
}

func (cc *countingConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	n, err := cc.PacketConn.WriteTo(p, addr)
	if err == nil {
		cc.add(n)
	}
	return n, err
}
