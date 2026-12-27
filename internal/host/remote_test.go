// SPDX-License-Identifier: GPL-3.0-or-later

package host_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"

	metadatav1 "github.com/panelarr/meta/gen/panelarr/metadata/v1"
	"github.com/panelarr/meta/internal/config"
	"github.com/panelarr/meta/internal/host"
	"github.com/panelarr/meta/sdk/plugin"
	"github.com/panelarr/meta/sdk/plugintest"
)

// served is a plugin reached over the network, which unlike a managed one
// stays reachable when meta closes its connection. It can be told to refuse
// profiles and to hold its calls.
type served struct {
	*plugintest.Fake
	refuse  atomic.Bool
	hold    atomic.Bool
	gets    atomic.Int32
	per     time.Duration // one lookup per this long; 0: no limit
	entered chan struct{}
	release chan struct{}
}

func (s *served) GetInfo(ctx context.Context, req *metadatav1.GetInfoRequest) (*metadatav1.GetInfoResponse, error) {
	res, err := s.Fake.GetInfo(ctx, req)
	for _, in := range res.GetInfo().GetIngestions() {
		if in.GetKind() == plugin.KindLookup {
			in.Limits = nil
			if s.per > 0 {
				in.Limits = &metadatav1.Limits{RateLimits: []*metadatav1.RateLimit{{Operation: "*", Requests: 1, Per: durationpb.New(s.per)}}}
			}
		}
	}
	return res, err
}

func (s *served) SetNetworkProfile(ctx context.Context, req *metadatav1.SetNetworkProfileRequest) (*metadatav1.SetNetworkProfileResponse, error) {
	if s.refuse.Load() {
		return nil, plugin.ErrInvalidArgument("unsupported proxy")
	}
	return s.Fake.SetNetworkProfile(ctx, req)
}

// wait holds a call until release, when told to.
func (s *served) wait(ctx context.Context) error {
	if !s.hold.Load() {
		return nil
	}
	s.entered <- struct{}{}
	select {
	case <-s.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *served) Get(ctx context.Context, req *metadatav1.GetRequest) (*metadatav1.GetResponse, error) {
	s.gets.Add(1)
	if err := s.wait(ctx); err != nil {
		return nil, err
	}
	return s.Fake.Get(ctx, req)
}

func (s *served) Search(ctx context.Context, req *metadatav1.SearchRequest) (*metadatav1.SearchResponse, error) {
	if err := s.wait(ctx); err != nil {
		return nil, err
	}
	return s.Fake.Search(ctx, req)
}

func (s *served) Sync(ctx context.Context, req *metadatav1.SyncRequest, send plugin.SendFunc) error {
	return s.Fake.Sync(ctx, req, func(ev *metadatav1.SyncResponse) error {
		if ev.GetFinished() != nil {
			if err := s.wait(ctx); err != nil {
				return err
			}
		}
		return send(ev)
	})
}

// prepare fills s in: a plugin named p with one record.
func (s *served) prepare() *served {
	s.Fake = &plugintest.Fake{Provider: "p", UsesNetworkProfiles: true}
	s.Entries = []*metadatav1.ProviderEntry{s.Entry("1", "First Light")}
	s.entered, s.release = make(chan struct{}, 3), make(chan struct{})
	return s
}

// address is where a plugin is served. Serving another one there is what a
// host sees of a restart.
type address struct {
	url     string
	handler atomic.Pointer[http.Handler]
}

func newAddress(t *testing.T) *address {
	t.Helper()
	l, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	a := &address{url: "http://" + l.Addr().String()}
	srv := plugin.NewHTTPServer(&plugintest.Fake{}, "")
	srv.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { (*a.handler.Load()).ServeHTTP(w, r) })
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { _ = srv.Close() })
	return a
}

func (a *address) serve(h http.Handler)        { a.handler.Store(&h) }
func (a *address) servePlugin(p plugin.Plugin) { a.serve(plugin.NewHandler(p, "")) }

// newHost returns a host for the plugin p at a, not connected yet.
func newHost(t *testing.T, a *address, connect bool, log io.Writer) (*host.Host, *host.Provider) {
	t.Helper()
	cfg := config.Default()
	cfg.Providers = []config.Provider{{
		ID: "p", Remote: &config.Remote{URL: a.url, Connect: connect}, Settings: map[string]any{"greeting": "hi"},
	}}
	h := host.New(cfg, nil, slog.New(slog.NewTextHandler(log, nil)), nil)
	h.SetProfileSource(func(context.Context, string) (*metadatav1.NetworkProfile, error) {
		return &metadatav1.NetworkProfile{Name: "vpn", Proxy: &metadatav1.Proxy{Url: "http://proxy.invalid:8888"}}, nil
	})
	t.Cleanup(h.Close)
	p, _ := h.Get("p")
	return h, p
}

// serve runs s and returns a host connected to it.
func serve(t *testing.T, s *served, connect bool) (*host.Host, *host.Provider) {
	t.Helper()
	a := newAddress(t)
	a.servePlugin(s.prepare())
	h, p := newHost(t, a, connect, io.Discard)
	if err := p.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	return h, p
}

// overBoth runs a test over both protocols meta speaks to remote plugins.
func overBoth(t *testing.T, test func(t *testing.T, connect bool)) {
	t.Helper()
	t.Run("grpc", func(t *testing.T) { test(t, false) })
	t.Run("connect", func(t *testing.T) { test(t, true) })
}

// wantEnded checks that a call was ended by the failed handover, without
// looking cancelled by its caller.
func wantEnded(t *testing.T, what string, err error) {
	t.Helper()
	if !errors.Is(err, host.ErrNotConnected) || errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "unsupported proxy") {
		t.Errorf("%s: %v", what, err)
	}
}

func drain(s interface {
	Recv() (*metadatav1.SyncResponse, error)
}) (finished bool, err error) {
	for {
		ev, err := s.Recv()
		if errors.Is(err, io.EOF) {
			return finished, nil
		}
		if err != nil {
			return finished, err
		}
		finished = finished || ev.GetFinished() != nil
	}
}

type calls struct {
	get, search, sync <-chan struct{}
	getErr            error
	searchErr         error
	syncErr           error
	finished          bool
}

// hold starts a lookup, a search and a sync, and returns once the plugin
// holds all three.
func hold(t *testing.T, s *served, p *host.Provider) *calls {
	t.Helper()
	ctx := context.Background()
	s.hold.Store(true)
	stream, release, err := p.Sync(ctx, &metadatav1.SyncRequest{Kind: plugin.KindDump})
	if err != nil {
		t.Fatal(err)
	}
	c := &calls{}
	c.sync = in(func() {
		defer release()
		defer func() { _ = stream.Close() }()
		c.finished, c.syncErr = drain(stream)
	})
	c.get = in(func() { _, c.getErr = p.Get(ctx, s.Ref("1")) })
	c.search = in(func() { _, c.searchErr = p.Search(ctx, &metadatav1.SearchRequest{Query: "light"}) })
	for range 3 {
		await(t, "the calls to reach the plugin", s.entered)
	}
	return c
}

// TestFailedHandoverEndsRunningCalls: what runs on a remote plugin ends
// when it doesn't take a change.
func TestFailedHandoverEndsRunningCalls(t *testing.T) {
	overBoth(t, func(t *testing.T, connect bool) {
		s := &served{}
		h, p := serve(t, s, connect)
		t.Cleanup(func() { close(s.release) })
		c := hold(t, s, p)

		s.refuse.Store(true)
		h.PushProfiles(context.Background())
		await(t, "the lookup to end", c.get)
		await(t, "the search to end", c.search)
		await(t, "the sync to end", c.sync)
		wantEnded(t, "lookup", c.getErr)
		wantEnded(t, "search", c.searchErr)
		wantEnded(t, "sync", c.syncErr)
	})
}

// TestTakenHandoverLeavesRunningCalls: a change the plugin takes doesn't
// end what is running on it.
func TestTakenHandoverLeavesRunningCalls(t *testing.T) {
	overBoth(t, func(t *testing.T, connect bool) {
		s := &served{}
		h, p := serve(t, s, connect)
		c := hold(t, s, p)

		h.PushProfiles(context.Background())
		close(s.release)
		await(t, "the lookup", c.get)
		await(t, "the search", c.search)
		await(t, "the sync", c.sync)
		if c.getErr != nil || c.searchErr != nil || c.syncErr != nil || !c.finished {
			t.Fatalf("lookup %v, search %v, sync %v (finished %v)", c.getErr, c.searchErr, c.syncErr, c.finished)
		}
	})
}

// TestFailedHandoverStopsWaitingCalls: a call still waiting for the rate
// limit when the plugin doesn't take a change never reaches it.
func TestFailedHandoverStopsWaitingCalls(t *testing.T) {
	overBoth(t, func(t *testing.T, connect bool) {
		ctx := context.Background()
		s := &served{per: time.Second}
		h, p := serve(t, s, connect)
		if _, err := p.Get(ctx, s.Ref("1")); err != nil {
			t.Fatal(err)
		}

		var err error
		waiting := in(func() { _, err = p.Get(ctx, s.Ref("1")) })
		// Time to start waiting for the next turn, a second after the first.
		time.Sleep(200 * time.Millisecond)
		s.refuse.Store(true)
		h.PushProfiles(ctx)
		await(t, "the waiting lookup", waiting)
		wantEnded(t, "lookup", err)
		if n := s.gets.Load(); n != 1 {
			t.Fatalf("the plugin got %d lookups", n)
		}
	})
}
