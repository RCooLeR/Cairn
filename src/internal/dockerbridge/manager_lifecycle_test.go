package dockerbridge

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

type probingProvider struct {
	probes  atomic.Int32
	resolve func(context.Context) error
}

func (*probingProvider) ID() string { return "test" }

func (*probingProvider) DockerHost(context.Context) (string, error) {
	return "unix:///var/run/docker.sock", nil
}

func (p *probingProvider) DockerDialContext(ctx context.Context) (func(context.Context, string, string) (net.Conn, error), error) {
	p.probes.Add(1)
	if err := p.resolve(ctx); err != nil {
		return nil, err
	}
	return func(context.Context, string, string) (net.Conn, error) {
		return nil, io.EOF
	}, nil
}

func TestStartListensWithoutProbingBackend(t *testing.T) {
	provider := &probingProvider{resolve: func(context.Context) error {
		return errors.New("WSL is still starting")
	}}
	m := New(provider, Options{Pipes: []string{"test"}})
	conn, peer := net.Pipe()
	defer func() { _ = peer.Close() }()
	defer func() { _ = conn.Close() }()
	listener := &lateAcceptListener{conn: conn, entered: make(chan struct{}), closed: make(chan struct{})}
	if err := m.start(t.Context(), func(string) (net.Listener, error) { return listener, nil }); err != nil {
		t.Fatalf("starting the listener waited for the backend: %v", err)
	}
	<-listener.entered
	m.Stop()
	if got := provider.probes.Load(); got != 0 {
		t.Fatalf("started %d probes without a pipe client", got)
	}
}

func TestStopCancelsPendingBridgeProbe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		provider := &probingProvider{resolve: func(ctx context.Context) error {
			<-ctx.Done()
			return ctx.Err()
		}}
		m := New(provider, Options{Pipes: []string{"test"}})
		listener := &pipeListener{clients: make(chan net.Conn)}
		if err := m.start(t.Context(), func(string) (net.Listener, error) { return listener, nil }); err != nil {
			t.Fatal(err)
		}
		for range 4 {
			conn, peer := net.Pipe()
			defer func() { _ = peer.Close() }()
			listener.clients <- conn
		}
		synctest.Wait()
		m.Stop()
		if got := provider.probes.Load(); got != 1 {
			t.Fatalf("concurrent clients started %d probes, want one", got)
		}
	})
}

func TestBridgeRetriesFailedProbeAndReusesWorkingDialer(t *testing.T) {
	unavailable := errors.New("backend unavailable")
	provider := &probingProvider{resolve: func(context.Context) error { return unavailable }}
	var outcomes []error
	dial := lazyDialer(provider, func(err error) { outcomes = append(outcomes, err) })
	if _, err := dial(t.Context(), "unix", defaultDockerSocket); !errors.Is(err, unavailable) {
		t.Fatalf("first dial: %v", err)
	}
	provider.resolve = func(context.Context) error { return nil }
	for range 2 {
		if _, err := dial(t.Context(), "unix", defaultDockerSocket); !errors.Is(err, io.EOF) {
			t.Fatalf("dial after recovery: %v", err)
		}
	}
	if got := provider.probes.Load(); got != 2 {
		t.Fatalf("got %d probes, want one failure and one success", got)
	}
	if len(outcomes) != 2 || !errors.Is(outcomes[0], unavailable) || outcomes[1] != nil {
		t.Fatalf("probe outcomes = %v", outcomes)
	}
}

func TestConcurrentBridgeClientsShareStalledProbeFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		unavailable := errors.New("backend unavailable")
		provider := &probingProvider{resolve: func(context.Context) error {
			<-release
			return unavailable
		}}
		dial := lazyDialer(provider, nil)
		const clients = 12
		results := make(chan error, clients)
		for range clients {
			go func() {
				_, err := dial(t.Context(), "unix", defaultDockerSocket)
				results <- err
			}()
		}
		synctest.Wait()
		close(release)
		for range clients {
			if err := <-results; !errors.Is(err, unavailable) {
				t.Fatalf("dial error = %v", err)
			}
		}
		if got := provider.probes.Load(); got != 1 {
			t.Fatalf("got %d WSL probes for %d clients, want one", got, clients)
		}
	})
}

type pipeListener struct{ clients chan net.Conn }

func (l *pipeListener) Accept() (net.Conn, error) {
	if c, ok := <-l.clients; ok {
		return c, nil
	}
	return nil, net.ErrClosed
}

func (l *pipeListener) Close() error { close(l.clients); return nil }
func (*pipeListener) Addr() net.Addr { return nil }

// Simulate Accept completing after Stop has taken its connection snapshot.
type lateAcceptListener struct {
	conn    net.Conn
	entered chan struct{}
	closed  chan struct{}
	once    sync.Once
}

func (l *lateAcceptListener) Accept() (net.Conn, error) {
	l.once.Do(func() { close(l.entered) })
	<-l.closed
	return l.conn, nil
}

func (l *lateAcceptListener) Close() error {
	close(l.closed)
	return nil
}

func (l *lateAcceptListener) Addr() net.Addr { return l.conn.LocalAddr() }

func TestStopClosesLateAcceptWithoutOpeningBackend(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client, peer := net.Pipe()
	defer func() { _ = peer.Close() }()
	listener := &lateAcceptListener{conn: client, entered: make(chan struct{}), closed: make(chan struct{})}
	m := New(nil, Options{})
	m.ctx, m.cancel = ctx, cancel
	m.listeners = []net.Listener{listener}
	var dials atomic.Int32
	m.wg.Add(1)
	go m.serve(ctx, listener, func(context.Context, string, string) (net.Conn, error) {
		dials.Add(1)
		return nil, context.Canceled
	})
	<-listener.entered
	stopped := make(chan struct{})
	go func() { m.Stop(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("Stop did not join the late accept")
	}
	if dials.Load() != 0 {
		t.Fatal("shutdown opened a new backend connection")
	}
	if len(m.conns) != 0 {
		t.Fatalf("retained %d connections after Stop", len(m.conns))
	}
	_ = peer.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := peer.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("late connection was not closed: %v", err)
	}
}

func TestHandleClosesBackendReturnedAfterCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client, peer := net.Pipe()
	defer func() { _ = peer.Close() }()
	backend, backendPeer := net.Pipe()
	defer func() { _ = backendPeer.Close() }()
	m := New(nil, Options{})
	m.wg.Add(1)
	m.handle(ctx, client, func(context.Context, string, string) (net.Conn, error) {
		cancel()
		return backend, nil
	})
	for _, conn := range []net.Conn{peer, backendPeer} {
		_ = conn.SetReadDeadline(time.Now().Add(time.Second))
		if _, err := conn.Read(make([]byte, 1)); err != io.EOF {
			t.Fatalf("connection returned after cancellation was not closed: %v", err)
		}
	}
}
