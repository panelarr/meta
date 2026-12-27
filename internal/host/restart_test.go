// SPDX-License-Identifier: GPL-3.0-or-later

package host_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect"

	metadatav1 "github.com/panelarr/meta/gen/panelarr/metadata/v1"
	"github.com/panelarr/meta/gen/panelarr/metadata/v1/metadatav1connect"
	"github.com/panelarr/meta/internal/host"
	"github.com/panelarr/meta/sdk/plugin"
	"github.com/panelarr/meta/sdk/plugintest"
)

// run is one run of the plugin p. It notes the calls that reach it before it
// has its settings and its profile.
type run struct {
	*served
	id     string
	mu     sync.Mutex
	infos  int
	set    bool
	bare   []string
	lookup atomic.Int32
	// after is called when a method has done its work.
	after func(method string)
	// fail is the method that fails, "" for none.
	fail atomic.Pointer[string]
}

func newRun(id string) *run {
	return &run{served: (&served{}).prepare(), id: id, after: func(string) {}}
}

func (r *run) failing(method string) { r.fail.Store(&method) }

func (r *run) failed(method string) error {
	if m := r.fail.Load(); m != nil && *m == method {
		return plugin.ErrInvalidArgument("%s is broken", method)
	}
	return nil
}

func (r *run) GetInfo(ctx context.Context, req *metadatav1.GetInfoRequest) (*metadatav1.GetInfoResponse, error) {
	r.mu.Lock()
	r.infos++
	r.mu.Unlock()
	if err := r.failed("GetInfo"); err != nil {
		return nil, err
	}
	return r.served.GetInfo(ctx, req)
}

func (r *run) Health(context.Context, *metadatav1.HealthRequest) (*metadatav1.HealthResponse, error) {
	if err := r.failed("Health"); err != nil {
		return nil, err
	}
	defer r.after("Health")
	return &metadatav1.HealthResponse{Status: metadatav1.HealthStatus_HEALTH_STATUS_OK, InstanceId: r.id}, nil
}

func (r *run) SetSettings(ctx context.Context, req *metadatav1.SetSettingsRequest) (*metadatav1.SetSettingsResponse, error) {
	if err := r.failed("SetSettings"); err != nil {
		return nil, err
	}
	defer r.after("SetSettings")
	r.mu.Lock()
	r.set = true
	r.mu.Unlock()
	return r.served.SetSettings(ctx, req)
}

func (r *run) SetNetworkProfile(ctx context.Context, req *metadatav1.SetNetworkProfileRequest) (*metadatav1.SetNetworkProfileResponse, error) {
	defer r.after("SetNetworkProfile")
	return r.served.SetNetworkProfile(ctx, req)
}

func (r *run) use(method string) {
	profile := lastProfile(r.Fake)
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.set || profile != "vpn" {
		r.bare = append(r.bare, fmt.Sprintf("%s (settings %v, profile %q)", method, r.set, profile))
	}
}

func (r *run) Get(ctx context.Context, req *metadatav1.GetRequest) (*metadatav1.GetResponse, error) {
	r.use("Get")
	return r.served.Get(ctx, req)
}

func (r *run) Search(ctx context.Context, req *metadatav1.SearchRequest) (*metadatav1.SearchResponse, error) {
	r.use("Search")
	return r.served.Search(ctx, req)
}

func (r *run) Sync(ctx context.Context, req *metadatav1.SyncRequest, send plugin.SendFunc) error {
	r.use("Sync")
	return r.served.Sync(ctx, req, send)
}

// wantSetUp checks that r was set up n times, and before anything else.
func (r *run) wantSetUp(t *testing.T, n int) {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.bare) != 0 {
		t.Errorf("%s: used before it was set up: %v", r.id, r.bare)
	}
	if !r.set || r.infos != n {
		t.Errorf("%s: set up %d times (settings %v), want %d", r.id, r.infos, r.set, n)
	}
}

// operations are the ways meta uses a plugin.
var operations = map[string]func(p *host.Provider) error{
	"lookup": func(p *host.Provider) error {
		_, err := p.Get(context.Background(), &metadatav1.ExternalId{Provider: "p", Id: "1"})
		return err
	},
	"search": func(p *host.Provider) error {
		_, err := p.Search(context.Background(), &metadatav1.SearchRequest{Query: "light"})
		return err
	},
	"sync": func(p *host.Provider) error {
		stream, release, err := p.Sync(context.Background(), &metadatav1.SyncRequest{Kind: plugin.KindDump})
		if err != nil {
			return err
		}
		defer release()
		defer func() { _ = stream.Close() }()
		upserts := 0
		for {
			ev, err := stream.Recv()
			if errors.Is(err, io.EOF) {
				if upserts != 1 {
					return fmt.Errorf("%d records", upserts)
				}
				return nil
			}
			if err != nil {
				return err
			}
			if ev.GetUpsert() != nil {
				upserts++
			}
		}
	},
}

// overAll runs a test for each operation over both protocols.
func overAll(t *testing.T, test func(t *testing.T, overConnect bool, use func(*host.Provider) error)) {
	t.Helper()
	overBoth(t, func(t *testing.T, overConnect bool) {
		for name, use := range operations {
			t.Run(name, func(t *testing.T) { test(t, overConnect, use) })
		}
	})
}

// connected serves first and returns a host connected to it.
func connected(t *testing.T, first *run, overConnect bool) (*address, *host.Host, *host.Provider) {
	t.Helper()
	a := newAddress(t)
	a.servePlugin(first)
	h, p := newHost(t, a, overConnect, io.Discard)
	if err := p.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	first.wantSetUp(t, 1)
	return a, h, p
}

// TestRestartBetweenHealthChecks: the first use of a restarted plugin finds
// it with its settings and profile, before any health check saw the restart.
func TestRestartBetweenHealthChecks(t *testing.T) {
	overAll(t, func(t *testing.T, overConnect bool, use func(*host.Provider) error) {
		a, _, p := connected(t, newRun("first"), overConnect)
		second := newRun("second")
		a.servePlugin(second)
		if err := use(p); err != nil {
			t.Fatal(err)
		}
		second.wantSetUp(t, 1)
		if err := use(p); err != nil {
			t.Fatal(err)
		}
		second.wantSetUp(t, 1)
	})
}

// TestRestartDuringSetup: a plugin that restarts at any point of its setup is
// set up from the start.
func TestRestartDuringSetup(t *testing.T) {
	for _, point := range []string{"Health", "SetSettings", "SetNetworkProfile"} {
		t.Run(point, func(t *testing.T) {
			overAll(t, func(t *testing.T, overConnect bool, use func(*host.Provider) error) {
				a, _, p := connected(t, newRun("first"), overConnect)
				second, third := newRun("second"), newRun("third")
				var once sync.Once
				second.after = func(method string) {
					if method == point {
						once.Do(func() { a.servePlugin(third) })
					}
				}
				a.servePlugin(second)
				if err := use(p); err != nil {
					t.Fatal(err)
				}
				third.wantSetUp(t, 1)
				if len(second.bare) != 0 {
					t.Errorf("the second run was used: %v", second.bare)
				}
			})
		})
	}
}

// TestPluginThatKeepsRestarting: meta gives up after one repetition, without
// having used the plugin.
func TestPluginThatKeepsRestarting(t *testing.T) {
	overAll(t, func(t *testing.T, overConnect bool, use func(*host.Provider) error) {
		a, _, p := connected(t, newRun("first"), overConnect)
		var runs []*run
		var next func()
		next = func() {
			r := newRun(fmt.Sprintf("run %d", len(runs)))
			r.after = func(method string) {
				if method == "SetNetworkProfile" {
					next()
				}
			}
			runs = append(runs, r)
			a.servePlugin(r)
		}
		next()
		if err := use(p); !errors.Is(err, host.ErrNotConnected) {
			t.Fatalf("got %v", err)
		}
		wantDown(t, p, "restarted")
		if len(runs) != 3 {
			t.Errorf("%d restarts, want 3: one per setup and the last", len(runs))
		}
		for _, r := range runs {
			if len(r.bare) != 0 {
				t.Errorf("%s was used: %v", r.id, r.bare)
			}
		}
	})
}

// refusing answers every lookup as if it had restarted.
type refusing struct{ *run }

func (r refusing) Get(context.Context, *metadatav1.GetRequest) (*metadatav1.GetResponse, error) {
	r.lookup.Add(1)
	return nil, plugin.ErrInstanceChanged()
}

// TestRefusedCallIsRepeatedOnce: also when each setup succeeds.
func TestRefusedCallIsRepeatedOnce(t *testing.T) {
	overBoth(t, func(t *testing.T, overConnect bool) {
		r := refusing{newRun("only")}
		a := newAddress(t)
		a.servePlugin(r)
		_, p := newHost(t, a, overConnect, io.Discard)
		if err := operations["lookup"](p); !errors.Is(err, host.ErrNotConnected) {
			t.Fatalf("got %v", err)
		}
		if n := r.lookup.Load(); n != 2 {
			t.Errorf("%d lookups, want 2", n)
		}
		r.wantSetUp(t, 2)
	})
}

// TestConcurrentCallsAfterARestart: they share one setup.
func TestConcurrentCallsAfterARestart(t *testing.T) {
	overBoth(t, func(t *testing.T, overConnect bool) {
		a, _, p := connected(t, newRun("first"), overConnect)
		second := newRun("second")
		a.servePlugin(second)
		var wg sync.WaitGroup
		for range 5 {
			for name, use := range operations {
				wg.Go(func() {
					if err := use(p); err != nil {
						t.Errorf("%s: %v", name, err)
					}
				})
			}
		}
		wg.Wait()
		second.wantSetUp(t, 1)
	})
}

// TestHealthCheckSetsARestartedPluginUp: without waiting for a call.
func TestHealthCheckSetsARestartedPluginUp(t *testing.T) {
	overBoth(t, func(t *testing.T, overConnect bool) {
		a, _, p := connected(t, newRun("first"), overConnect)
		p.CheckHealth(context.Background())
		second := newRun("second")
		a.servePlugin(second)
		p.CheckHealth(context.Background())
		second.wantSetUp(t, 1)
		if got := lastProfile(second.Fake); got != "vpn" {
			t.Fatalf("the plugin has %q", got)
		}
		p.CheckHealth(context.Background())
		second.wantSetUp(t, 1)
	})
}

// TestProfileChangeFindsARestart: a plugin that gets a new profile right
// after a restart gets its settings back too.
func TestProfileChangeFindsARestart(t *testing.T) {
	overBoth(t, func(t *testing.T, overConnect bool) {
		a, h, p := connected(t, newRun("first"), overConnect)
		second := newRun("second")
		a.servePlugin(second)
		h.PushProfiles(context.Background())
		second.wantSetUp(t, 1)
		if s, msg := p.Health(); s != metadatav1.HealthStatus_HEALTH_STATUS_OK {
			t.Fatalf("health %v %q", s, msg)
		}
	})
}

// predating is a plugin built before instance IDs: it gives none, and ignores
// the header that names one.
type predating struct {
	*plugintest.Fake
	named atomic.Int32 // calls that named an instance
}

func answer[Req, Res any](ctx context.Context, p *predating, r *connect.Request[Req], f func(context.Context, *Req) (*Res, error)) (*connect.Response[Res], error) {
	if len(r.Header().Values(plugin.ExpectInstanceHeader)) > 0 {
		p.named.Add(1)
	}
	res, err := f(ctx, r.Msg)
	if err != nil {
		return nil, plugin.ToConnectError(err)
	}
	return connect.NewResponse(res), nil
}

type predatingHandler struct {
	metadatav1connect.UnimplementedMetadataPluginServiceHandler
	p *predating
}

func (h predatingHandler) GetInfo(ctx context.Context, r *connect.Request[metadatav1.GetInfoRequest]) (*connect.Response[metadatav1.GetInfoResponse], error) {
	return answer(ctx, h.p, r, h.p.GetInfo)
}

func (h predatingHandler) Health(context.Context, *connect.Request[metadatav1.HealthRequest]) (*connect.Response[metadatav1.HealthResponse], error) {
	return connect.NewResponse(&metadatav1.HealthResponse{Status: metadatav1.HealthStatus_HEALTH_STATUS_OK}), nil
}

func (h predatingHandler) SetSettings(ctx context.Context, r *connect.Request[metadatav1.SetSettingsRequest]) (*connect.Response[metadatav1.SetSettingsResponse], error) {
	return answer(ctx, h.p, r, h.p.SetSettings)
}

func (h predatingHandler) SetNetworkProfile(ctx context.Context, r *connect.Request[metadatav1.SetNetworkProfileRequest]) (*connect.Response[metadatav1.SetNetworkProfileResponse], error) {
	return answer(ctx, h.p, r, h.p.SetNetworkProfile)
}

func (h predatingHandler) Get(ctx context.Context, r *connect.Request[metadatav1.GetRequest]) (*connect.Response[metadatav1.GetResponse], error) {
	return answer(ctx, h.p, r, h.p.Get)
}

// TestPluginWithoutAnInstanceID: it works as before, with a warning when it
// has a proxy to lose, and its update is noticed.
func TestPluginWithoutAnInstanceID(t *testing.T) {
	overBoth(t, func(t *testing.T, overConnect bool) {
		f := &plugintest.Fake{Provider: "p", UsesNetworkProfiles: true}
		f.Entries = []*metadatav1.ProviderEntry{f.Entry("1", "First Light")}
		old := &predating{Fake: f}
		_, handler := metadatav1connect.NewMetadataPluginServiceHandler(predatingHandler{p: old})
		a := newAddress(t)
		a.serve(handler)
		var log bytes.Buffer
		_, p := newHost(t, a, overConnect, &log)
		if err := operations["lookup"](p); err != nil {
			t.Fatal(err)
		}
		p.CheckHealth(context.Background())
		if err := operations["lookup"](p); err != nil {
			t.Fatal(err)
		}
		if n := old.named.Load(); n != 0 {
			t.Errorf("%d calls named an instance", n)
		}
		if n := len(old.Profiles()); n != 1 {
			t.Errorf("%d handovers, want 1", n)
		}
		if n := strings.Count(log.String(), "gives no instance ID"); n != 1 {
			t.Errorf("%d warnings, want 1:\n%s", n, log.String())
		}

		updated := newRun("updated")
		a.servePlugin(updated)
		p.CheckHealth(context.Background())
		updated.wantSetUp(t, 1)
	})
}

// TestFailedReconnectEndsRunningCalls: wherever the setup of a new connection
// fails, what still runs on the one before ends.
func TestFailedReconnectEndsRunningCalls(t *testing.T) {
	for _, step := range []string{"GetInfo", "Health", "SetSettings"} {
		t.Run(step, func(t *testing.T) {
			overBoth(t, func(t *testing.T, overConnect bool) {
				ctx := context.Background()
				r := newRun("only")
				_, _, p := connected(t, r, overConnect)
				t.Cleanup(func() { close(r.release) })
				c := hold(t, r.served, p)

				// A failed health check drops the connection, and leaves the
				// calls alone.
				r.failing("Health")
				p.CheckHealth(ctx)
				select {
				case <-c.sync:
					t.Fatalf("the sync ended with the health check: %v", c.syncErr)
				default:
				}
				r.failing(step)
				if err := p.Connect(ctx); !errors.Is(err, host.ErrNotConnected) {
					t.Fatalf("Connect: %v", err)
				}
				await(t, "the lookup to end", c.get)
				await(t, "the search to end", c.search)
				await(t, "the sync to end", c.sync)
				for what, err := range map[string]error{"lookup": c.getErr, "search": c.searchErr, "sync": c.syncErr} {
					if !errors.Is(err, host.ErrNotConnected) || !strings.Contains(err.Error(), step+" is broken") {
						t.Errorf("%s: %v", what, err)
					}
				}
			})
		})
	}
}

// TestReconnectGivenUpLeavesRunningCalls: a caller that goes away while meta
// reconnects says nothing about the plugin.
func TestReconnectGivenUpLeavesRunningCalls(t *testing.T) {
	overBoth(t, func(t *testing.T, overConnect bool) {
		r := newRun("only")
		_, _, p := connected(t, r, overConnect)
		c := hold(t, r.served, p)
		r.failing("Health")
		p.CheckHealth(context.Background())
		r.failing("")

		ctx, cancel := context.WithCancel(context.Background())
		r.after = func(string) { cancel() } // in the middle of the setup
		if err := p.Connect(ctx); err == nil {
			t.Log("connected before the caller gave up")
		}
		r.after = func(string) {}
		close(r.release)
		await(t, "the lookup", c.get)
		await(t, "the search", c.search)
		await(t, "the sync", c.sync)
		if c.getErr != nil || c.searchErr != nil || c.syncErr != nil || !c.finished {
			t.Fatalf("lookup %v, search %v, sync %v (finished %v)", c.getErr, c.searchErr, c.syncErr, c.finished)
		}
	})
}
