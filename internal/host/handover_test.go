// SPDX-License-Identifier: GPL-3.0-or-later

package host_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	metadatav1 "github.com/panelarr/meta/gen/panelarr/metadata/v1"
	"github.com/panelarr/meta/internal/config"
	"github.com/panelarr/meta/internal/host"
	"github.com/panelarr/meta/sdk/client"
	"github.com/panelarr/meta/sdk/plugin"
	"github.com/panelarr/meta/sdk/plugintest"
)

// profileSource is the profile in effect, which a test can change, and can
// hold back after it was read.
type profileSource struct {
	mu      sync.Mutex
	name    string
	err     error
	read    chan struct{} // closed once the held read has its value
	release chan struct{}
}

func (s *profileSource) set(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.name = name
}

func (s *profileSource) fail(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.err = err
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
	read, release, err := s.read, s.release, s.err
	s.read, s.release = nil, nil
	s.mu.Unlock()
	if read != nil {
		close(read)
		<-release
	}
	if err != nil {
		return nil, err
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
// connection is handing over the profile it read before reaches the other
// plugins at once, and the connecting one after that older profile.
func TestChangeWhileConnectingReachesThePlugin(t *testing.T) {
	ctx := context.Background()
	src := &profileSource{name: "old"}
	fake := &plugintest.Fake{Provider: "p", UsesNetworkProfiles: true}
	other := &plugintest.Fake{Provider: "other", UsesNetworkProfiles: true}
	h := newProfileHost(src, map[string]client.Client{"p": client.InProcess(fake), "other": client.InProcess(other)}, "p", "other")
	o, _ := h.Get("other")
	if err := o.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	p, _ := h.Get("p")

	read, release := src.holdNext()
	connected := in(func() { _ = p.Connect(ctx) })
	await(t, "the connection to read", read)
	src.set("new")
	changed := in(func() { h.PushProfiles(ctx) })
	overtake(changed)
	if got := lastProfile(other); got != "new" {
		t.Errorf("while the first plugin connects, the other has %q", got)
	}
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

// TestUnansweredHandoverEnds: a handover that is never answered ends, and
// the plugin gets later changes.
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
	if err := p.Connect(ctx); err != nil {
		t.Fatal(err)
	}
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
	select {
	case slow.release <- struct{}{}:
	case <-connected:
		t.Fatal("the handover ended with its caller")
	case <-time.After(5 * time.Second):
		t.Fatal("timed out releasing the handover")
	}
	await(t, "the connection", connected)
	if got := lastProfile(fake); got != "vpn" {
		t.Fatalf("the plugin has %q", got)
	}
}

// picky is a plugin connection that can be told to refuse profiles, and
// records when it is closed.
type picky struct {
	client.Client
	refuse *atomic.Pointer[error]
	closed *atomic.Int32
}

func newPicky(f *plugintest.Fake) picky {
	return picky{Client: client.InProcess(f), refuse: &atomic.Pointer[error]{}, closed: &atomic.Int32{}}
}

func (c picky) SetNetworkProfile(ctx context.Context, np *metadatav1.NetworkProfile) error {
	if err := c.refuse.Load(); err != nil {
		return *err
	}
	return c.Client.SetNetworkProfile(ctx, np)
}

func (c picky) Close() error {
	c.closed.Add(1)
	return c.Client.Close()
}

// wantDown checks that the provider is reported down for the given reason.
func wantDown(t *testing.T, p *host.Provider, reason string) {
	t.Helper()
	if s, msg := p.Health(); s != metadatav1.HealthStatus_HEALTH_STATUS_DOWN || !strings.Contains(msg, reason) {
		t.Fatalf("health %v %q, want down with %q", s, msg, reason)
	}
}

// TestFailedHandoverFailsTheConnection: a new connection is not used when
// its plugin didn't get the profile, whatever the reason.
func TestFailedHandoverFailsTheConnection(t *testing.T) {
	rejected := plugin.ErrInvalidArgument("unsupported proxy")
	for name, tc := range map[string]struct {
		refuse, read error
		reason       string
	}{
		"rejected profile":            {refuse: rejected, reason: "unsupported proxy"},
		"failed read":                 {read: errors.New("database is restarting"), reason: "database is restarting"},
		"plugin that gives up sooner": {refuse: context.DeadlineExceeded, reason: "deadline exceeded"},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			src := &profileSource{name: "vpn"}
			fake := &plugintest.Fake{Provider: "p", UsesNetworkProfiles: true}
			c := newPicky(fake)
			if tc.refuse != nil {
				c.refuse.Store(&tc.refuse)
			}
			src.fail(tc.read)
			h := newProfileHost(src, map[string]client.Client{"p": c}, "p")
			p, _ := h.Get("p")

			if err := p.Connect(ctx); !errors.Is(err, host.ErrNotConnected) {
				t.Fatalf("Connect: %v", err)
			}
			wantDown(t, p, tc.reason)
			if c.closed.Load() != 1 {
				t.Fatal("the connection was not closed")
			}

			c.refuse.Store(nil)
			src.fail(nil)
			if err := p.Connect(ctx); err != nil {
				t.Fatal(err)
			}
			if got := lastProfile(fake); got != "vpn" {
				t.Fatalf("the plugin has %q", got)
			}
		})
	}
}

// TestFailedHandoverDropsALiveConnection: a plugin that didn't get a change
// is no longer used; it is connected anew, with the profile first.
func TestFailedHandoverDropsALiveConnection(t *testing.T) {
	ctx := context.Background()
	src := &profileSource{name: "direct"}
	fake := &plugintest.Fake{Provider: "p", UsesNetworkProfiles: true}
	c := newPicky(fake)
	h := newProfileHost(src, map[string]client.Client{"p": c}, "p")
	p, _ := h.Get("p")
	if err := p.Connect(ctx); err != nil {
		t.Fatal(err)
	}

	refusal := errors.New("unsupported proxy")
	c.refuse.Store(&refusal)
	src.set("vpn")
	h.PushProfiles(ctx)
	wantDown(t, p, "unsupported proxy")
	if c.closed.Load() != 1 {
		t.Fatal("the connection was not dropped")
	}
	if err := p.Connect(ctx); !errors.Is(err, host.ErrNotConnected) {
		t.Fatalf("Connect: %v", err)
	}

	c.refuse.Store(nil)
	if err := p.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	if got := lastProfile(fake); got != "vpn" {
		t.Fatalf("the plugin has %q", got)
	}
}

// slowHealth is a plugin connection whose next health answer can be held
// back.
type slowHealth struct {
	picky
	hold    *atomic.Bool
	entered chan struct{}
	release chan struct{}
}

func newSlowHealth(f *plugintest.Fake) slowHealth {
	return slowHealth{picky: newPicky(f), hold: &atomic.Bool{}, entered: make(chan struct{}), release: make(chan struct{})}
}

func (c slowHealth) Health(ctx context.Context) (*metadatav1.HealthResponse, error) {
	if c.hold.CompareAndSwap(true, false) {
		close(c.entered)
		<-c.release
	}
	return c.picky.Health(ctx)
}

// TestHealthAnswerFromADroppedConnection: an answer that arrives after a
// failed handover dropped the connection doesn't report the plugin as up.
func TestHealthAnswerFromADroppedConnection(t *testing.T) {
	ctx := context.Background()
	src := &profileSource{name: "direct"}
	c := newSlowHealth(&plugintest.Fake{Provider: "p", UsesNetworkProfiles: true})
	h := newProfileHost(src, map[string]client.Client{"p": c}, "p")
	p, _ := h.Get("p")
	if err := p.Connect(ctx); err != nil {
		t.Fatal(err)
	}

	c.hold.Store(true)
	var probeErr error
	probed := in(func() { probeErr = p.Probe(ctx) })
	await(t, "the health call", c.entered)
	refusal := errors.New("unsupported proxy")
	c.refuse.Store(&refusal)
	h.PushProfiles(ctx)
	close(c.release)
	await(t, "the probe", probed)

	if !errors.Is(probeErr, host.ErrNotConnected) {
		t.Fatalf("Probe: %v", probeErr)
	}
	wantDown(t, p, "unsupported proxy")
}

// TestRejectingPluginIsRetriedWithBackoff: a plugin that keeps rejecting its
// profile is not reconnected over and over.
func TestRejectingPluginIsRetriedWithBackoff(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	src := &profileSource{name: "vpn"}
	c := newPicky(&plugintest.Fake{Provider: "p", UsesNetworkProfiles: true})
	refusal := errors.New("unsupported proxy")
	c.refuse.Store(&refusal)
	h := newProfileHost(src, map[string]client.Client{"p": c}, "p")
	h.Start(ctx, time.Millisecond)

	time.Sleep(1500 * time.Millisecond)
	// Each failed connection is closed: one at once, one a second later.
	if n := c.closed.Load(); n < 1 || n > 2 {
		t.Fatalf("%d connections in 1.5 s", n)
	}
	p, _ := h.Get("p")
	wantDown(t, p, "unsupported proxy")
}

// TestHealthMessageHidesTheProxyPassword: a plugin that quotes what it was
// sent doesn't put the password into its health message or the error.
func TestHealthMessageHidesTheProxyPassword(t *testing.T) {
	const user, pw = "made-up-user", `p@ss w"rd/é<`
	proxy := func(userinfo *url.Userinfo) string {
		return (&url.URL{Scheme: "http", User: userinfo, Host: "proxy.invalid:8888"}).String()
	}
	// Some encoders write the escapes in lower case, some mix.
	lower := regexp.MustCompile(`%..`).ReplaceAllStringFunc(url.QueryEscape(pw), strings.ToLower)
	mixed := strings.Replace(url.PathEscape(pw), "%2F", "%2f", 1)
	lowerURL := strings.ReplaceAll(proxy(url.UserPassword(user, pw)), "%2F", "%2f")
	asJSON, err := json.Marshal(pw)
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct{ quoted, secret string }{
		"as it is":        {"bad password " + pw, pw},
		"query encoded":   {"bad password " + url.QueryEscape(pw), url.QueryEscape(pw)},
		"path encoded":    {"bad password " + url.PathEscape(pw), url.PathEscape(pw)},
		"lower-case":      {"bad password " + lower, lower},
		"mixed case":      {"bad password " + mixed, mixed},
		"lower-case URL":  {"cannot use " + lowerURL, user},
		"quoted":          {fmt.Sprintf("bad password %q", pw), strings.Trim(strconv.Quote(pw), `"`)},
		"quoted as ASCII": {fmt.Sprintf("bad password %+q", pw), strings.Trim(strconv.QuoteToASCII(pw), `"`)},
		"JSON":            {"bad password " + string(asJSON), string(asJSON[1 : len(asJSON)-1])},
		"proxy URL":       {"cannot use " + proxy(url.UserPassword(user, pw)), user},
		"unencoded URL":   {"cannot use http://" + user + ":" + pw + "@proxy.invalid", user},
		"quoted URL":      {fmt.Sprintf("cannot use %q", "http://"+user+":"+pw+"@proxy.invalid"), user},
	} {
		t.Run(name, func(t *testing.T) {
			c := newPicky(&plugintest.Fake{Provider: "p", UsesNetworkProfiles: true})
			refusal := errors.New(tc.quoted)
			c.refuse.Store(&refusal)
			h := newProfileHost(&profileSource{}, map[string]client.Client{"p": c}, "p")
			h.SetProfileSource(func(context.Context, string) (*metadatav1.NetworkProfile, error) {
				return &metadatav1.NetworkProfile{Proxy: &metadatav1.Proxy{Username: user, Password: pw}}, nil
			})
			p, _ := h.Get("p")
			err := p.Connect(context.Background())
			_, msg := p.Health()
			if err == nil || strings.Contains(err.Error(), tc.secret) || strings.Contains(msg, tc.secret) || !strings.Contains(msg, "***") {
				t.Fatalf("Connect: %v, health %q", err, msg)
			}
		})
	}
}

// TestShutdownDoesNotWaitForAHandover: closing the host, or stopping its
// handovers, ends one that isn't answered, on a new connection and on a live
// one.
func TestShutdownDoesNotWaitForAHandover(t *testing.T) {
	for name, end := range map[string]func(*host.Host){"close": (*host.Host).Close, "stop": (*host.Host).StopHandovers} {
		for _, live := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s,live=%v", name, live), func(t *testing.T) {
				ctx := context.Background()
				slow, _ := newHanging(t, "slow")
				h := newProfileHost(&profileSource{name: "vpn"}, map[string]client.Client{"slow": slow}, "slow")
				p, _ := h.Get("slow")
				if live {
					if err := p.Connect(ctx); err != nil {
						t.Fatal(err)
					}
				}
				slow.hang.Store(true)
				under := in(func() {
					if live {
						h.PushProfiles(ctx)
					} else {
						_ = p.Connect(ctx)
					}
				})
				await(t, "the handover", slow.entered)

				// Well within the 30 s a handover may take.
				await(t, "the shutdown", in(func() { end(h) }))
				await(t, "the handover to end", under)
				slow.hang.Store(false)
				err := p.Connect(ctx)
				if name == "close" && err != nil {
					t.Fatalf("Connect after Close: %v", err)
				}
				// Stopped for good: nothing is used without its profile.
				if name == "stop" && !errors.Is(err, host.ErrNotConnected) {
					t.Fatalf("Connect after StopHandovers: %v", err)
				}
			})
		}
	}
}

// TestCloseClosesAConnectionBeingSetUp: a connection that is still being set
// up when the host closes doesn't stay open.
func TestCloseClosesAConnectionBeingSetUp(t *testing.T) {
	ctx := context.Background()
	c := newSlowHealth(&plugintest.Fake{Provider: "p"})
	c.hold.Store(true)
	h := newProfileHost(&profileSource{}, map[string]client.Client{"p": c}, "p")
	p, _ := h.Get("p")

	connected := in(func() { _ = p.Connect(ctx) })
	await(t, "the health call", c.entered)
	closed := in(h.Close)
	overtake(closed)
	close(c.release)
	await(t, "the connection", connected)
	await(t, "Close", closed)
	if c.closed.Load() != 1 {
		t.Fatal("the connection was left open")
	}
}
