package dockerbridge

import (
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
)

const (
	defaultDockerSocket = "/var/run/docker.sock"
)

type Provider interface {
	ID() string
	DockerHost(context.Context) (string, error)
}

type DialerProvider interface {
	DockerDialContext(context.Context) (func(context.Context, string, string) (net.Conn, error), error)
}

type dialFunc = func(context.Context, string, string) (net.Conn, error)

// The listener starts before the Windows message loop. Wait until a client
// connects to probe WSL. All clients use the bridge lifetime context and
// share a pending probe, including its failure. Only cache a working dialer.
func lazyDialer(provider DialerProvider, onProbe func(error)) dialFunc {
	type probe struct {
		done chan struct{}
		dial dialFunc
		err  error
	}
	var mu sync.Mutex
	var current *probe
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		mu.Lock()
		p := current
		if p == nil {
			p = &probe{done: make(chan struct{})}
			current = p
			mu.Unlock()
			p.dial, p.err = provider.DockerDialContext(ctx)
			if onProbe != nil && ctx.Err() == nil {
				onProbe(p.err)
			}
			mu.Lock()
			if p.err != nil {
				current = nil
			}
			close(p.done)
			mu.Unlock()
		} else {
			mu.Unlock()
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-p.done:
			}
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if p.err != nil {
			return nil, p.err
		}
		return p.dial(ctx, network, address)
	}
}

type Options struct {
	Pipes []string
	// OnProbe reports transport discovery once per attempt, including recovery.
	OnProbe func(error)
}

type Manager struct {
	provider Provider
	options  Options

	lifecycleMu sync.Mutex
	mu          sync.Mutex
	ctx         context.Context
	cancel      context.CancelFunc
	listeners   []net.Listener
	conns       map[net.Conn]struct{}
	wg          sync.WaitGroup
}

func New(provider Provider, options Options) *Manager {
	return &Manager{
		provider: provider,
		options:  options,
		conns:    map[net.Conn]struct{}{},
	}
}

func (m *Manager) Start(ctx context.Context) error {
	if !supported {
		return nil
	}
	return m.start(ctx, listenPipe)
}

func (m *Manager) start(ctx context.Context, listen func(string) (net.Listener, error)) error {
	if m == nil || m.provider == nil {
		return nil
	}
	m.lifecycleMu.Lock()
	defer m.lifecycleMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	dialerProvider, ok := m.provider.(DialerProvider)
	if !ok {
		return nil
	}
	host, err := m.provider.DockerHost(ctx)
	if err != nil || !strings.HasPrefix(host, "unix://") {
		return err
	}
	dialContext := lazyDialer(dialerProvider, m.options.OnProbe)

	m.mu.Lock()
	if m.cancel != nil {
		m.mu.Unlock()
		return nil
	}
	runCtx, cancel := context.WithCancel(ctx)
	m.ctx = runCtx
	m.cancel = cancel
	m.mu.Unlock()

	pipes := m.options.Pipes
	if len(pipes) == 0 {
		pipes = defaultPipes()
	}
	var listenErrs []error
	for _, pipe := range uniqueStrings(pipes) {
		listener, err := listen(pipe)
		if err != nil {
			listenErrs = append(listenErrs, err)
			continue
		}
		m.mu.Lock()
		m.listeners = append(m.listeners, listener)
		m.mu.Unlock()
		m.wg.Add(1)
		go m.serve(runCtx, listener, dialContext)
	}
	if len(m.listeners) > 0 {
		return nil
	}
	cancel()
	m.mu.Lock()
	m.cancel = nil
	m.ctx = nil
	m.mu.Unlock()
	if len(listenErrs) > 0 {
		return errors.Join(listenErrs...)
	}
	return nil
}

func (m *Manager) Stop() {
	if m == nil {
		return
	}
	m.lifecycleMu.Lock()
	defer m.lifecycleMu.Unlock()
	m.mu.Lock()
	cancel := m.cancel
	listeners := append([]net.Listener(nil), m.listeners...)
	conns := make([]net.Conn, 0, len(m.conns))
	for conn := range m.conns {
		conns = append(conns, conn)
	}
	m.cancel = nil
	m.ctx = nil
	m.listeners = nil
	m.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	for _, listener := range listeners {
		_ = listener.Close()
	}
	for _, conn := range conns {
		_ = conn.Close()
	}
	m.wg.Wait()
}

func (m *Manager) serve(ctx context.Context, listener net.Listener, dialContext dialFunc) {
	defer m.wg.Done()
	for {
		conn, err := listener.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			if temporary, ok := err.(interface{ Temporary() bool }); ok && temporary.Temporary() {
				continue
			}
			return
		}
		if !m.trackConn(ctx, conn) {
			_ = conn.Close()
			return
		}
		m.wg.Add(1)
		go m.handle(ctx, conn, dialContext)
	}
}

func (m *Manager) handle(ctx context.Context, client net.Conn, dialContext dialFunc) {
	defer m.wg.Done()
	defer m.untrackConn(client)

	backend, err := dialContext(ctx, "unix", defaultDockerSocket)
	if err != nil {
		_ = client.Close()
		return
	}
	defer func() { _ = backend.Close() }()
	if ctx.Err() != nil {
		_ = client.Close()
		return
	}

	done := make(chan struct{})
	var once sync.Once
	closeBoth := func() {
		once.Do(func() {
			_ = client.Close()
			_ = backend.Close()
			close(done)
		})
	}

	go func() {
		select {
		case <-ctx.Done():
			closeBoth()
		case <-done:
		}
	}()

	var copies sync.WaitGroup
	copies.Add(2)
	go func() {
		defer copies.Done()
		_, _ = io.Copy(backend, client)
		closeBoth()
	}()
	go func() {
		defer copies.Done()
		_, _ = io.Copy(client, backend)
		closeBoth()
	}()
	copies.Wait()
}

func (m *Manager) trackConn(ctx context.Context, conn net.Conn) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ctx != ctx || ctx.Err() != nil {
		return false
	}
	m.conns[conn] = struct{}{}
	return true
}

func (m *Manager) untrackConn(conn net.Conn) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.conns, conn)
}

func uniqueStrings(values []string) []string {
	seen := map[string]struct{}{}
	result := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		result = append(result, value)
	}
	return result
}
