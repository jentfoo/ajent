package mcp

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-analyze/bulk"
	mcpclient "github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"

	"github.com/jentfoo/ajent/pkg/agent"
)

// State is a server tool's visibility, mirrored from the registry's enum so
// pkg/mcp does not import pkg/tools.
type State uint8

const (
	StateDisabled State = iota // known, not in the prompt, not callable
	StateEnabled               // in the prompt and callable
)

// Registrar is what a server registers its bridged tools into, declaring it
// here keeps pkg/mcp free of pkg/tools.
type Registrar interface {
	// ReplaceSource swaps a source's whole tool list in one step, so a reader
	// never sees it empty in between. state maps each tool name to the state it
	// lands with, an unmapped name registering disabled.
	ReplaceSource(source string, tools []agent.Tool, state func(name string) State)
	Unregister(source string)
	EnabledNames(source string) []string  // currently enabled names under source
	DisabledNames(source string) []string // currently disabled (inactive) names under source
	AllNames(source string) []string      // every registered name under source, any state
	MarkReadOnly(names []string)          // record read-only publication metadata by name
}

// toolState is one source's deliberate /tools toggles captured before a
// re-registration: names whose live state departed from the config default that
// produced them, layered back over whatever the refreshed registration implies.
type toolState struct {
	enabled  map[string]struct{}
	disabled map[string]struct{}
}

// Options configures the manager with adapters from the front end. Registrar
// and Notice are required; Status is optional.
type Options struct {
	Registrar Registrar
	Notice    func(msg string, warn bool) // user-visible notices, prefixed per server
	Status    func(text, short string)    // status segment texts, empty text clears it
	Restore   []string                    // persisted tools.enabled names to honour on connect; SetRestore refreshes after a /tools reshape
	Workspace string                      // for re-reading mcp.json on /mcp reload
}

// server is one configured server and its live client (nil when disconnected).
type server struct {
	name          string
	cfg           ServerConfig
	source        string  // "mcp: <name>", the /tools grouping key
	reloadAdd     bool    // introduced by a reload, not startup: its tools register disabled
	c             *Client // nil while disconnected
	logs          *ringLog
	defs          []ToolDef     // last filtered tool list, for status/tool groups and drift compare
	failures      int           // consecutive connect failures, for backoff and notices
	down          bool          // a reconnect loop is active, suppresses the already-connected check
	discSeq       int           // bumped by each explicit disconnect, stale snapshots abort in-flight dials
	loopSeq       int           // bumped per reconnect-loop spawn, so a newer loop supersedes a parked older one
	reopenKeep    *toolState    // pre-death deliberate toggles, restored on reconnect
	rediscovering bool          // a list_changed re-discovery is in flight, coalesces bursts
	connecting    bool          // a connect attempt is in flight (single-flight)
	connectCh     chan struct{} // closed when that attempt settles, waking waiters
	connectErr    error         // the settled attempt's outcome, read by waiters after ch closes

	notice func(string, bool) // notice sink over the manager's Options, immutable, so no lock
	warned map[string]bool    // surfaced warnings, so repeated discovery stays in /mcp logs only

	mu sync.Mutex // sole guard for every mutable field above, m.mu covers only the servers map

	regMu  sync.Mutex   // serializes swaps with era captures and installScan's whole check→revert window
	regEra ServerConfig // config that produced the source's current registration
}

// Manager supervises every configured MCP server's lifecycle.
type Manager struct {
	opts Options

	ctx    context.Context // long-lived for reconnect loops, canceled on Close
	cancel context.CancelFunc

	connectClient func(context.Context, string, ServerConfig) (*Client, error) // seam for tests
	backoff       func(attempt int) time.Duration                              // reconnect retry delay, seam for tests
	closeAfter    time.Duration                                                // shutdown sweep bound, seam for tests

	mu      sync.Mutex // guards servers and loaded only, per-server state lives under server.mu
	servers map[string]*server
	preload *sync.WaitGroup // in-flight background dials from Preload, waited on at first message
	// haveRestore marks a recorded tools.enabled (Restore may be empty: the session
	// ran with every MCP tool off). Until set, each server's config governs.
	haveRestore bool
}

// New returns a manager over the given servers. Restore names are applied to each
// registered tool so a resumed session keeps its enabled set even though MCP
// registers after the resume replay.
func New(cfg map[string]ServerConfig, opts Options) *Manager {
	m := &Manager{opts: opts, servers: make(map[string]*server), haveRestore: opts.Restore != nil}
	m.ctx, m.cancel = context.WithCancel(context.Background())
	m.connectClient = Connect   // seam for tests to drive single-flight deterministically
	m.backoff = reconnectDelay  // seam for tests to skip real retry pacing
	m.closeAfter = closeTimeout // seam for tests to shrink the sweep bound
	for name, sc := range cfg {
		m.servers[name] = m.newServer(name, sc, false) // startup additions follow config
	}
	return m
}

func (m *Manager) newServer(name string, cfg ServerConfig, addedByReload bool) *server {
	return &server{
		name:      name,
		cfg:       cfg,
		regEra:    cfg,
		source:    "mcp: " + name,
		reloadAdd: addedByReload,
		logs:      &ringLog{max: 200},
		notice: func(msg string, warn bool) {
			m.opts.Notice("mcp "+name+": "+msg, warn)
		},
	}
}

func (m *Manager) serverByName(name string) *server {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.servers[name]
}

// LoadOnFirstMessage returns once every server has connected and registered its
// tools, so the caller can build a prompt that includes them. It blocks on any
// background Preload still dialing, config-disabled servers register as StateDisabled
// (visible and toggleable in /tools). Safe to call more than once: it never re-dials.
func (m *Manager) LoadOnFirstMessage(ctx context.Context) {
	m.Preload() // start if not already running, idempotent, never re-dials
	m.mu.Lock()
	w := m.preload // nil before Preload ran
	m.mu.Unlock()
	if w == nil {
		return
	}
	done := make(chan struct{})
	go func() { w.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done(): // caller gave up on waiting, dials keep running in the background
	}
	m.updateStatus() // publish the active/discovered ratio once settled
}

// Preload starts connecting and registering every server concurrently, exactly
// once. It returns immediately, so LoadOnFirstMessage waits for completion before a
// prompt is built. Dials run on m.ctx so they outlive any caller's context.
func (m *Manager) Preload() {
	m.mu.Lock()
	if m.preload != nil { // already started once
		m.mu.Unlock()
		return
	}
	names := bulk.MapKeysSlice(m.servers)
	slices.Sort(names)
	wg := &sync.WaitGroup{}
	wg.Add(len(names)) // all Adds before publishing so a waiter never waits on an incomplete set
	m.preload = wg
	m.mu.Unlock()

	for _, name := range names {
		go func() { // errors surface via notice/status, single-flight per server
			defer wg.Done()
			if s := m.serverByName(name); s != nil {
				_ = m.connect(m.ctx, name)
			}
		}()
	}
}

// Connect dials and registers a server's tools. Idempotent for an already
// connected server. Concurrent calls for one server share a single connect.
func (m *Manager) Connect(ctx context.Context, name string) error {
	return m.connect(ctx, name)
}

// claimConnect claims the per-server connect slot and returns whether it won,
// or the channel waiters read the in-flight outcome from.
func (s *server) claimConnect() (bool, <-chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.connecting {
		return false, s.connectCh
	}
	s.connecting = true
	s.connectCh = make(chan struct{})
	return true, nil
}

// finishConnect releases the slot with an attempt's result for waiters.
func (s *server) finishConnect(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.connecting = false
	s.connectErr = err
	close(s.connectCh)
	s.connectCh = nil
}

// connect runs one dial per server at a time. Callers that arrive while another
// is in flight share its outcome instead of starting their own.
func (m *Manager) connect(ctx context.Context, name string) error {
	s := m.serverByName(name)
	if s == nil {
		return fmt.Errorf("no MCP server %q", name)
	}
	return m.connectSince(ctx, name, s, s.discSnapshot())
}

// connectSince is connect with a caller-captured disconnect snapshot, so a
// reconnect loop can pin its intent before verifying it still owns the server.
// A shared dial preempted by a disconnect that predates this request is retried
// on the caller's own.
func (m *Manager) connectSince(ctx context.Context, name string, s *server, disc int) error {
	for {
		run, done := s.claimConnect()
		if !run { // another attempt is in flight, share its outcome
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-done:
				s.mu.Lock()
				err := s.connectErr
				s.mu.Unlock()
				if errors.Is(err, errDisconnectedMidDial) && s.discSnapshot() == disc && !m.dropped(name, s) {
					continue // the preemption came from a disconnect before this request
				}
				return err
			}
		}
		err := m.dial(ctx, name, s, disc)
		s.finishConnect(err)
		return err
	}
}

// dial opens the transport, discovers capabilities, then installs it and
// registers tools. Only a single-flight winner runs it (see connect). disc is the
// explicit-disconnect count captured when the dial was requested: one landing after
// it preempts the install instead of being reverted by it.
func (m *Manager) dial(ctx context.Context, name string, s *server, disc int) error {
	s.mu.Lock()
	already := !s.down && s.c != nil && s.failures == 0
	s.mu.Unlock()
	if already { // a path that connected while we waited for the slot
		return nil
	}
	cfg := s.config()
	keep := m.captureKeep(s) // registrar call stays off s.mu
	s.mu.Lock()
	if s.reopenKeep != nil { // restore the pre-death split across a reconnect:
		// it wins over any current registrar split, and a name lives in exactly
		// one set so overlaying is a union
		maps.Copy(keep.enabled, s.reopenKeep.enabled)
		maps.Copy(keep.disabled, s.reopenKeep.disabled)
	}
	s.mu.Unlock()

	c, err := m.connectClient(ctx, name, cfg)
	if err != nil {
		// an unreachable server is expected (offline or not yet started), keep the
		// reason out of notices, so it appears only in /mcp logs and the status ratio.
		s.diag("connect failed: " + err.Error())
		m.updateStatus() // this server contributes nothing to the ratio until it connects
		m.retryDial(name, s, disc)
		return fmt.Errorf("mcp %s: %w", name, err) // client errors are bare, the caller's copy names the server
	}
	if err := m.preempted(name, s, disc); err != nil {
		_ = c.Close() // the user's disconnect or a reload removal wins, drop the client
		return err
	}
	c.SetNotice(func(msg string) { // client warnings are bare, the sink adds the prefix
		if s.sawWarn(msg) { // same defect re-reported on every reconnect: log, do not re-notice
			s.diag(msg)
			return
		}
		s.note(msg, true)
	})

	// discovery is bounded so an unresponsive server surfaces as a connect error
	// instead of hanging LoadOnFirstMessage / reload (mirrors rediscan).
	dctx, dcancel := context.WithTimeout(ctx, discoverTimeout)
	defer dcancel()
	defs, err := c.Tools(dctx)
	if err != nil {
		s.discoverFailed(err)
		_ = c.Close()
		m.retryDial(name, s, disc)
		return fmt.Errorf("mcp %s: discover: %w", name, err)
	}
	// a reload may have removed or replaced this server while we were dialing, and a
	// /mcp disconnect may have landed too: close the fresh client rather than
	// leaking it into a stale object or reverting the user's act.
	if err := m.preempted(name, s, disc); err != nil {
		_ = c.Close()
		return err
	}
	s.mu.Lock()
	s.c = c
	s.down = false // a reconnect loop succeeded, clear its state so future connects short-circuit again
	s.reopenKeep = nil
	s.failures = 0
	s.mu.Unlock()
	m.register(s, c, defs, keep) // register never fails, it logs and continues; its swap drops any stale list
	// a disconnect or removal that landed while we installed still wins: tear the
	// fresh registration back out rather than leaving tools live against it
	if err := m.preempted(name, s, disc); err != nil {
		m.disconnect(s)
		return err
	}
	go m.watchServer(s, c)
	// m.ctx, not the caller's: notification refresh outlives whoever connected
	c.OnNotification(func(n mcp.JSONRPCNotification) { m.onNotification(m.ctx, s, n) })
	s.diag("connected (" + c.tran + ")")
	return nil
}

// discSnapshot reads the explicit-disconnect count under the server lock.
func (s *server) discSnapshot() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.discSeq
}

// disconnectSince reports whether an explicit disconnect landed after snapshot
// disc, so the dial that captured it must not install a client.
func (s *server) disconnectSince(disc int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.discSeq != disc
}

// errDisconnectedMidDial and errRemovedMidDial mark a dial abandoned because an
// explicit disconnect or a reload removal landed after it started.
var (
	errDisconnectedMidDial = errors.New("disconnected during connect")
	errRemovedMidDial      = errors.New("server removed during connect")
)

// preempted reports why a dial must abandon its fresh client: an explicit
// /mcp disconnect landed since it captured disc, or a reload removed or replaced
// the server object. Nil when the dial may install.
func (m *Manager) preempted(name string, s *server, disc int) error {
	if s.disconnectSince(disc) {
		return fmt.Errorf("mcp %s: %w", name, errDisconnectedMidDial)
	}
	if m.dropped(name, s) {
		return fmt.Errorf("mcp %s: %w", name, errRemovedMidDial)
	}
	return nil
}

// dropped reports whether a reload removed or replaced this server object in
// the manager's map.
func (m *Manager) dropped(name string, s *server) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.servers[name] != s
}

// register bridges live defs into the registry under s.source. keep holds the
// deliberate /tools toggles captured before a refresh, layered over the current
// config's defaults. Tools absent from keep follow those defaults.
func (m *Manager) register(s *server, c *Client, defs []ToolDef, keep *toolState) {
	s.regMu.Lock()
	defer s.regMu.Unlock()
	m.registerLocked(s, c, defs, keep)
}

// registerLocked is register for a caller already holding regMu, so installScan
// can span its whole check → install → revert window as one critical section.
func (m *Manager) registerLocked(s *server, c *Client, defs []ToolDef, keep *toolState) {
	cfg := s.config()
	defs = filterTools(defs, cfg.Tools, cfg.ExcludeTools)
	dur := time.Duration(cfg.Timeout)

	// the era write and the swap are one critical section, so a capture never mixes generations
	s.regEra = cfg
	tools := make([]agent.Tool, 0, len(defs))
	for _, d := range defs {
		tools = append(tools, Bridge(s.name, d, c, BridgeOptions{
			ReadOnly: d.ReadOnly,
			Timeout:  dur,
			Diag:     s.diag,
		}))
	}
	m.opts.Registrar.ReplaceSource(s.source, tools, func(name string) State {
		st := StateDisabled // known but inactive by default, config-off or a restored subset leaves the rest off
		if m.impliedEnabled(s, cfg, name) {
			st = StateEnabled
		}
		if keep != nil {
			// live enablement wins over restore/default, an explicit /tools off survives re-registration too
			if _, ok := keep.enabled[name]; ok {
				st = StateEnabled
			} else if _, ok := keep.disabled[name]; ok {
				st = StateDisabled
			}
		}
		return st
	})

	if ro := readOnlyOf(defs, s.name); len(ro) > 0 { // sub-agent publication metadata
		m.opts.Registrar.MarkReadOnly(ro)
	}

	s.mu.Lock()
	s.defs = defs
	s.mu.Unlock()
	s.diag(fmt.Sprintf("%d tools registered", len(defs)))
	m.updateStatus() // the active/discovered ratio changed with registration
}

// readOnlyOf returns namespaced server__tool names marked read-only among defs,
// for recording publication metadata on the registry after registration.
func readOnlyOf(defs []ToolDef, server string) []string {
	out := make([]string, 0, len(defs))
	for _, d := range defs {
		if d.ReadOnly {
			out = append(out, server+"__"+d.Name)
		}
	}
	slices.Sort(out)
	return out
}

// defsSnapshot returns a copy of the server's last filtered tool list.
func (s *server) defsSnapshot() []ToolDef {
	s.mu.Lock()
	defer s.mu.Unlock()

	return slices.Clone(s.defs)
}

// impliedEnabled reports whether cfg leaves name enabled before any live /tools
// toggle. A recorded tools.enabled is an explicit enablement authoritative over
// config (an empty set disables everything); without one, a reload addition
// starts off and config governs every other default. register derives defaults
// through this too, so captures and registrations cannot disagree about what a
// default state is.
func (m *Manager) impliedEnabled(s *server, cfg ServerConfig, name string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.haveRestore { // the recorded enabled set wins over the config default
		return slices.Contains(m.opts.Restore, name)
	}
	if s.reloadAdd { // a reload addition starts off, only /tools turns it on
		return false
	}
	return !disabledByConfig(cfg)
}

// SetRestore replaces the connect-time restore set after a /tools reshape, so a
// server registering later (a late connect) honors the run's latest selection
// rather than the snapshot taken at construction.
func (m *Manager) SetRestore(names []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.opts.Restore = names
	m.haveRestore = true
}

// captureLive reads a source's current enable/disable split from the registrar,
// keeping only names whose state differs from what era implied when it was
// registered. Deliberate /tools toggles survive re-registration, while tools still
// at their era default adopt whatever the config now says instead of freezing
// stale defaults over an enabled flip.
func (m *Manager) captureLive(s *server, era ServerConfig) *toolState {
	keep := &toolState{
		enabled:  bulk.SliceToSet(m.opts.Registrar.EnabledNames(s.source)),
		disabled: bulk.SliceToSet(m.opts.Registrar.DisabledNames(s.source)),
	}
	maps.DeleteFunc(keep.enabled, func(n string, _ struct{}) bool {
		return m.impliedEnabled(s, era, n)
	})
	maps.DeleteFunc(keep.disabled, func(n string, _ struct{}) bool {
		return !m.impliedEnabled(s, era, n)
	})
	return keep
}

// captureKeep returns a source's deliberate /tools toggles: its live registrar
// split classified against the config era that produced it, not the live config.
// Every capture path goes through here.
func (m *Manager) captureKeep(s *server) *toolState {
	s.regMu.Lock() // a swap never interleaves with the capture
	defer s.regMu.Unlock()

	return m.captureLive(s, s.regEra)
}

// Disconnect closes and unregisters a server without removing its config.
func (m *Manager) Disconnect(name string) {
	if s := m.serverByName(name); s != nil {
		m.disconnect(s)
	}
}

// disconnect closes a server by pointer, so a config reload can still close one it
// has already removed from the map.
func (m *Manager) disconnect(s *server) {
	s.mu.Lock()
	c := s.c
	s.c = nil
	s.down = false // stop any in-flight reconnect loop for this server
	s.discSeq++    // a dial still in flight must close its client, not install it
	s.reopenKeep = nil
	s.mu.Unlock()
	if c != nil {
		_ = c.Close()
	}
	m.opts.Registrar.Unregister(s.source)
	m.updateStatus() // a disconnected server's tools leave the ratio until reconnected
}

// Reload re-reads mcp.json and reconciles: removed servers disconnect, new ones
// connect eagerly, and an existing server's config is replaced. See applyConfig
// for how much of a changed config a connected server can take on the spot.
func (m *Manager) Reload(ctx context.Context) error {
	servers, warns, err := LoadConfig(m.opts.Workspace)
	if err != nil {
		return err
	}
	for _, w := range warns {
		m.opts.Notice("mcp: "+w, true)
	}
	cfg := servers // whole map replaces the previous view by name

	var dropped []*server
	existing := make(map[string]*server, len(cfg))
	m.mu.Lock()
	for name, s := range m.servers {
		if _, ok := cfg[name]; !ok { // no longer configured
			dropped = append(dropped, s)
			delete(m.servers, name)
		}
	}
	for name, sc := range cfg {
		if s, ok := m.servers[name]; ok {
			existing[name] = s
			continue
		}
		m.servers[name] = m.newServer(name, sc, true)
	}
	m.mu.Unlock()

	// sweep removed servers concurrently (each close bounded by its grace), matching
	// Close, so a stalled one never blocks the others.
	var wg sync.WaitGroup
	for _, s := range dropped { // by pointer: it is out of the map already
		wg.Go(func() {
			m.disconnect(s)
		})
	}
	wg.Wait()
	for name, s := range existing {
		m.applyConfig(ctx, s, cfg[name])
	}

	// dial every disconnected server concurrently (single-flight per name), so
	// reload latency is the slowest connect, not their sum.
	var dg sync.WaitGroup
	for _, name := range m.ServerNames() {
		s := m.serverByName(name)
		if s == nil || s.client() != nil {
			continue
		}
		dg.Go(func() { // errors surface via notice/status
			_ = m.connect(ctx, name)
		})
	}
	dg.Wait()
	m.updateStatus() // reconcile changed which servers and tools are live
	return nil
}

// applyConfig replaces a server's config. A disconnected server picks it up whole
// on its next connect. A connected one re-registers any tool-filter change against
// the running process, and is left running with a notice when the transport itself
// changed, since restarting it would abort calls in flight.
func (m *Manager) applyConfig(ctx context.Context, s *server, sc ServerConfig) {
	s.mu.Lock()
	old, c := s.cfg, s.c
	s.cfg = sc
	// DeepEqual, not field lists: Enabled is a fresh *bool per load, and a new
	// ServerConfig field must not silently miss the comparison. A reload with an
	// untouched server keeps its warning dedupe.
	if !reflect.DeepEqual(old, sc) {
		s.warned = nil // an edit may fix or re-break a tool, so each state deserves a fresh notice
	}
	s.mu.Unlock()
	if c == nil { // the next connect picks the new config up whole
		return
	}
	// filter changes apply against the running process, independent of the transport
	if old.Timeout != sc.Timeout || disabledByConfig(old) != disabledByConfig(sc) ||
		!slices.Equal(old.Tools.Allow, sc.Tools.Allow) || !slices.Equal(old.Tools.Deny, sc.Tools.Deny) ||
		!slices.Equal(old.ExcludeTools, sc.ExcludeTools) || !slices.Equal(old.ReadOnly, sc.ReadOnly) {
		// keep holds deliberate toggles only, so pre-reload defaults cannot pin over the new config
		m.rediscan(ctx, s, m.captureKeep(s))
	}
	// transport edits can only take effect on a new connection
	if old.Command != sc.Command || old.URL != sc.URL || old.Transport != sc.Transport ||
		!slices.Equal(old.Args, sc.Args) || !maps.Equal(old.Env, sc.Env) || !maps.Equal(old.Headers, sc.Headers) {
		s.note("connection config changed; applies on the next connect, or now with /mcp disconnect then /mcp connect", true)
	}
}

// disabledByConfig reports whether a config explicitly turns its server's tools off.
func disabledByConfig(cfg ServerConfig) bool { return cfg.Enabled != nil && !*cfg.Enabled }

// ServerNames returns configured server names in sorted order.
func (m *Manager) ServerNames() []string {
	m.mu.Lock()
	defer m.mu.Unlock()

	out := bulk.MapKeysSlice(m.servers)
	slices.Sort(out)
	return out
}

// Status returns a per-server summary row for /mcp. Connected servers are
// pinged to report latency and responsiveness.
func (m *Manager) Status(ctx context.Context) []ServerStatus {
	names := m.ServerNames()
	out := make([]ServerStatus, 0, len(names))
	for _, name := range names {
		out = append(out, m.serverStatus(ctx, name))
	}
	return out
}

func (m *Manager) serverStatus(ctx context.Context, name string) ServerStatus {
	s := m.serverByName(name)
	if s == nil {
		return ServerStatus{Name: name}
	}
	st := ServerStatus{
		Name:      name,
		Transport: transportKind(s.config()),
	}
	s.mu.Lock()
	c := s.c
	failures := s.failures
	down := s.down
	s.mu.Unlock()
	st.ToolCount = len(s.defsSnapshot()) // last discovered (filtered) tool count
	if c == nil {
		if down { // a reconnect loop is running, report progress rather than disconnected
			st.State = fmt.Sprintf("reconnecting (%d)", failures)
		} else {
			st.State = "disconnected"
		}
		return st
	}
	pctx, pcancel := context.WithTimeout(ctx, pingTimeout)
	defer pcancel()
	start := time.Now()
	err := c.Ping(pctx)
	st.Latency = time.Since(start)
	if err != nil {
		st.State = "unresponsive"
	} else if failures > 0 {
		st.State = fmt.Sprintf("reconnecting (%d)", failures)
	} else {
		st.State = "connected"
	}
	return st
}

// ServerStatus is one /mcp row.
type ServerStatus struct {
	Name      string
	Transport string
	State     string
	ToolCount int
	Latency   time.Duration
}

// ToolGroup is one server's /tools group metadata: its grouping key (the source
// label) and the full header text rendered above its tools.
type ToolGroup struct {
	Source string // "mcp: <name>", the /tools grouping key
	Label  string // e.g. "mcp: playwright  (12 tools, connected)"
}

// ToolGroups returns per-server group metadata for /tools headers.
func (m *Manager) ToolGroups() []ToolGroup {
	var out []ToolGroup
	for _, name := range m.ServerNames() {
		s := m.serverByName(name)
		if s == nil {
			continue
		}
		defs := s.defsSnapshot()
		s.mu.Lock()
		connected, failures := s.c != nil, s.failures
		src := s.source
		s.mu.Unlock()
		out = append(out, ToolGroup{
			Source: src,
			Label:  toolGroupLabel(name, len(defs), connected, failures),
		})
	}
	return out
}

// toolGroupLabel renders a /tools header for one server.
func toolGroupLabel(name string, count int, connected bool, failures int) string {
	state := "disconnected"
	switch {
	case !connected:
		// already disconnected
	case failures > 0:
		state = fmt.Sprintf("reconnecting (%d)", failures)
	default:
		state = "connected"
	}
	return fmt.Sprintf("mcp: %s  (%d tools, %s)", name, count, state)
}

// Logs returns a server's recent stderr and protocol lines.
func (m *Manager) Logs(name string) []string {
	s := m.serverByName(name)
	if s == nil {
		return nil
	}
	return slices.Clone(s.logs.lines())
}

// closeTimeout bounds the whole shutdown sweep. Each disconnect is already
// bounded by the client's own close grace, this is the backstop that keeps a
// stalled one from holding the app open after the user asked to quit.
const closeTimeout = time.Second

// Close stops reconnect loops and disconnects every connected server. Servers
// disconnect concurrently and the sweep is bounded, so exit does not pay one
// unresponsive server's timeout after another.
func (m *Manager) Close() {
	if m.cancel != nil { // stop in-flight reconnect backoff on shutdown
		m.cancel()
	}
	var wg sync.WaitGroup
	for _, name := range m.ServerNames() {
		wg.Add(1)
		go func() {
			defer wg.Done()
			m.Disconnect(name)
		}()
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	timer := time.NewTimer(m.closeAfter)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C: // a wedged server must not hold up shutdown
	}
}

// onNotification routes a server notification to discovery or progress output.
// The client dispatches notifications asynchronously (see Client.OnNotification), so
// this never runs on mcp-go's transport reader goroutine. It may still do blocking I/O
// safely. list_changed re-discovery is further serialized per server and given its own
// bounded context so bursts cannot race the registry nor a dead server hang forever.
func (m *Manager) onNotification(ctx context.Context, s *server, n mcp.JSONRPCNotification) {
	switch n.Method {
	case mcp.MethodNotificationToolsListChanged:
		s.diag("tools changed; re-discovering")
		m.rediscan(ctx, s, m.captureKeep(s))
	case string(mcp.MethodNotificationProgress):
		s.writeProgress(n.Params.AdditionalFields)
	default:
		s.diag("notification " + n.Method)
	}
}

// rediscoveryTimeout bounds one tools/list_changed re-discovery so an unresponsive
// server surfaces an error instead of leaking a goroutine or hanging the session.
const rediscoveryTimeout = 45 * time.Second

// pingTimeout bounds the /mcp liveness probe so a wedged-but-alive server reports
// unresponsive instead of hanging the command.
const pingTimeout = 2 * time.Second

// discoverTimeout bounds one connect's tool discovery so an unresponsive server
// surfaces as a connect error instead of
// hanging the first-message load or /mcp reload that awaits it.
const discoverTimeout = 45 * time.Second

// rediscan re-discovers a connected server's tools and re-registers them, after a
// tools/list_changed notification or a reloaded tool filter. keep carries the live
// enable split the caller captured under the config that produced it, so deliberate
// toggles outlive the refresh while untouched tools follow the current defaults. It
// runs in its own goroutine bounded by ctx, and is serialized per server: a second
// call while one pass is running is coalesced, since the in-flight pass reads the
// latest tool set anyway. A disconnect or shutdown landing mid-pass aborts quietly
// and leaves no registration behind (see installScan).
func (m *Manager) rediscan(ctx context.Context, s *server, keep *toolState) {
	s.mu.Lock()
	if s.rediscovering { // a refresh already in flight, it sees the latest state
		s.mu.Unlock()
		return
	}
	c := s.c
	if c == nil { // nothing connected, nothing to scan
		s.mu.Unlock()
		return
	}
	s.rediscovering = true
	disc := s.discSeq // pinned like dial's disc, so later fallout reclassifies as user-initiated
	s.mu.Unlock()

	go func() { // off the caller's goroutine so re-registration never blocks a notification
		defer func() {
			s.mu.Lock()
			s.rediscovering = false
			s.mu.Unlock()
		}()
		dctx, cancel := context.WithTimeout(ctx, rediscoveryTimeout)
		defer cancel()
		defs, err := c.Tools(dctx)
		if err != nil {
			s.reportScanError(err, disc, ctx)
			return
		}
		m.installScan(s, c, defs, keep)
	}()
}

// installScan replaces a source's registration with defs discovered from c,
// layering keep over current defaults as register does, in one swap so a reader
// never sees the source empty. regMu spans the whole check → install → revert
// window, so the pass is the source's sole registration writer inside it: a
// disconnect landing mid-swap still wins, and the source-wide revert can only
// tear out the pass's own fresh registration, since a death or successor dial
// serializes behind the pass.
func (m *Manager) installScan(s *server, c *Client, defs []ToolDef, keep *toolState) {
	s.regMu.Lock()
	defer s.regMu.Unlock()
	if !s.stillServing(c) { // replaced or disconnected mid-list: what stands in the registry now stays
		return
	}
	m.registerLocked(s, c, defs, keep)
	// a disconnect landing between the check and the swap already unregistered
	// under us, so this fresh registration must be torn back out (dial's
	// post-check-and-revert). A successor cannot own the source here: its
	// registration parks behind regMu until this window closes
	if !s.stillServing(c) {
		m.opts.Registrar.Unregister(s.source)
		m.updateStatus() // registration removed, the ratio must follow
	}
}

// stillServing reports whether c is still the server's installed client with no
// disconnect or death since, so a scan may install against it.
func (s *server) stillServing(c *Client) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.c == c && !s.down
}

// reportScanError surfaces a failed re-discovery. A disconnect or shutdown that
// landed mid-list fails the list call itself; that self-inflicted fallout stays
// in /mcp logs while real failures warn into history.
func (s *server) reportScanError(err error, disc int, ctx context.Context) {
	if s.disconnectSince(disc) || ctx.Err() != nil {
		s.diag("re-discover aborted: " + err.Error())
		return
	}
	s.note("re-discover failed: "+err.Error(), true)
}

// discoverFailed reports one failed connect-time discovery. Cancellation is
// self-inflicted (shutdown or caller abort), so it stays in /mcp logs; timeouts
// and real defects warn into history.
func (s *server) discoverFailed(err error) {
	if errors.Is(err, context.Canceled) {
		s.diag("discover aborted: " + err.Error())
		return
	}
	if s.sawWarn(err.Error()) { // retries re-report one defect, repeats stay in /mcp logs
		s.diag(err.Error())
		return
	}
	s.note(err.Error(), true)
}

// client returns the server's live client, or nil when disconnected.
func (s *server) client() *Client {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.c
}

// config returns the server's current declaration, which /mcp reload may replace.
func (s *server) config() ServerConfig {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg
}

// writeProgress routes a progress notification's fields to the matching call.
func (s *server) writeProgress(fields map[string]any) {
	token := fields["progressToken"]
	var key int64
	switch v := token.(type) {
	case float64:
		key = int64(v)
	default:
		return
	}
	value, _ := fields["progress"].(float64)
	c := s.client()
	if c == nil {
		return
	}
	c.writeProgress(key, fmt.Sprintf("progress %.0f", value))
}

// watchServer streams a stdio child's stderr into the ring log and, when the
// process exits (stderr EOF), reconnects with capped backoff. c is the client dial
// installed: threading it through pins this watcher to that one connection.
// Network servers have no child to supervise and return immediately.
func (m *Manager) watchServer(s *server, c *Client) {
	if c == nil {
		return
	}
	stderr, ok := mcpclient.GetStderr(c.c)
	if !ok || stderr == nil { // network server: no process to watch for death
		return
	}
	br := bufio.NewReader(stderr)
	for {
		line, err := br.ReadBytes('\n') // one log entry per line, unbounded so nothing is dropped
		if len(line) > 0 {
			text := strings.TrimRight(strings.TrimSuffix(string(line), "\n"), "\r")
			if text != "" {
				s.diag("stderr: " + text)
			}
		}
		if err != nil { // EOF or read error means the child exited
			break
		}
	}
	m.reconnect(s, c)
}

// maxReconnectWait caps the exponential backoff between reconnection attempts.
const maxReconnectWait = 30 * time.Second

// reconnect marks a stdio server's death and begins the retry loop. dead is the
// client whose stderr EOF arrived: it must still be the installed one, so a stale
// watcher cannot tear down a successor connected inside its lag window. Tools are
// deregistered while down so the model never calls into a dead process. On success
// connect() re-registers them restoring the pre-death enabled set.
func (m *Manager) reconnect(s *server, dead *Client) {
	if dead == nil { // nothing was watched, nothing can exit
		return
	}
	keep := m.captureKeep(s) // registrar call stays off s.mu
	s.mu.Lock()
	if s.c != dead { // a disconnect or successor owns the server now; this notice is stale
		s.mu.Unlock()
		s.diag("stale exit notice ignored")
		return
	}
	s.reopenKeep = keep
	s.down = true
	s.failures = 1
	s.c = nil
	s.loopSeq++ // a death supersedes any parked loop from an earlier failed first dial
	gen := s.loopSeq
	s.mu.Unlock()
	_ = dead.Close() // sweep the dead child's process group
	m.opts.Registrar.Unregister(s.source)
	m.updateStatus() // a dead server's tools drop out of the ratio while it is down
	s.note("server exited; reconnecting", true)
	m.reconnectLoop(s, gen)
}

// reconnectLoop retries a down server with capped exponential backoff until it is
// back, the manager closes, or a manual connect, disconnect or reload removal
// resolves it. gen is the loopSeq value captured when this loop was spawned: once
// a newer loop exists this one exits rather than double-dialing alongside it.
func (m *Manager) reconnectLoop(s *server, gen int) {
	for attempt := 2; ; attempt++ {
		select {
		case <-m.ctx.Done():
			return
		case <-time.After(m.backoff(attempt - 1)):
		}
		if s.loopSuperseded(gen) {
			return
		}
		// pin intent before the settled check, so a disconnect racing past it cannot
		// be reverted by this loop's own dial
		disc := s.discSnapshot()
		if m.settled(s) { // a manual /mcp connect or disconnect resolved it meanwhile
			return
		}
		s.mu.Lock()
		s.failures = attempt
		s.mu.Unlock()
		if err := m.connectSince(m.ctx, s.name, s, disc); err == nil {
			return // connect re-registered tools and started a fresh watcher
		}
		if s.loopSuperseded(gen) { // a spawn landed while this loop was dialing
			return
		}
	}
}

// retryDial starts the reconnect loop for a stdio server whose dial failed, so
// one that is offline or not yet installed comes up on its own. Skipped when the
// failure came from an explicit disconnect or reload removal, or a loop already
// owns the server. The spawn supersedes any older loop parked in backoff: a
// disconnect cleared down underneath it, so the down check cannot see it.
func (m *Manager) retryDial(name string, s *server, disc int) {
	if m.dropped(name, s) { // removal racing this check self-heals: settled drops the loop
		return
	}
	if transportKind(s.config()) != TransportStdio {
		return
	}
	// one critical section: a disconnect landing after a separate check could set
	// down back to true here and reconnect a server the user just cut off
	s.mu.Lock()
	if s.discSeq != disc || s.down {
		s.mu.Unlock()
		return
	}
	s.down = true
	s.failures = 1
	s.loopSeq++
	gen := s.loopSeq
	s.mu.Unlock()
	go m.reconnectLoop(s, gen)
}

// loopSuperseded reports whether a newer reconnect loop has claimed the server,
// so this generation must exit rather than double-dial alongside it.
func (s *server) loopSuperseded(gen int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loopSeq != gen
}

// settled reports whether some other path (manual connect or disconnect, or a
// reload removing the server) has taken the server out of the reconnect loop.
func (m *Manager) settled(s *server) bool {
	if m.dropped(s.name, s) {
		return true
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	return !s.down || s.c != nil
}

// reconnectDelay is the capped exponential backoff before retry n (0-based). The
// loop starts at n=1, so the real sequence is 1s, 2s, 4s, ... up to maxReconnectWait.
func reconnectDelay(n int) time.Duration {
	d := 125 * time.Millisecond << uint(min(n+2, 9))
	if d > maxReconnectWait {
		return maxReconnectWait
	}
	return d
}

// note records a line in the server's log and surfaces it as a notice.
func (s *server) note(msg string, warn bool) {
	s.logs.add(fmt.Sprintf("[%s] %s", time.Now().Format("15:04:05"), msg))
	if s.notice != nil {
		s.notice(msg, warn)
	}
}

// sawWarn reports whether msg was already surfaced, marking it seen. A repeated
// warning names the same defect (re-discovery on reconnect and list_changed),
// so repeats stay in the log rather than history.
func (s *server) sawWarn(msg string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.warned == nil {
		s.warned = make(map[string]bool)
	}
	if s.warned[msg] {
		return true
	}
	s.warned[msg] = true
	return false
}

// diag records a line only in /mcp logs, so routine diagnostics stay out of history.
func (s *server) diag(msg string) {
	s.logs.add(fmt.Sprintf("[%s] %s", time.Now().Format("15:04:05"), msg))
}

// RefreshStatus republishes the mcp status segment after a tool-set change made
// outside the manager (e.g. /tools toggling). Active counts non-disabled tools.
func (m *Manager) RefreshStatus() { m.updateStatus() }

// updateStatus recomputes and pushes the ratio <active>/<discovered> across every
// configured server, or clears the segment when none are configured. Active is how
// many real MCP tools are currently presented to the agent (minus any disabled by
// config or /tools), and discovered is how many are registered.
func (m *Manager) updateStatus() {
	if m.opts.Status == nil {
		return
	}
	names := m.ServerNames()
	if len(names) == 0 {
		m.opts.Status("", "") // nothing configured, clear any stale segment
		return
	}
	var active, discovered int
	for _, name := range names {
		s := m.serverByName(name)
		if s == nil {
			continue
		}
		registered := m.opts.Registrar.AllNames(s.source)
		disabled := bulk.SliceToSet(m.opts.Registrar.DisabledNames(s.source))
		discovered += len(registered)
		for _, n := range registered {
			if _, ok := disabled[n]; !ok {
				active++
			}
		}
	}
	// the short form is the bare ratio: narrow rows collapse it, dropping the label
	m.opts.Status(fmt.Sprintf("mcp: %d/%d", active, discovered), fmt.Sprintf("%d/%d", active, discovered))
}
