// SPDX-License-Identifier: GPL-3.0-or-later

package host_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	metadatav1 "github.com/panelarr/meta/gen/panelarr/metadata/v1"
	"github.com/panelarr/meta/internal/config"
	"github.com/panelarr/meta/internal/host"
	"github.com/panelarr/meta/sdk/client"
	"github.com/panelarr/meta/sdk/plugintest"
)

// profileSource is the profile in effect, which a test can change, and can
// hold back after it was read.
type profileSource struct {
	mu      sync.Mutex
	name    string
	read    chan struct{} // closed once the held read has its value
	release chan struct{}
}

func (s *profileSource) set(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.name = name
}

// holdNext makes the next read wait for release before it returns.
func (s *profileSource) holdNext() (read, release chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.read, s.release = make(chan struct{}), make(chan struct{})
	return s.read, s.release
}

func (s *profileSource) get(context.Context, string) (*metadatav1.NetworkProfile, error) {
	s.mu.Lock()
	np := &metadatav1.NetworkProfile{Name: s.name}
	read, release := s.read, s.release
	s.read, s.release = nil, nil
	s.mu.Unlock()
	if read != nil {
		close(read)
		<-release
	}
	return np, nil
}

// hanging is a plugin connection that, once told to, never answers a
// profile handover.
type hanging struct {
	client.Client
	hang    *atomic.Bool
	entered chan struct{}
	release chan struct{}
}

func (h hanging) SetNetworkProfile(ctx context.Context, np *metadatav1.NetworkProfile) error {
	if !h.hang.Load() {
		return h.Client.SetNetworkProfile(ctx, np)
	}
	select {
	case h.entered <- struct{}{}:
	default:
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-h.release:
		return h.Client.SetNetworkProfile(ctx, np)
	}
}

func newHanging(t *testing.T, provider string) (hanging, *plugintest.Fake) {
	t.Helper()
	fake := &plugintest.Fake{Provider: provider, UsesNetworkProfiles: true}
	h := hanging{Client: client.InProcess(fake), hang: &atomic.Bool{}, entered: make(chan struct{}, 1), release: make(chan struct{})}
	t.Cleanup(func() { close(h.release) })
	return h, fake
}

func newProfileHost(src *profileSource, clients map[string]client.Client, order ...string) *host.Host {
	cfg := config.Default()
	for _, id := range order {
		cfg.Providers = append(cfg.Providers, config.Provider{ID: id, Remote: &config.Remote{URL: "x"}})
	}
	h := host.New(cfg, nil, slog.New(slog.NewTextHandler(io.Discard, nil)), func(_ context.Context, p config.Provider, _ *slog.Logger) (client.Client, error) {
		return clients[p.ID], nil
	})
	h.SetProfileSource(src.get)
	return h
}

func lastProfile(f *plugintest.Fake) string {
	got := f.Profiles()
	if len(got) == 0 {
		return ""
	}
	return got[len(got)-1].GetName()
}

func in(f func()) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		f()
	}()
	return done
}

func await(t *testing.T, what string, c <-chan struct{}) {
	t.Helper()
	select {
	case <-c:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for " + what)
	}
}

// overtake gives a later handover the chance to get ahead of a held one: it
// returns when done closes, or after a moment if the later one is waiting
// its turn.
func overtake(done <-chan struct{}) {
	select {
	case <-done:
	case <-time.After(500 * time.Millisecond):
	}
}

// TestOlderHandoverDoesNotWin: a handover that read the profile before a
// change never reaches the plugin after the one for that change.
func TestOlderHandoverDoesNotWin(t *testing.T) {
	ctx := context.Background()
	src := &profileSource{name: "old"}
	fake := &plugintest.Fake{Provider: "p", UsesNetworkProfiles: true}
	h := newProfileHost(src, map[string]client.Client{"p": client.InProcess(fake)}, "p")
	p, _ := h.Get("p")
	if err := p.Connect(ctx); err != nil {
		t.Fatal(err)
	}

	read, release := src.holdNext()
	older := in(func() { h.PushProfiles(ctx) })
	await(t, "the older handover to read", read)
	src.set("new")
	newer := in(func() { h.PushProfiles(ctx) })
	overtake(newer)
	close(release)
	await(t, "the older handover", older)
	await(t, "the newer handover", newer)

	if got := lastProfile(fake); got != "new" {
		t.Fatalf("the plugin was left with %q", got)
	}
}

// TestChangeWhileConnectingReachesThePlugin: a change made while a
// connection is handing over the profile it read before is handed over
// after it.
func TestChangeWhileConnectingReachesThePlugin(t *testing.T) {
	ctx := context.Background()
	src := &profileSource{name: "old"}
	fake := &plugintest.Fake{Provider: "p", UsesNetworkProfiles: true}
	h := newProfileHost(src, map[string]client.Client{"p": client.InProcess(fake)}, "p")
	p, _ := h.Get("p")

	read, release := src.holdNext()
	connected := in(func() { _ = p.Connect(ctx) })
	await(t, "the connection to read", read)
	src.set("new")
	changed := in(func() { h.PushProfiles(ctx) })
	overtake(changed)
	close(release)
	await(t, "the connection", connected)
	await(t, "the change", changed)

	if got := lastProfile(fake); got != "new" {
		t.Fatalf("the plugin was left with %q", got)
	}
}

// TestHangingPluginDoesNotHoldBackOthers: a change reaches the other plugins
// while one doesn't answer its handover.
func TestHangingPluginDoesNotHoldBackOthers(t *testing.T) {
	ctx := context.Background()
	src := &profileSource{name: "old"}
	slow, _ := newHanging(t, "slow")
	fake := &plugintest.Fake{Provider: "fine", UsesNetworkProfiles: true}
	h := newProfileHost(src, map[string]client.Client{"slow": slow, "fine": client.InProcess(fake)}, "slow", "fine")
	for _, p := range h.List() {
		if err := p.Connect(ctx); err != nil {
			t.Fatal(err)
		}
	}

	slow.hang.Store(true)
	src.set("new")
	in(func() { h.PushProfiles(ctx) })
	await(t, "the slow plugin's handover", slow.entered)
	deadline := time.Now().Add(5 * time.Second)
	for lastProfile(fake) != "new" {
		if time.Now().After(deadline) {
			t.Fatalf("the other plugin has %q", lastProfile(fake))
		}
		time.Sleep(time.Millisecond)
	}
}

// TestHangingConnectionDoesNotHoldBackOthers: while a new connection waits
// for its plugin to take the profile, the provider can still be asked about
// (every change lists the providers), but nothing else uses the connection.
func TestHangingConnectionDoesNotHoldBackOthers(t *testing.T) {
	ctx := context.Background()
	src := &profileSource{name: "vpn"}
	slow, _ := newHanging(t, "slow")
	slow.hang.Store(true)
	h := newProfileHost(src, map[string]client.Client{"slow": slow}, "slow")
	p, _ := h.Get("slow")

	in(func() { _ = p.Connect(ctx) })
	await(t, "the handover", slow.entered)
	await(t, "the provider's info", in(func() { p.UsesNetworkProfiles(); p.Health() }))
	select {
	case <-in(func() { _ = p.Connect(ctx) }):
		t.Fatal("the connection was usable before the plugin had its profile")
	case <-time.After(100 * time.Millisecond):
	}
}

// TestUnansweredHandoverEnds: a plugin that never answers a handover gets
// the next change all the same.
func TestUnansweredHandoverEnds(t *testing.T) {
	ctx := context.Background()
	src := &profileSource{name: "old"}
	slow, fake := newHanging(t, "slow")
	h := newProfileHost(src, map[string]client.Client{"slow": slow}, "slow")
	h.SetPushTimeout(50 * time.Millisecond)
	p, _ := h.Get("slow")
	if err := p.Connect(ctx); err != nil {
		t.Fatal(err)
	}

	slow.hang.Store(true)
	src.set("lost")
	await(t, "the unanswered handover to end", in(func() { h.PushProfiles(ctx) }))
	slow.hang.Store(false)
	src.set("new")
	await(t, "the next handover", in(func() { h.PushProfiles(ctx) }))
	if got := lastProfile(fake); got != "new" {
		t.Fatalf("the plugin was left with %q", got)
	}
}

// TestUnansweredHandoverFailsTheConnection: a new connection whose plugin
// doesn't take the profile in time is not used without it.
func TestUnansweredHandoverFailsTheConnection(t *testing.T) {
	ctx := context.Background()
	src := &profileSource{name: "vpn"}
	slow, fake := newHanging(t, "slow")
	slow.hang.Store(true)
	h := newProfileHost(src, map[string]client.Client{"slow": slow}, "slow")
	h.SetPushTimeout(50 * time.Millisecond)
	p, _ := h.Get("slow")

	if err := p.Connect(ctx); !errors.Is(err, host.ErrNotConnected) {
		t.Fatalf("Connect: %v", err)
	}
	if s, _ := p.Health(); s != metadatav1.HealthStatus_HEALTH_STATUS_DOWN {
		t.Fatalf("health %v", s)
	}
	slow.hang.Store(false)
	if err := p.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	if got := lastProfile(fake); got != "vpn" {
		t.Fatalf("the plugin has %q", got)
	}
}

// TestConnectHandsOverForACallerThatGaveUp: the connection stays for later
// callers, so its profile is handed over even when the one that opened it
// has gone.
func TestConnectHandsOverForACallerThatGaveUp(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	src := &profileSource{name: "vpn"}
	slow, fake := newHanging(t, "p")
	slow.hang.Store(true)
	h := newProfileHost(src, map[string]client.Client{"p": slow}, "p")
	p, _ := h.Get("p")

	connected := in(func() { _ = p.Connect(ctx) })
	await(t, "the handover", slow.entered)
	cancel()
	overtake(connected)
	slow.release <- struct{}{}
	await(t, "the connection", connected)
	if got := lastProfile(fake); got != "vpn" {
		t.Fatalf("the plugin has %q", got)
	}
}
