package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/go-analyze/bulk"

	"github.com/jentfoo/ajent/pkg/config"
	"github.com/jentfoo/ajent/pkg/ctl"
	"github.com/jentfoo/ajent/pkg/paths"
	"github.com/jentfoo/ajent/pkg/session"
	"github.com/jentfoo/ajent/pkg/tui"
)

const (
	// controlSocketMax is the sun_path budget the enable path guards: linux
	// allows 108 bytes, darwin 104, and 100 leaves room for the terminator.
	controlSocketMax = 100

	// tokenPrefixLen is how much of a writer token names one instance's files:
	// short enough for the socket budget, taken from the id's tail so tokens
	// minted in the same second still name different instances.
	tokenPrefixLen = 8

	// connQueue is the soft bound on one connection's staged outbound lines:
	// past it a connection whose writer stopped flushing is dropped. Hard item
	// and byte caps live beside it in control_conn.go.
	connQueue = 256

	// connDrainWait bounds Close's wait for every connection's writer to drain
	// its staged lines (session.exit included) into the socket, so a peer that
	// stopped reading never extends shutdown past the bound.
	connDrainWait = 250 * time.Millisecond

	// laneQuiesceWait bounds the shutdown wait for the executor and state lanes
	// to finish the verb or transaction they hold, so session.exit can never
	// publish before a rewind's branch.changed.
	laneQuiesceWait = 250 * time.Millisecond

	// controlNoticeKey keys notices about the socket itself (refusals, verified
	// connects), replacing rather than stacking across connections.
	controlNoticeKey = "control"

	// gcStaleRegistry is how old a registry file must be before its writer can
	// be judged dead, so a starting instance's files are never judged by a racer.
	// Collection is passive: the recorded PID is the liveness proof, never a dial,
	// so launching an instance never rings a peer's accept log.
	gcStaleRegistry = time.Minute

	// acceptBackoff is the retry delay after a temporary accept failure, so a
	// transient fd exhaustion cannot become a live-looking zombie.
	acceptBackoff = 25 * time.Millisecond
)

// controlLayout derives one instance's files under the control directory:
// <control>/<sessionID>/<token8>.sock plus its <token8>.json registry entry.
// The token is the writer slot token, minted before any entry could append, so
// every serving instance has one and a process only ever removes paths
// carrying its own token. The control directory is created and pinned to 0700,
// with a warning naming any wider mode found there.
func controlLayout(sessionID, token string) (dir, sock, reg string, warn string, err error) {
	base, warn, err := paths.SubDir(paths.ControlDirName)
	if err != nil {
		return "", "", "", "", err
	}
	dir = filepath.Join(base, sessionID)
	if err := os.MkdirAll(dir, paths.DirPerm); err != nil {
		return "", "", "", "", err
	}
	prefix := tokenSuffix(token)
	sock = filepath.Join(dir, prefix+".sock")
	reg = filepath.Join(dir, prefix+".json")
	if len(sock) >= controlSocketMax {
		return "", "", "", "", fmt.Errorf(
			"control socket path %s is %d bytes, over the %d-byte unix socket limit; move the ajent home closer to the filesystem root",
			sock, len(sock), controlSocketMax)
	}
	return dir, sock, reg, warn, nil
}

// tokenSuffix takes a token's trailing chars. The random tail sits at the low
// end of the packed id, so this window always holds all 28 tail bits plus some
// second bits, keeping simultaneous writers on distinct file names.
func tokenSuffix(token string) string {
	if len(token) > tokenPrefixLen {
		return token[len(token)-tokenPrefixLen:]
	}
	return token
}

// bindControlListener binds one instance's socket. There is no probe: sockets
// are per instance, so a file already at the path is a dead leftover of this
// token's own previous life and is unlinked before rebinding. A non-socket
// file is never removed.
func bindControlListener(ctx context.Context, path string) (net.Listener, error) {
	if fi, err := os.Stat(path); err == nil {
		if fi.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("control socket path %s exists and is not a socket; move it aside", path)
		}
		_ = os.Remove(path) // this token's own dead socket from a SIGKILL: safe to rebind
	}
	ln, err := (&net.ListenConfig{}).Listen(ctx, "unix", path)
	if err != nil {
		return nil, err
	}
	// same-user access only: the 0700 parent already gates other users, the
	// chmod pins the socket itself for any dir-permission slip
	if err := os.Chmod(path, 0o600); err != nil {
		_ = ln.Close()
		_ = os.Remove(path) // never leave a dead socket at the path
		return nil, err
	}
	return ln, nil
}

// controlServer serves one session's control socket: any number of read-only
// observers, each with an independently bounded outbound stage. Delivery never
// blocks the session; a slow or gone consumer is dropped. Sockets are per
// instance and named for this process's writer token, so two ajent processes
// serving one session coexist and no path removal can cross instances.
type controlServer struct {
	hub     *sessionHub
	dialogs *interactionBroker
	path    string
	modes   controlModes
	// transcriptPath locates the recorded transcript for hello, empty when
	// recording is off: controllers backfill from this file, not over the wire
	transcriptPath string
	// instance identity: this writer's token and the files it owns. Removal is
	// always by these paths, so a newer instance's socket is untouchable. started
	// is stamped once, so registry rewrites never drift the announced start time.
	token   string
	regPath string
	started int64 // unix millis

	ln         net.Listener
	mu         sync.Mutex
	conns      map[*controlConn]struct{}
	closed     bool
	admitting  sync.WaitGroup   // admissions past the accept gate, drained before the end event
	seat       *controlConn     // the connection holding the session's single control seat
	seatHolder string           // its announced name, for refusal errors naming the holder
	exec       *controlExecutor // the lane every mutating verb runs on
	lane       *stateLane       // the branch-swap lane Close drains before exit
}

// controlRegistry is the discovery record beside the socket, written after
// listen so a reader never sees a socket with no entry. Rewritten by atomic
// rename on seat changes and session renames, so pickers stay current without
// dialing. The shape is ctl's shared wire contract; additive fields only.
type controlRegistry = ctl.Instance

// controlModes names the run shapes one serving socket can belong to.
type controlModes struct {
	serve   bool // serve mode: the socket is the only front end
	oneshot bool // one-shot run: observers plus submit/interrupt, other writes refuse
}

// startControl binds the session's control socket and starts serving it,
// attaching the control observers first so every observable change from here
// on fans out. Returned warnings are startup-level (a tightened directory
// mode), meant for the same surface as a failed start. Connections are served
// only once start runs, after driver wiring completes; Close unlinks this
// instance's files, callers run it on every return path.
func startControl(ctx context.Context, hub *sessionHub, dialogs *interactionBroker, rec *sessRec, modes controlModes, lane *stateLane) (*controlServer, []string, error) {
	snap := hub.Snapshot()
	if snap.SessionID == "" || rec == nil || rec.w == nil {
		return nil, nil, errors.New("control needs a recorded session; none is open")
	}
	token := rec.w.Token()
	_, sock, reg, warn, err := controlLayout(snap.SessionID, token)
	if err != nil {
		return nil, nil, err
	}
	ln, err := bindControlListener(ctx, sock)
	if errors.Is(err, syscall.ENOENT) {
		// the GC removed the session directory between our mkdir and the bind,
		// seeing it empty: recreate it and retry once
		if mkErr := os.MkdirAll(filepath.Dir(sock), paths.DirPerm); mkErr == nil {
			ln, err = bindControlListener(ctx, sock)
		}
	}
	if err != nil {
		return nil, nil, err
	}
	srv := &controlServer{
		hub: hub, dialogs: dialogs, path: sock,
		modes: modes,
		ln:    ln, conns: make(map[*controlConn]struct{}),
		token: token, regPath: reg, started: time.Now().UnixMilli(),
		exec: newControlExecutor(ctx), lane: lane,
	}
	srv.transcriptPath = rec.w.Path()
	srv.writeRegistry()
	// registry rewrites ride the hub's rename seam, so pickers learn renames
	// without dialing
	hub.renameObs = srv.writeRegistry
	var warns []string
	if warn != "" {
		warns = append(warns, warn)
	}
	// one passive sweep: this start collects peers that died since the last
	// one, judged by recorded pid alone so startup never dials a serving peer.
	// The base pins here rather than in collectStale: the goroutine runs when
	// scheduled and must stay on this instance's home even if AJENT_HOME moved.
	base, _, err := paths.SubDir(paths.ControlDirName)
	if err != nil {
		return nil, nil, err
	}
	go srv.collectStale(base)

	// observe everything before serving: stream events, rendered surfaces,
	// dialogs and transcript appends, each republished as a seq'd event.
	// The control server owns the emitter set today; a second consumer would
	// compose its own layer on top.
	hub.Register(&ctlStreamSink{hub: hub})
	dialogs.observe(controlDialogHooks(hub))
	rec.w.WatchAppend(srv.entryAppended)
	return srv, warns, nil
}

// writeRegistry publishes this instance's discovery record: who serves, where,
// and whether the seat is held. Best effort: a failed write only hides this
// instance from pickers, the socket still serves. The closed check and the
// write share one critical section, so a rewrite cannot land after Close's
// removal and resurrect the files.
func (s *controlServer) writeRegistry() {
	snap := s.hub.Snapshot()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return // Close removed or will remove the files: nothing left to publish
	}
	reg := controlRegistry{
		SessionID:   snap.SessionID,
		SessionName: snap.SessionName,
		Workspace:   snap.Workspace,
		Model:       snap.Model.Key,
		StartedAt:   s.started,
		PID:         os.Getpid(),
		Token:       s.token,
		Socket:      s.path,
		SeatHeld:    s.seat != nil,
		Oneshot:     s.modes.oneshot,
	}
	b, err := json.Marshal(reg)
	if err != nil {
		return
	}
	_ = config.WriteFileAtomic(s.regPath, b, 0o600)
}

// collectStale removes registry and socket files whose instance died: the
// registry is old enough that its writer had time to finish starting and the
// recorded PID no longer exists. Collection is passive, judged on the PID
// alone, so a starting instance never connects to the peers it sweeps and no
// serving instance sees a connect for being alive. Empty per-session
// directories go with them. A reused PID reads as alive, which only delays
// collection of that one record until the next sweep after the reuse ends.
// The caller pins base so a delayed run never re-resolves AJENT_HOME.
func (s *controlServer) collectStale(base string) {
	sessions, err := os.ReadDir(base)
	if err != nil {
		return
	}
	for _, dir := range sessions {
		if !dir.IsDir() {
			continue
		}
		dirPath := filepath.Join(base, dir.Name())
		entries, err := os.ReadDir(dirPath)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() || filepath.Ext(e.Name()) != ".json" {
				continue
			}
			regPath := filepath.Join(base, dir.Name(), e.Name())
			fi, err := os.Stat(regPath)
			if err != nil || time.Since(fi.ModTime()) < gcStaleRegistry {
				continue // fresh: its writer may still be binding
			}
			var reg controlRegistry
			b, rerr := os.ReadFile(regPath)
			if rerr != nil || json.Unmarshal(b, &reg) != nil || reg.Socket == "" {
				continue
			}
			if reg.Token == s.token {
				continue // own record: known alive without asking anyone
			}
			if !pidDead(reg.PID) {
				continue // alive, or a PID reuse the sweep must not judge
			}
			_ = os.Remove(regPath)
			_ = os.Remove(reg.Socket)
		}
		// an empty session directory is clutter once every registry died off
		if left, lerr := os.ReadDir(dirPath); lerr == nil && len(left) == 0 {
			_ = os.Remove(dirPath)
		}
	}
}

// pidDead reports whether no process with pid exists, judged with signal zero:
// it delivers nothing, EPERM means a live process this user cannot signal (a
// PID reuse by another user), and anything undecidable reads as alive so the
// sweep only ever removes on proof of death. The os layer folds ESRCH into
// os.ErrProcessDone, so both spellings of "no such process" count.
func pidDead(pid int) bool {
	if pid <= 0 {
		return false // no recorded pid: nothing to judge, leave the record
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	err = proc.Signal(syscall.Signal(0))
	return errors.Is(err, syscall.ESRCH) || errors.Is(err, os.ErrProcessDone)
}

// start begins serving connections and running the executor lane. Called after
// driver wiring completes so no request reads a half-built hub: the bind
// happened earlier in startControl, and dials since then wait in the accept
// backlog.
func (s *controlServer) start() {
	s.exec.start()
	go s.acceptLoop()
}

// acceptLoop serves connections until Close retires the listener. Temporary
// failures (fd exhaustion, aborted connects) log and back off instead of
// killing the loop, so a transient storm cannot produce a live-looking zombie.
func (s *controlServer) acceptLoop() {
	for {
		nc, err := s.ln.Accept()
		if err != nil {
			// temporary failures leave the listener alive: per-process or
			// per-system fd exhaustion, and a peer that vanished between connect
			// and accept (errors.Is unwraps net.OpError)
			if errors.Is(err, syscall.EMFILE) || errors.Is(err, syscall.ENFILE) ||
				errors.Is(err, syscall.ECONNABORTED) || errors.Is(err, syscall.ENOBUFS) {
				s.logControl(tui.LevelWarn, "accept retry: "+err.Error())
				time.Sleep(acceptBackoff)
				continue
			}
			return // closed, or the listener died: nothing left to accept
		}
		if !s.admitGate(nc) {
			continue
		}
		go s.serveConn(nc)
	}
}

// admitGate registers one accepted socket for admission, closing it outright
// once Close began. Safe against Close's concurrent drain.
func (s *controlServer) admitGate(nc net.Conn) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		_ = nc.Close()
		return false
	}
	s.admitting.Add(1) // under mu behind closed: no late Add races Close's Wait
	return true
}

// serveConn admits one gated socket and, when verified, serves it. The
// credential check, refusal write and hello flush hold bounded waits that must
// never delay Close, seat operations, or another accept.
func (s *controlServer) serveConn(nc net.Conn) {
	defer s.admitting.Done()
	if s.admit(nc) {
		s.track(nc)
	}
}

// admit verifies one accepted connection before anything is served. The
// peer's credentials come from the kernel's connect-time snapshot, never the
// wire, so a connect from any other uid closes at once with a refused event
// in place of hello.
func (s *controlServer) admit(nc net.Conn) bool {
	peer, perr := peerCredentials(nc)
	if perr == nil && !peer.sameUser() {
		perr = fmt.Errorf("peer uid %d is not this session's user %d", peer.UID, os.Geteuid())
	}
	if perr != nil {
		writeControlRefusal(nc, perr)
		_ = nc.Close()
		s.logControl(tui.LevelWarn, "refused control connection: "+perr.Error())
		return false
	}
	// the verified peer, the host-side twin of --attach logging the host pid it dials
	msg := fmt.Sprintf("control connection from uid %d", peer.UID)
	if peer.PID > 0 {
		msg = fmt.Sprintf("control connection from pid %d", peer.PID)
	}
	s.logControl(tui.LevelInfo, msg)
	return true
}

// logControl pins one socket-lifecycle line to the local surface: a keyed
// notice in an interactive run, stderr under serve mode where no terminal
// renders. These never enter the control event stream: connect noise would
// consume seqs and replay back to every observer.
func (s *controlServer) logControl(level tui.Level, msg string) {
	if s.hub.Interactive() {
		s.hub.ui.NotifyKeyedLocal(controlNoticeKey, msg, level)
		return
	}
	_, _ = fmt.Fprintf(os.Stderr, "ajent: control: %s\n", msg)
}

// track finishes admitting one verified socket as a connection: the greeting
// flush runs before the serving set is touched, and its 5s write bound delays
// only this admission, never Close, seat operations or another accept.
func (s *controlServer) track(nc net.Conn) {
	c := newControlConn(s, nc)
	s.mu.Lock()
	s.conns[c] = struct{}{}
	s.mu.Unlock()
	c.start()
}

// remove drops a connection from the serving set, freeing the control seat
// with it: death releases immediately and a new controller attaches at once.
// The registry follows, so pickers see the seat open without dialing.
func (s *controlServer) remove(c *controlConn) {
	s.mu.Lock()
	delete(s.conns, c)
	wasSeat := s.seat == c
	if wasSeat {
		s.seat = nil
		s.seatHolder = ""
	}
	s.mu.Unlock()
	if wasSeat {
		s.writeRegistry()
	}
}

// Close stops accepting, drains the executor and state lanes a bounded while
// so no verb can publish after the end, announces session.exit to every
// connection, joins each writer a bounded while so the staged lines reach the
// wire before main can exit, then unlinks this instance's own socket and
// registry. Only paths carrying this token are ever removed, so a newer
// instance's files are untouchable. Idempotent.
func (s *controlServer) Close(reason string) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	s.mu.Unlock()

	_ = s.ln.Close()
	// admissions drain first, so every gated conn hears the end event
	s.admitting.Wait()

	s.mu.Lock()
	conns := bulk.MapKeysSlice(s.conns)
	s.conns = nil
	s.seat = nil
	s.seatHolder = ""
	sock := s.path
	reg := s.regPath
	s.mu.Unlock()

	// a rewind still holding either lane would publish branch.changed after
	// the end event, so both drain first, sharing one overall bound
	deadline := time.Now().Add(laneQuiesceWait)
	execHit := s.exec.quiesce(time.Until(deadline))
	laneHit := s.lane.quiesce(time.Until(deadline))
	if execHit || laneHit {
		_, _ = fmt.Fprintf(os.Stderr, "ajent: control: lane quiesce bound hit; exiting with a transaction unsettled\n")
	}
	s.hub.publish(ctl.EventSessionExit, ctl.SessionExitData{Reason: reason})
	for _, c := range conns {
		c.detach(true)
	}
	joinWriters(conns)
	_ = os.Remove(sock)
	_ = os.Remove(reg)
}

// joinWriters waits for every detached connection's writer loop to return,
// under one overall bound: each staged line, exit included, is on the wire or
// its write deadline expired before Close returns. A stalled peer's writer
// keeps grinding past the bound and loses fail-open, dropped by process exit
// like any other consumer that stopped reading.
func joinWriters(conns []*controlConn) {
	timer := time.NewTimer(connDrainWait)
	defer timer.Stop()
	for _, c := range conns {
		select {
		case <-c.wrote:
		case <-timer.C:
			return
		}
	}
}

// entryAppended announces one transcript entry written after attach. Wired
// onto the recorder wrapper success path, never fired for resume-time reads.
// The head note rides along so a later rewind's branch.changed carries the real
// pre-switch head.
func (s *controlServer) entryAppended(e session.Entry) {
	s.hub.noteAppend(e.ID)
	s.hub.publish(ctl.EventEntryAppend, ctl.EntryData{Entry: ctlEntry(e)})
}
