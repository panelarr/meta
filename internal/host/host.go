// SPDX-License-Identifier: GPL-3.0-or-later

// Package host runs meta's metadata plugins: it starts managed binaries or
// connects to remote ones, applies their settings, keeps track of their
// health, and enforces the limits each plugin declares for its ingestion
// types.
package host

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/go-hclog"
	"golang.org/x/time/rate"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/structpb"

	metadatav1 "github.com/panelarr/meta/gen/panelarr/metadata/v1"
	"github.com/panelarr/meta/internal/config"
	"github.com/panelarr/meta/internal/enums"
	"github.com/panelarr/meta/internal/metrics"
	"github.com/panelarr/meta/internal/store"
	"github.com/panelarr/meta/internal/store/db"
	"github.com/panelarr/meta/sdk/client"
	"github.com/panelarr/meta/sdk/plugin"
)

// pushTimeout bounds one handover of a network profile, and what comes before
// it when a plugin is set up. Both make others wait, so one that is never
// answered must end. A call that waits for one that fails doesn't try another.
const pushTimeout = 30 * time.Second

var (
	errStopping = errors.New("meta is closing its plugin connections")
	// errRestarted is why a setup is begun again: what the plugin was sent
	// so far may be gone.
	errRestarted = errors.New("the plugin restarted while it was being set up")
)

// connection is a plugin that has been set up. Its calls name the instance
// that got the settings and the network profile, so a plugin restarted since
// refuses them instead of running them without.
type connection struct {
	client.Client
	// instance is empty for a plugin that gives no ID: its calls are not
	// checked.
	instance string
}

// as makes the calls under ctx name the connection's instance.
func (c *connection) as(ctx context.Context) context.Context {
	return client.ExpectInstance(ctx, c.instance)
}

// DialFunc connects to a provider's plugin. Tests replace it to use
// in-process plugins.
type DialFunc func(ctx context.Context, p config.Provider, log *slog.Logger) (client.Client, error)

// Dial is the default DialFunc: managed binaries through go-plugin, remote
// plugins over gRPC (or Connect when configured).
func Dial(_ context.Context, p config.Provider, log *slog.Logger) (client.Client, error) {
	if p.Managed != nil {
		return client.Managed(p.Managed.Path, client.ManagedOptions{
			Args:   p.Managed.Args,
			Env:    p.Managed.Env,
			Logger: hclogAdapter(log.With("provider", p.ID)),
		})
	}
	return client.Remote(p.Remote.URL, client.RemoteOptions{APIKey: p.Remote.APIKey, Connect: p.Remote.Connect}), nil
}

func hclogAdapter(l *slog.Logger) hclog.Logger {
	return hclog.FromStandardLogger(slog.NewLogLogger(l.Handler(), slog.LevelInfo), &hclog.LoggerOptions{Level: hclog.Info})
}

// ProfileSource returns the network profile a provider should use (nil:
// direct connection).
type ProfileSource func(ctx context.Context, provider string) (*metadatav1.NetworkProfile, error)

// Host owns the configured providers.
type Host struct {
	metrics     *metrics.Metrics
	profiles    ProfileSource
	pushTimeout time.Duration
	// hmu guards what ends profile handovers: handovers is the context they
	// run under, and stopped keeps it ended for good.
	hmu          sync.Mutex
	handovers    context.Context
	endHandovers context.CancelFunc
	stopped      bool
	st           *store.Store
	log          *slog.Logger
	dial         DialFunc
	order        []string
	providers    map[string]*Provider
}

// New prepares a host for the enabled providers in cfg. Nothing connects
// until Start or first use.
func New(cfg config.Config, st *store.Store, log *slog.Logger, dial DialFunc) *Host {
	if dial == nil {
		dial = Dial
	}
	h := &Host{st: st, log: log, dial: dial, pushTimeout: pushTimeout, providers: map[string]*Provider{}}
	h.handovers, h.endHandovers = context.WithCancel(context.Background())
	for _, pc := range cfg.Providers {
		if pc.Disabled {
			continue
		}
		h.order = append(h.order, pc.ID)
		p := &Provider{cfg: pc, host: h, log: log.With("provider", pc.ID), moved: make(chan struct{})}
		p.trust, p.distrust = context.WithCancelCause(context.Background())
		h.providers[pc.ID] = p
	}
	return h
}

// Start connects to every provider in the background, retrying failed
// connections until ctx ends, and checks health every interval.
func (h *Host) Start(ctx context.Context, interval time.Duration) {
	for _, id := range h.order {
		p := h.providers[id]
		go p.watch(ctx, interval)
	}
}

// SetMetrics records plugin calls and health in m. Call it before Start.
func (h *Host) SetMetrics(m *metrics.Metrics) { h.metrics = m }

// SetProfileSource sets where network profiles come from. Call it before
// Start.
func (h *Host) SetProfileSource(src ProfileSource) { h.profiles = src }

// ProfilesChanged is for after the integrations changed: it marks every
// connected plugin's profile as outdated before it returns, so that no call
// made from then on runs on the old one, and hands the new profiles over in
// the background.
func (h *Host) ProfilesChanged(ctx context.Context) {
	h.outdate()
	go h.handOver(ctx)
}

// PushProfiles hands every connected plugin that uses network profiles its
// current profile and waits until that is done. Plugins are served
// independently of each other. Concurrent calls are safe: a plugin takes one
// handover at a time, each reading the profile when its turn comes, so the
// last one it gets is the newest.
func (h *Host) PushProfiles(ctx context.Context) {
	h.outdate()
	h.handOver(ctx)
}

// outdate makes calls wait for a handover that starts from now on. It takes
// only mu, so a plugin that is slow to answer doesn't delay it.
func (h *Host) outdate() {
	for _, p := range h.List() {
		p.mu.Lock()
		p.wanted++
		p.mu.Unlock()
	}
}

func (h *Host) handOver(ctx context.Context) {
	var wg sync.WaitGroup
	for _, p := range h.List() {
		wg.Go(func() { p.handOverProfile(ctx) })
	}
	wg.Wait()
}

func (p *Provider) handOverProfile(ctx context.Context) {
	p.link.Lock()
	defer p.link.Unlock()
	p.mu.Lock()
	c, info, wanted := p.client, p.info, p.wanted
	p.mu.Unlock()
	if c == nil {
		return // it gets its profile when it connects
	}
	err := p.pushProfile(ctx, c, info)
	if err == nil {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.sent = wanted
		p.signalLocked()
		return
	}
	if errors.Is(err, errRestarted) {
		// It lacks its settings too.
		p.restarted(c)
		if _, err := p.connectLinked(ctx); err != nil {
			p.log.Warn("set up restarted plugin", "err", err)
		}
		return
	}
	// The plugin may be on an outdated profile: don't use it. The next
	// connection hands it over first.
	p.log.Warn("hand network profile to plugin, dropping the connection", "err", err)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.distrustLocked(err)
	p.dropLocked(c)
	p.setHealthLocked(context.WithoutCancel(ctx), metadatav1.HealthStatus_HEALTH_STATUS_DOWN, err.Error())
}

// signalLocked wakes the calls waiting for a handover.
func (p *Provider) signalLocked() {
	close(p.moved)
	p.moved = make(chan struct{})
}

// distrustLocked ends the calls and syncs running on the plugin after setting
// it up, or handing it a new profile, failed with err. Closing the connection wouldn't: a remote
// plugin's has nothing to close. It is also the answer of the calls waiting
// for the plugin.
func (p *Provider) distrustLocked(err error) {
	p.failed = true
	p.distrust(err)
	p.trust, p.distrust = context.WithCancelCause(context.Background())
}

// StopHandovers ends the profile handovers under way and fails later ones,
// so that shutting down doesn't wait for a plugin that doesn't answer.
func (h *Host) StopHandovers() {
	h.hmu.Lock()
	defer h.hmu.Unlock()
	h.stopped = true
	h.endHandovers()
}

// Close disconnects every provider (and stops managed processes), ending
// the handovers under way rather than waiting for them.
func (h *Host) Close() {
	h.hmu.Lock()
	h.endHandovers()
	h.hmu.Unlock()
	for _, p := range h.providers {
		p.disconnect()
	}
	h.hmu.Lock()
	defer h.hmu.Unlock()
	if !h.stopped {
		// A later use connects anew.
		h.handovers, h.endHandovers = context.WithCancel(context.Background())
	}
}

func (h *Host) handoverContext() context.Context {
	h.hmu.Lock()
	defer h.hmu.Unlock()
	return h.handovers
}

// Get returns a provider by ID.
func (h *Host) Get(id string) (*Provider, bool) {
	p, ok := h.providers[id]
	return p, ok
}

// List returns the providers in configuration order.
func (h *Host) List() []*Provider {
	out := make([]*Provider, 0, len(h.order))
	for _, id := range h.order {
		out = append(out, h.providers[id])
	}
	return out
}

// Empty reports whether no providers are configured.
func (h *Host) Empty() bool { return len(h.order) == 0 }

// Provider is one configured plugin.
type Provider struct {
	cfg  config.Provider
	host *Host
	log  *slog.Logger

	// link orders what sets up the plugin: connecting, disconnecting and
	// handing over its network profile. It is held across plugin calls, so
	// take it before mu, never while holding mu.
	link sync.Mutex

	// mu guards the fields below. It is never held while waiting for link.
	mu     sync.Mutex
	client *connection
	// trust is what calls to the plugin run under. A failed setup or
	// handover ends and replaces it: the plugin may be on an outdated profile, whichever
	// connection a call was made on.
	trust    context.Context
	distrust context.CancelCauseFunc
	info     *metadatav1.PluginInfo
	health   metadatav1.HealthStatus
	message  string
	// wanted counts the changes of the network profiles, and sent is the
	// count the plugin's profile was read at. While sent is behind, calls
	// wait. moved is closed, and replaced, when a call should look again.
	wanted, sent uint64
	moved        chan struct{}
	// failed says that the last setup or handover did.
	failed   bool
	limiters map[string]*rate.Limiter
	sems     map[string]chan struct{}
}

// ID is the provider key.
func (p *Provider) ID() string { return p.cfg.ID }

// Config is the provider's configuration.
func (p *Provider) Config() config.Provider { return p.cfg }

// Info is what the plugin last reported, or nil before it connected.
func (p *Provider) Info() *metadatav1.PluginInfo {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.info
}

// Health is the last known health and its message.
func (p *Provider) Health() (metadatav1.HealthStatus, string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.health, p.message
}

// CommonServiceNetworkProfile is the common service plugins declare to
// receive network profiles.
const CommonServiceNetworkProfile = "network_profile"

// UsesNetworkProfiles reports whether the plugin declares the
// network_profile common service.
func (p *Provider) UsesNetworkProfiles() bool {
	return declaresNetworkProfile(p.Info())
}

// Supports reports whether the plugin declares an ingestion kind.
func (p *Provider) Supports(kind string) bool {
	return p.ingestion(kind) != nil
}

func (p *Provider) ingestion(kind string) *metadatav1.Ingestion {
	for _, in := range p.Info().GetIngestions() {
		if in.GetKind() == kind {
			return in
		}
	}
	return nil
}

// Connect makes sure the plugin is connected.
func (p *Provider) Connect(ctx context.Context) error {
	_, err := p.conn(ctx, p.trusted())
	return err
}

// ErrNotConnected is returned while a plugin can't be reached. The error
// is an *UnavailableError naming the provider.
var ErrNotConnected = errors.New("plugin is not connected")

// UnavailableError is returned when a provider's plugin can't be reached.
// It matches ErrNotConnected.
type UnavailableError struct {
	Provider string
	Err      error
}

func (e *UnavailableError) Error() string { return e.Err.Error() }
func (e *UnavailableError) Unwrap() error { return e.Err }

func (p *Provider) unavailable(err error) error {
	return &UnavailableError{Provider: p.cfg.ID, Err: fmt.Errorf("%w: %w", ErrNotConnected, err)}
}

// conn returns a working client, connecting if needed. since is what trusted
// returned when the caller's call began.
func (p *Provider) conn(ctx, since context.Context) (*connection, error) {
	if c := p.current(); c != nil {
		return c, nil
	}
	return p.connect(ctx, since)
}

// trusted is what a call that begins now runs under: it ends with the next
// setup or handover that fails.
func (p *Provider) trusted() context.Context {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.trust
}

// missed is the answer to a call that began under since and now needs a
// connection: the failure of a setup or handover it has waited through. It is
// nil when there was none, or the plugin has been set up again after it.
func (p *Provider) missed(since context.Context) error {
	p.mu.Lock()
	failed := p.failed
	p.mu.Unlock()
	if !failed {
		return nil
	}
	return p.ended(since)
}

// current is the connection, nil when there is none.
func (p *Provider) current() *connection {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.client
}

// connect sets the plugin up, unless the call has its answer already.
func (p *Provider) connect(ctx, since context.Context) (*connection, error) {
	// Asked before waiting for link, which another setup may hold by now.
	if err := p.missed(since); err != nil {
		return nil, err
	}
	p.link.Lock()
	defer p.link.Unlock()
	if c := p.current(); c != nil {
		return c, nil
	}
	if err := p.missed(since); err != nil {
		return nil, err
	}
	return p.connectLinked(ctx)
}

// connectLinked connects to the plugin and sets it up, once more if it
// restarts meanwhile. Nothing else uses the connection before that is done.
// Callers hold link and have no connection.
func (p *Provider) connectLinked(ctx context.Context) (*connection, error) {
	raw, err := p.host.dial(ctx, p.cfg, p.log)
	if err != nil {
		return nil, p.setupFailed(ctx, err)
	}
	p.mu.Lock()
	wanted := p.wanted // a later change needs another handover
	p.mu.Unlock()
	c, h, err := p.setUp(ctx, raw)
	if errors.Is(err, errRestarted) {
		p.log.Info("plugin restarted during its setup, setting it up again")
		c, h, err = p.setUp(ctx, raw)
	}
	if err != nil {
		_ = raw.Close()
		if errors.As(err, new(*gaveUpError)) {
			return nil, p.unavailable(err)
		}
		return nil, p.setupFailed(ctx, err)
	}
	p.mu.Lock()
	p.client, p.sent, p.failed = c, wanted, false
	p.setHealthLocked(ctx, h.GetStatus(), h.GetMessage())
	info := p.info
	p.mu.Unlock()
	p.log.Info("plugin connected", "plugin", info.GetId(), "version", info.GetVersion(), "mode", p.cfg.Mode())
	return c, nil
}

// setupFailed records that the plugin couldn't be set up. It ends what still
// runs on an earlier connection, such as one a health check dropped: nobody
// knows whether the plugin is on its current profile.
func (p *Provider) setupFailed(ctx context.Context, err error) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.distrustLocked(err)
	p.setHealthLocked(context.WithoutCancel(ctx), metadatav1.HealthStatus_HEALTH_STATUS_DOWN, err.Error())
	return p.unavailable(err)
}

// gaveUpError is a setup that ended with its caller, which says nothing about
// the plugin.
type gaveUpError struct{ error }

func (e *gaveUpError) Unwrap() error { return e.error }

// setUp makes a plugin ready for use: it asks which instance it is, then
// hands it the settings and the network profile, both meant for that
// instance. It fails with errRestarted when another one answers. The returned
// health is the plugin's once it is set up.
func (p *Provider) setUp(ctx context.Context, raw client.Client) (*connection, *metadatav1.HealthResponse, error) {
	c, info, before, err := p.introduce(ctx, raw)
	if err != nil {
		if ctx.Err() != nil {
			err = &gaveUpError{ctx.Err()}
		}
		return nil, nil, err
	}
	p.mu.Lock()
	p.info = info
	p.buildLimits(info)
	p.mu.Unlock()
	// The connection outlives a caller that gives up, so the handover has to
	// as well. A plugin that didn't take the profile is tried again later
	// rather than used without.
	if err := p.pushProfile(context.WithoutCancel(ctx), c, info); err != nil {
		return nil, nil, err
	}
	// The settings may have changed its health.
	hctx, cancel := context.WithTimeout(ctx, p.host.pushTimeout)
	defer cancel()
	after, err := raw.Health(hctx)
	if err != nil {
		return c, before, nil
	}
	if after.GetInstanceId() != c.instance {
		return nil, nil, errRestarted
	}
	return c, after, nil
}

// introduce is the part of the setup before the network profile.
func (p *Provider) introduce(ctx context.Context, raw client.Client) (*connection, *metadatav1.PluginInfo, *metadatav1.HealthResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, p.host.pushTimeout)
	defer cancel()
	info, err := raw.GetInfo(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	if info.GetProvider() != p.cfg.ID {
		return nil, nil, nil, fmt.Errorf("plugin reports provider %q, configured as %q", info.GetProvider(), p.cfg.ID)
	}
	h, err := raw.Health(ctx)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("health: %w", err)
	}
	c := &connection{Client: raw, instance: h.GetInstanceId()}
	if p.cfg.Settings != nil {
		st, err := structpb.NewStruct(p.cfg.Settings)
		if err != nil {
			return nil, nil, nil, err
		}
		_, err = c.SetSettings(c.as(ctx), &metadatav1.SetSettingsRequest{Settings: st})
		if plugin.IsInstanceChanged(err) {
			return nil, nil, nil, errRestarted
		}
		if err != nil {
			return nil, nil, nil, fmt.Errorf("settings rejected: %w", err)
		}
	}
	return c, info, h, nil
}

func (p *Provider) disconnect() {
	p.link.Lock() // a connection being set up is closed once it is
	defer p.link.Unlock()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.client != nil {
		p.dropLocked(p.client)
	}
}

func (p *Provider) setHealthLocked(ctx context.Context, s metadatav1.HealthStatus, msg string) {
	p.health, p.message = s, msg
	up := 0.0
	switch s {
	case metadatav1.HealthStatus_HEALTH_STATUS_OK:
		up = 1
	case metadatav1.HealthStatus_HEALTH_STATUS_DEGRADED:
		up = 0.5
	}
	p.host.metrics.PluginHealth(p.cfg.ID, up)
	var info []byte
	if p.info != nil {
		info, _ = protojson.Marshal(p.info)
	}
	if p.host.st == nil {
		return
	}
	if err := p.host.st.UpsertProvider(ctx, db.UpsertProviderParams{
		ID: p.cfg.ID, Mode: p.cfg.Mode(), Info: info, Health: enums.Name(s), HealthMessage: msg,
	}); err != nil {
		p.log.Warn("store provider state", "err", err)
	}
}

// pushProfile sends the provider's profile to its plugin, if the plugin
// uses network profiles. It fails with errRestarted when the plugin is no
// longer the instance c was set up for. Callers hold link.
func (p *Provider) pushProfile(ctx context.Context, c *connection, info *metadatav1.PluginInfo) error {
	if p.host.profiles == nil || !declaresNetworkProfile(info) {
		return nil
	}
	running := p.host.handoverContext()
	if running.Err() != nil {
		return errStopping
	}
	ctx, cancel := context.WithTimeout(ctx, p.host.pushTimeout)
	defer cancel()
	defer context.AfterFunc(running, cancel)()
	np, err := p.host.profiles(ctx, p.cfg.ID)
	if err == nil {
		start := time.Now()
		err = c.SetNetworkProfile(c.as(ctx), np)
		p.host.metrics.PluginCall(p.cfg.ID, "set_network_profile", start, err)
	}
	if plugin.IsInstanceChanged(err) {
		return errRestarted
	}
	if err == nil {
		if c.instance == "" && np.GetProxy() != nil {
			p.log.Warn("the plugin gives no instance ID, so meta can't tell when it restarts and loses its proxy: update the plugin")
		}
		return nil
	}
	// The error becomes the provider's health message, and a plugin may
	// quote what it was sent.
	if msg := maskProxyPassword(err.Error(), np.GetProxy()); msg != err.Error() {
		err = errors.New(msg)
	}
	return fmt.Errorf("hand over network profile: %w", err)
}

// maskProxyPassword hides the proxy's password in msg, as it is and as an
// error is likely to write it: URL-encoded or quoted. In a proxy URL the
// user name is hidden with it.
func maskProxyPassword(msg string, px *metadatav1.Proxy) string {
	pw := px.GetPassword()
	if pw == "" {
		return msg
	}
	user := px.GetUsername()
	userinfo := url.UserPassword(user, pw).String()
	// URL escapes may be written in either letter case (%2F, %2f).
	forms := []string{pw, url.QueryEscape(pw), url.PathEscape(pw)}
	if _, encoded, ok := strings.Cut(userinfo, ":"); ok {
		forms = append(forms, encoded)
	}
	if user != "" {
		forms = append(forms, userinfo+"@", user+":"+pw+"@")
	}
	// Quoting a string leaves its quoted form inside the outer quotes.
	for _, f := range slices.Clone(forms) {
		for _, q := range []string{strconv.Quote(f), strconv.QuoteToASCII(f)} {
			forms = append(forms, q[1:len(q)-1])
		}
		if j, err := json.Marshal(f); err == nil {
			forms = append(forms, string(j[1:len(j)-1]))
		}
	}
	// Longest first, so that a short form doesn't break up a longer one.
	slices.SortFunc(forms, func(a, b string) int { return len(b) - len(a) })
	for _, f := range forms {
		mask := "***"
		if strings.HasSuffix(f, "@") && user != "" {
			mask = "***@"
		}
		msg = anyEscapeCase(f).ReplaceAllLiteralString(msg, mask)
	}
	return msg
}

var urlEscape = regexp.MustCompile(`%[0-9A-Fa-f]{2}`)

// anyEscapeCase matches s with its URL escapes in any letter case.
func anyEscapeCase(s string) *regexp.Regexp {
	return regexp.MustCompile(urlEscape.ReplaceAllString(regexp.QuoteMeta(s), `(?i:$0)`))
}

func declaresNetworkProfile(info *metadatav1.PluginInfo) bool {
	for _, cs := range info.GetCommonServices() {
		if cs.GetName() == CommonServiceNetworkProfile {
			return true
		}
	}
	return false
}

// probeTimeout bounds the health call Probe makes.
const probeTimeout = 5 * time.Second

// CheckHealth asks the plugin for its health, reconnecting if the
// connection is gone.
func (p *Provider) CheckHealth(ctx context.Context) {
	_ = p.checkHealth(ctx, 0)
}

// Probe makes sure the plugin is connected and still answers, recording its
// health. An earlier connection says nothing about now: the plugin may have
// stopped since, and the watch loop only notices at its next check. Probe
// returns an *UnavailableError when the plugin can't be reached, so a
// caller can refuse right away instead of failing later in the background.
func (p *Provider) Probe(ctx context.Context) error {
	return p.checkHealth(ctx, probeTimeout)
}

// checkHealth asks the plugin for its health, waiting at most timeout (0:
// as long as ctx allows). A plugin that doesn't answer is marked down and
// its connection dropped, so the next call reconnects. One that was restarted
// is set up again right away.
func (p *Provider) checkHealth(ctx context.Context, timeout time.Duration) error {
	since := p.trusted()
	c, err := p.conn(ctx, since)
	if err != nil {
		return err
	}
	hctx, cancel := ctx, context.CancelFunc(func() {})
	if timeout > 0 {
		hctx, cancel = context.WithTimeout(ctx, timeout)
	}
	start := time.Now()
	h, err := c.Health(hctx)
	cancel()
	p.host.metrics.PluginCall(p.cfg.ID, "health", start, err)
	if err != nil && ctx.Err() != nil {
		// The caller gave up; that says nothing about the plugin.
		return ctx.Err()
	}
	restarted, err := p.recordHealth(ctx, c, h, err)
	if restarted {
		p.restarted(c)
		_, err = p.connect(ctx, since)
	}
	return err
}

// recordHealth keeps what a health call on c returned. restarted says that
// another instance answered than the one c was set up for.
func (p *Provider) recordHealth(ctx context.Context, c *connection, h *metadatav1.HealthResponse, err error) (restarted bool, _ error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.client != c {
		// Dropped or replaced while the plugin answered: what was recorded
		// then stands.
		if p.client == nil {
			return false, p.unavailable(errors.New(p.message))
		}
		return false, nil
	}
	if err != nil {
		p.log.Warn("plugin health check failed", "err", err)
		p.dropLocked(c)
		p.setHealthLocked(ctx, metadatav1.HealthStatus_HEALTH_STATUS_DOWN, err.Error())
		return false, p.unavailable(err)
	}
	p.setHealthLocked(ctx, h.GetStatus(), h.GetMessage())
	if h.GetStatus() == metadatav1.HealthStatus_HEALTH_STATUS_DOWN && p.cfg.Managed != nil && h.GetMessage() == "plugin process exited" {
		p.dropLocked(c)
		return false, p.unavailable(errors.New(h.GetMessage()))
	}
	return h.GetInstanceId() != c.instance, nil
}

// restarted gives up c because the plugin is another instance now, unless
// that is done already. The next use sets the plugin up again.
func (p *Provider) restarted(c *connection) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.client == c {
		p.log.Info("plugin restarted, setting it up again")
		p.dropLocked(c)
	}
}

// dropLocked closes c if it is still the provider's connection.
func (p *Provider) dropLocked(c *connection) {
	if p.client != nil && p.client == c {
		_ = p.client.Close()
		p.client = nil
		p.signalLocked()
	}
}

func (p *Provider) watch(ctx context.Context, interval time.Duration) {
	backoff := time.Second
	for {
		if _, err := p.conn(ctx, p.trusted()); err != nil {
			p.log.Warn("plugin not reachable, will retry", "err", err, "in", backoff)
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			backoff = min(backoff*2, time.Minute)
			continue
		}
		backoff = time.Second
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
		p.CheckHealth(ctx)
	}
}

func (p *Provider) buildLimits(info *metadatav1.PluginInfo) {
	p.limiters = map[string]*rate.Limiter{}
	p.sems = map[string]chan struct{}{}
	for _, in := range info.GetIngestions() {
		for _, rl := range in.GetLimits().GetRateLimits() {
			if rl.GetRequests() <= 0 || rl.GetPer().AsDuration() <= 0 {
				continue
			}
			burst := max(int(rl.GetBurst()), 1)
			p.limiters[in.GetKind()+"/"+rl.GetOperation()] = rate.NewLimiter(rate.Every(rl.GetPer().AsDuration()/time.Duration(rl.GetRequests())), burst)
		}
		if n := in.GetLimits().GetMaxConcurrency(); n > 0 {
			p.sems[in.GetKind()] = make(chan struct{}, n)
		}
	}
}

// acquire waits for the limits of kind and operation and returns a
// release function for the concurrency slot, and since for what follows. A
// setup or handover that fails while the call waits for the rate limit isn't
// its answer: the plugin may work again by its turn. One that failed during
// the wait for a slot still is, so that such a call doesn't start over.
func (p *Provider) acquire(ctx, since context.Context, kind, op string) (func(), context.Context, error) {
	p.mu.Lock()
	lims := []*rate.Limiter{p.limiters[kind+"/"+op], p.limiters[kind+"/*"]}
	sem := p.sems[kind]
	p.mu.Unlock()
	if sem != nil {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		}
	}
	waitedThrough := since.Err() != nil
	release := func() {
		if sem != nil {
			<-sem
		}
	}
	waited := false
	for _, l := range lims {
		if l == nil || l.Allow() {
			continue
		}
		waited = true
		if err := l.Wait(ctx); err != nil {
			release()
			return nil, nil, err
		}
	}
	// Only after a real wait: a failure can arrive just as the slot does,
	// and it stays the call's answer.
	if waited && !waitedThrough {
		since = p.trusted()
	}
	return release, since, nil
}

// call is one request to the plugin that may run.
type call struct {
	client *connection
	// ctx ends with the caller's, or when a setup or handover fails. It
	// names the instance the call is meant for.
	ctx   context.Context
	trust context.Context
	done  func()
}

// admit takes the connection for a call once it is the call's turn, after
// any wait for the limits: one taken before may have been dropped since,
// and a new one gets the profile first. While the network profiles have
// changed and the plugin doesn't have its new one yet, the call waits, at
// most as long as a handover may take. A setup or handover that fails after
// since was taken, while the call waits, is its answer. Call done when the
// call is over.
func (p *Provider) admit(ctx, since context.Context) (call, error) {
	var timeout <-chan time.Time
	for {
		p.mu.Lock()
		c, trust, moved, wanted := p.client, p.trust, p.moved, p.wanted
		outdated := p.sent < wanted && declaresNetworkProfile(p.info)
		p.mu.Unlock()
		if c == nil {
			if _, err := p.connect(ctx, since); err != nil {
				return call{}, err
			}
			continue
		}
		if !outdated {
			cctx, cancel := context.WithCancel(ctx)
			stop := context.AfterFunc(trust, cancel)
			return call{client: c, ctx: c.as(cctx), trust: trust, done: func() {
				stop()
				cancel()
			}}, nil
		}
		if timeout == nil {
			t := time.NewTimer(p.host.pushTimeout)
			defer t.Stop()
			timeout = t.C
		}
		select {
		case <-moved:
		case <-ctx.Done():
			return call{}, ctx.Err()
		case <-timeout:
			return call{}, p.unavailable(errors.New("the plugin hasn't taken its new network profile yet"))
		}
	}
}

// onPlugin runs f, one request to the plugin, once admitted. A plugin that
// was restarted since it was set up refuses it before doing anything: it is
// then set up again and f runs a second time, but not a third.
func (p *Provider) onPlugin(ctx, since context.Context, f func(call) error) error {
	for again := false; ; again = true {
		c, err := p.admit(ctx, since)
		if err != nil {
			return err
		}
		if err = f(c); !plugin.IsInstanceChanged(err) {
			return err
		}
		if again {
			return p.unavailable(errors.New("the plugin restarted again right after it was set up"))
		}
		p.restarted(c.client)
	}
}

// ended is why a failed setup or handover ended the calls made under trust, or nil.
// It doesn't wrap the cause: a handover that timed out or was cancelled
// says nothing of the kind about the call.
func (p *Provider) ended(trust context.Context) error {
	if trust.Err() == nil {
		return nil
	}
	return p.unavailable(errors.New(context.Cause(trust).Error()))
}

// outcome is what a call that returned err should report.
func (p *Provider) outcome(c call, err error) error {
	if err != nil {
		if why := p.ended(c.trust); why != nil {
			return why
		}
	}
	return err
}

// lookupKind is the on-demand ingestion kind the plugin supports.
func (p *Provider) lookupKind() string {
	for _, k := range []string{plugin.KindLookup, plugin.KindScrape} {
		if p.Supports(k) {
			return k
		}
	}
	return ""
}

// KnownLookup reports whether the plugin supports on-demand lookups, from
// what it last reported, without connecting. known is false before meta
// has reached the plugin.
func (p *Provider) KnownLookup() (can, known bool) {
	if p.Info() == nil {
		return false, false
	}
	return p.lookupKind() != "", true
}

// CanLookup reports whether the plugin supports on-demand lookups.
func (p *Provider) CanLookup(ctx context.Context) bool {
	if _, err := p.conn(ctx, p.trusted()); err != nil {
		return false
	}
	return p.lookupKind() != ""
}

// Get fetches one record through the plugin's lookup, within its limits.
func (p *Provider) Get(ctx context.Context, ref *metadatav1.ExternalId) (*metadatav1.ProviderEntry, error) {
	// Connected, the plugin says what it supports.
	since := p.trusted()
	if _, err := p.conn(ctx, since); err != nil {
		return nil, err
	}
	kind := p.lookupKind()
	if kind == "" {
		return nil, plugin.ErrUnimplemented("lookup")
	}
	release, since, err := p.acquire(ctx, since, kind, "get")
	if err != nil {
		return nil, err
	}
	defer release()
	var e *metadatav1.ProviderEntry
	err = p.onPlugin(ctx, since, func(c call) error {
		defer c.done()
		start := time.Now()
		var err error
		e, err = c.client.Get(c.ctx, ref)
		err = p.outcome(c, err)
		p.host.metrics.PluginCall(p.cfg.ID, "get", start, err)
		return err
	})
	return e, err
}

// Search searches through the plugin's lookup, within its limits.
func (p *Provider) Search(ctx context.Context, req *metadatav1.SearchRequest) (*metadatav1.SearchResponse, error) {
	since := p.trusted()
	if _, err := p.conn(ctx, since); err != nil {
		return nil, err
	}
	kind := p.lookupKind()
	if kind == "" {
		return nil, plugin.ErrUnimplemented("lookup")
	}
	release, since, err := p.acquire(ctx, since, kind, "search")
	if err != nil {
		return nil, err
	}
	defer release()
	var res *metadatav1.SearchResponse
	err = p.onPlugin(ctx, since, func(c call) error {
		defer c.done()
		start := time.Now()
		var err error
		res, err = c.client.Search(c.ctx, req)
		err = p.outcome(c, err)
		p.host.metrics.PluginCall(p.cfg.ID, "search", start, err)
		return err
	})
	return res, err
}

// Sync starts a sync within the plugin's limits and waits for its first
// event. Call release when the stream is done. A failed setup or handover ends
// the stream with an error.
func (p *Provider) Sync(ctx context.Context, req *metadatav1.SyncRequest) (client.SyncStream, func(), error) {
	since := p.trusted()
	if _, err := p.conn(ctx, since); err != nil {
		return nil, nil, err
	}
	if !p.Supports(req.GetKind()) {
		return nil, nil, plugin.Errorf(plugin.CodeFailedPrecondition, "provider %s does not support %q syncs", p.cfg.ID, req.GetKind())
	}
	release, since, err := p.acquire(ctx, since, req.GetKind(), "sync")
	if err != nil {
		return nil, nil, err
	}
	var stream *trustedStream
	done := release
	err = p.onPlugin(ctx, since, func(c call) error {
		start := time.Now()
		s, err := c.client.Sync(c.ctx, req)
		err = p.outcome(c, err)
		p.host.metrics.PluginCall(p.cfg.ID, "sync", start, err)
		if err != nil {
			c.done()
			return err
		}
		// A refusal comes in place of the first event.
		ev, err := s.Recv()
		if plugin.IsInstanceChanged(err) {
			_ = s.Close()
			c.done()
			return err
		}
		stream = &trustedStream{SyncStream: s, first: &received{ev, err}, ended: func() error { return p.ended(c.trust) }}
		done = func() {
			c.done()
			release()
		}
		return nil
	})
	if err != nil {
		release()
		return nil, nil, err
	}
	return stream, done, nil
}

type received struct {
	ev  *metadatav1.SyncResponse
	err error
}

// trustedStream is a sync stream that fails once a setup or handover has.
type trustedStream struct {
	client.SyncStream
	first *received // read already, not yet passed on
	ended func() error
}

// Recv drops what arrives after a failed setup or handover, the end of the
// stream included: the sync must not count as complete.
func (s *trustedStream) Recv() (*metadatav1.SyncResponse, error) {
	next := s.first
	s.first = nil
	if next == nil {
		ev, err := s.SyncStream.Recv()
		next = &received{ev, err}
	}
	if why := s.ended(); why != nil {
		return nil, why
	}
	return next.ev, next.err
}
