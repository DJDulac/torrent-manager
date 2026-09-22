package qbit

import (
	"sync"
)

// Pool caches one client per instance so a poll cycle and an action do not
// each pay for a fresh login. A client is rebuilt when its connection
// details change, which is how an edit in the UI takes effect immediately.
type Pool struct {
	mu      sync.Mutex
	clients map[int64]*pooled
}

type pooled struct {
	cfg    Config
	client *Client
}

// NewPool returns an empty pool.
func NewPool() *Pool { return &Pool{clients: map[int64]*pooled{}} }

// Get returns the client for an instance, building or rebuilding as needed.
func (p *Pool) Get(id int64, cfg Config) (*Client, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if cur, ok := p.clients[id]; ok && cur.cfg == cfg {
		return cur.client, nil
	}
	c, err := New(cfg)
	if err != nil {
		return nil, err
	}
	p.clients[id] = &pooled{cfg: cfg, client: c}
	return c, nil
}

// Drop discards an instance's client, e.g. after it is deleted.
func (p *Pool) Drop(id int64) {
	p.mu.Lock()
	delete(p.clients, id)
	p.mu.Unlock()
}

// Retain drops every client whose instance is not in keep.
func (p *Pool) Retain(keep map[int64]struct{}) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for id := range p.clients {
		if _, ok := keep[id]; !ok {
			delete(p.clients, id)
		}
	}
}
