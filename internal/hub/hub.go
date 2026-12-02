// Package hub contains the central server: scheduler, agent connections,
// status evaluation, notifications and the HTTP API.
package hub

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/federico-it/pingtxt/internal/check"
	"github.com/federico-it/pingtxt/internal/expiry"
	"github.com/federico-it/pingtxt/internal/protocol"
	"github.com/federico-it/pingtxt/internal/store"
)

// LocalLocation is the id of the hub's built-in probe location.
const LocalLocation = "local"

// Monitor statuses.
const (
	StatusPending  = "pending"
	StatusUp       = "up"
	StatusDown     = "down"
	StatusDegraded = "degraded"
	StatusPaused   = "paused"
	// StatusMaintenance is shown while a maintenance window covers the
	// monitor: checks keep running but no incidents or alerts are raised.
	StatusMaintenance = "maintenance"
)

// Config holds startup settings. PublicURL, LocalName, RetentionDays and
// DisableLocal only seed the database on first start: afterwards they are
// edited from the web UI (settings page).
type Config struct {
	Addr          string
	DataDir       string
	RetentionDays int
	PublicURL     string
	AgentDir      string
	LocalName     string
	Version       string
	DisableLocal  bool
	// DisableUpdateCheck turns the release check off on first start.
	DisableUpdateCheck bool
	// DisableTelemetry turns the anonymous usage stats off for good.
	DisableTelemetry bool
	// ConfigFile is a configuration as code file (YAML) applied at start and
	// whenever it changes; ConfigPrune deletes what it does not list.
	ConfigFile  string
	ConfigPrune bool
}

type locState struct {
	fails   int
	down    bool
	lastMsg string
	// lat holds the response times of the last slowWindow successful
	// checks, oldest first, to tell whether the location is slow.
	lat       []float64
	slow      bool
	slowLimit float64 // threshold the slow test used (ms)
	// degraded is set while the location's last check was OK but reported
	// a partial problem (a status page with a minor incident).
	degraded bool

	diagAt time.Time   // when the location last sent diagnostics
	diag   *check.Diag // diagnostics of the current failure, if any
	diagID int64       // their stored id
}

// slowWindow is how many successful checks the slow test looks at: the
// location is slow when their median is above the monitor's threshold, so
// one spike alone changes nothing.
const slowWindow = 3

// addLatency records the response time of a successful check.
func (ls *locState) addLatency(ms float64) {
	if len(ls.lat) == slowWindow {
		ls.lat = ls.lat[1:]
	}
	ls.lat = append(ls.lat, ms)
}

// median gives the median of the recorded response times, or -1 until the
// window is full.
func (ls *locState) median() float64 {
	if len(ls.lat) < slowWindow {
		return -1
	}
	v := slices.Clone(ls.lat)
	slices.Sort(v)
	return v[len(v)/2]
}

type monState struct {
	m *store.Monitor
	// next is the time of the next probe. For push monitors it is the
	// deadline for the next heartbeat.
	next     time.Time
	locs     map[string]*locState
	lastPing time.Time // push monitors only

	real     string      // status computed from the checks, ignoring maintenance
	inMaint  bool        // a maintenance window currently covers the monitor
	incident bool        // an incident is open (alerted as down)
	alerts   *alertState // alerts sent for the open incident, see escalation.go

	// autoSlow is the automatic slow threshold (ms) of each location with
	// enough history, for monitors set to store.SlowAuto.
	autoSlow map[string]float64

	// Dependencies, see dependencies.go.
	blockedBy    int64     // monitor down above this one (0 = not blocked)
	blockedSince int64     // unix ms
	hold         *depHold  // down alert waiting for fresh checks
	lastAt       time.Time // when the last result arrived

	busy  bool      // a local check is queued or running
	stats *monStats // last 24h of results, for the dashboard

	// raises are the incident changes decided by alertLocked and not yet
	// written, oldest first; raiseMu lets one goroutine at a time run them.
	// See queueRaiseLocked.
	raises  []pendingRaise
	raiseMu sync.Mutex
}

// pendingRaise is an incident change waiting to be written, see raise.
type pendingRaise struct {
	m     *store.Monitor
	alert string
	cause string
	at    int64 // unix ms
}

// Hub is the central server.
type Hub struct {
	cfg    Config
	store  *store.Store
	log    *slog.Logger
	notify *Notifier
	expiry expiryChecker

	mu       sync.Mutex
	agents   map[int64]*agentConn
	monitors map[int64]*monState
	maints   []*store.Maintenance
	// maintNoticeAt is when maintNoticeTick last ran (tick goroutine only).
	maintNoticeAt time.Time
	// warmUntil is when the monitors were loaded: older results are added to
	// the dashboard stats from the database by warmStats.
	warmUntil int64
	// started is when Run started (unix ms): agents offline before count
	// from then, see agentOfflineSince.
	started int64

	periods periodCache // dashboard bars over 1h, 7d and 30d, see period.go

	localQueue chan check.Job
	tests      testChecks                   // test checks waiting for an agent, see monitortest.go
	localIPv6  check.IPv6Watcher            // IPv6 connectivity of the built-in location
	skipped    atomic.Int64                 // local checks skipped: previous still running or pool full
	writer     atomic.Pointer[resultWriter] // batches result inserts while Run is active

	smu     sync.RWMutex
	general GeneralSettings
	auth    AuthSettings

	oidc       oidcDiscovery
	states     oauthStates
	oauth      oauthPending // OAuth consent requests and codes of MCP clients
	challenges challenges
	limits     loginLimits // brute force protection, see ratelimit.go
	httpClient *http.Client

	pages     statusPages
	subLimits subscribeLimits // status page subscriptions, see pageincidents.go
	hooks     pageHooks       // status page webhooks, see pagewebhooks.go

	metricsCache metricsCache
	updates      agentUpdates
	releases     releaseChecker
	telemetry    telemetry

	reports reportRunner // periodic email reports

	backupMu sync.Mutex // one snapshot at a time
	importMu sync.Mutex // one configuration import at a time
	codeSync *codeSync  // the configuration file, see configcode_api.go
	pushMu   sync.Mutex // one push relay registration at a time

	icons monitorIcons // see monitoricons.go

	la     liveActivities // Live Activity pushes, see liveactivity.go
	laWait time.Duration  // overrides laDebounce (tests only)
}

// New creates a hub.
func New(cfg Config, st *store.Store, log *slog.Logger) *Hub {
	h := &Hub{
		cfg:        cfg,
		store:      st,
		log:        log,
		notify:     NewNotifier(st, log),
		agents:     map[int64]*agentConn{},
		monitors:   map[int64]*monState{},
		localQueue: make(chan check.Job, localQueueSize),
	}
	h.general, h.auth = defaultGeneral(cfg), defaultAuth()
	h.notify.publicURL = func() string { return h.generalSettings().PublicURL }
	h.httpClient = &http.Client{Timeout: 15 * time.Second}
	h.releases.wake = make(chan struct{}, 1)
	h.telemetry.wake = make(chan struct{}, 1)
	h.la.wake = make(chan struct{}, 1)
	h.icons.wake = make(chan struct{}, 1)
	h.expiry.domains = expiry.NewDomains(h.httpClient)
	h.expiry.cache = map[string]domainCacheEntry{}
	if err := h.loadSettings(); err != nil {
		log.Error("load settings", "err", err)
	}
	h.ensureOAuthClients()
	h.reloadPageDomains()
	h.codeSync = &codeSync{path: cfg.ConfigFile, prune: cfg.ConfigPrune}
	return h
}

// AgentLocation returns the location id for an agent.
func AgentLocation(id int64) string { return "agent:" + strconv.FormatInt(id, 10) }

func parseAgentLocation(loc string) (int64, bool) {
	s, ok := strings.CutPrefix(loc, "agent:")
	if !ok {
		return 0, false
	}
	id, err := strconv.ParseInt(s, 10, 64)
	return id, err == nil
}

// Run starts the scheduler and maintenance loops until ctx is done.
func (h *Hub) Run(ctx context.Context) error {
	h.started = time.Now().UnixMilli()
	if err := h.reloadAll(); err != nil {
		return err
	}
	w := newResultWriter(h.store, h.log)
	h.writer.Store(w)
	go w.run()
	defer func() {
		// Stop the writer after the scheduler, flushing what is queued.
		h.writer.Store(nil)
		w.stop()
	}()
	go h.warmStats()
	for range localWorkers {
		go h.localWorker(ctx)
	}
	go h.maintenance(ctx)
	go h.expiryLoop(ctx)
	go h.backupLoop(ctx)
	go h.reportLoop(ctx)
	go h.releaseLoop(ctx)
	go h.telemetryLoop(ctx)
	go h.agentUpdateLoop(ctx)
	go h.escalationLoop(ctx)
	go h.agentOfflineLoop(ctx)
	go h.liveActivityLoop(ctx)
	go h.pageWatchLoop(ctx)
	go h.codeSyncLoop(ctx)
	go h.iconLoop(ctx)
	go h.localIPv6.Run(ctx, 10*time.Minute)
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case now := <-t.C:
			h.tick(ctx, now)
		}
	}
}

func (h *Hub) reloadAll() error {
	ms, err := h.store.ListMonitors()
	if err != nil {
		return err
	}
	if err := h.MaintenancesChanged(); err != nil {
		return err
	}
	now := time.Now()
	open := h.loadAlerts(now.UnixMilli())
	h.mu.Lock()
	defer h.mu.Unlock()
	h.warmUntil = now.UnixMilli()
	for _, m := range ms {
		next := now.Add(firstRunOffset(m))
		if m.Type == check.TypePush {
			// Give jobs a full period after a restart before calling them late.
			next = now.Add(pushWindow(m))
		}
		h.monitors[m.ID] = &monState{m: m, next: next, locs: map[string]*locState{}, incident: open[m.ID] != nil, alerts: open[m.ID], stats: &monStats{since: h.warmUntil}}
	}
	return nil
}

// MonitorChanged reloads one monitor after an API change (or removes it).
// CheckNow moves the next check of a monitor to now. The scheduler picks it
// up on its next tick.
func (h *Hub) CheckNow(id int64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if st, ok := h.monitors[id]; ok && !st.m.Paused {
		st.next = time.Now()
	}
}

func (h *Hub) MonitorChanged(id int64) {
	h.LiveActivitiesChanged() // paused, renamed or deleted: the incidents shown change
	h.iconsSoon()             // new monitor or new target: look for its icon
	m, err := h.store.Monitor(id)
	h.mu.Lock()
	defer h.mu.Unlock()
	if err != nil {
		delete(h.monitors, id)
		return
	}
	next := time.Now()
	if m.Type == check.TypePush {
		next = next.Add(pushWindow(m))
	}
	if st, ok := h.monitors[id]; ok {
		st.m = m
		st.next = next
		if m.SlowMs == store.SlowAuto && st.autoSlow == nil {
			go h.updateSlowLimits(time.Now()) // just switched to automatic
		}
		// Drop states of locations no longer assigned.
		keep := map[string]bool{}
		for _, l := range h.locationsOf(m) {
			keep[l] = true
		}
		for l := range st.locs {
			if !keep[l] {
				delete(st.locs, l)
			}
		}
		if m.Paused {
			st.locs = map[string]*locState{}
			st.real = ""
			st.incident = false // pausing resolves open incidents
			st.alerts = nil
			st.blockedBy, st.blockedSince, st.hold = 0, 0, nil
		}
		// Re-evaluate maintenance on the next tick (pause/resume resets status).
		st.inMaint = false
		return
	}
	h.monitors[id] = &monState{m: m, next: next, locs: map[string]*locState{}, stats: &monStats{}}
}

func (h *Hub) locationsOf(m *store.Monitor) []string {
	if m.Type == check.TypePush {
		return []string{PushLocation}
	}
	if len(m.Locations) == 0 {
		return []string{LocalLocation}
	}
	return m.Locations
}

func jobFor(m *store.Monitor) check.Job {
	var limits *check.ServerLimits
	if m.Type == check.TypeServer {
		l := m.ServerLimits
		limits = &l
	}
	return check.Job{
		ServerLimits:   limits,
		ID:             fmt.Sprintf("%d-%d", m.ID, time.Now().UnixNano()),
		MonitorID:      m.ID,
		Type:           m.Type,
		Target:         m.Target,
		TimeoutMs:      m.TimeoutMs,
		Method:         m.Method,
		ExpectedStatus: m.ExpectedStatus,
		Keyword:        m.Keyword,
		KeywordInvert:  m.KeywordInvert,
		DNSRecord:      m.DNSRecord,
		DNSServer:      m.DNSServer,
		DNSExpected:    m.DNSExpected,
		IgnoreTLS:      m.IgnoreTLS,
		Headers:        m.Headers,
		Body:           m.Body,
		Assertions:     m.Assertions,
		PingCount:      m.PingCount,
		PingLossPct:    m.PingLossPct,
		Steps:          m.Steps,
		ClientCert:     m.ClientCert,
		ClientKey:      m.ClientKey,
	}
}

func (h *Hub) tick(ctx context.Context, now time.Time) {
	h.pauseTick(now)
	h.maintTick(now)
	h.maintNoticeTick(now)
	h.depTick(now)
	type dispatch struct {
		loc string
		job check.Job
	}
	var work []dispatch
	var missed []check.Result
	gs := h.generalSettings()
	defFamily := gs.IPFamily
	h.mu.Lock()
	for _, st := range h.monitors {
		if st.m.Paused || now.Before(st.next) {
			continue
		}
		if st.m.Type == check.TypePush {
			missed = append(missed, missedHeartbeat(st, now))
			continue
		}
		iv := time.Duration(max(st.m.IntervalSec, 10)) * time.Second
		// Keep the monitor on its own slot instead of drifting by the tick
		// delay; if it fell behind (paused, skipped), restart from now.
		st.next = st.next.Add(iv)
		if !st.next.After(now) {
			st.next = now.Add(iv)
		}
		job := jobFor(st.m)
		for _, loc := range h.locationsOf(st.m) {
			job.IPFamily = h.familyAtLocked(st.m, loc, defFamily)
			job.Diagnose = h.wantDiagLocked(st, loc, gs, now)
			if loc == LocalLocation {
				if st.busy {
					// The previous local check has not finished yet: skip
					// this round instead of piling up checks.
					h.skipped.Add(1)
					continue
				}
				st.busy = true
			}
			work = append(work, dispatch{loc, job})
		}
	}
	h.mu.Unlock()

	for _, r := range missed {
		h.HandleResult(PushLocation, r)
	}
	for _, w := range work {
		if w.loc == LocalLocation {
			if !h.localEnabled() {
				h.setIdle(w.job.MonitorID)
				continue
			}
			select {
			case h.localQueue <- w.job:
			default:
				// All workers are busy and the queue is full.
				h.skipped.Add(1)
				h.setIdle(w.job.MonitorID)
			}
			continue
		}
		id, ok := parseAgentLocation(w.loc)
		if !ok {
			continue
		}
		h.mu.Lock()
		ac := h.agents[id]
		h.mu.Unlock()
		if ac == nil {
			continue // offline: skipped, it does not count toward status
		}
		job := w.job
		ac.send(protocol.Message{Type: protocol.TypeJob, Job: &job})
	}
}

// IP families of a monitor (store.Monitor.IPFamily and the instance
// default). Jobs use check.IPAny for "either".
const (
	ipDefault = 0 // monitor: follow the instance default
	ipEither  = 1 // IPv4 or IPv6, whichever connects first
)

// monitorFamily resolves a monitor's IP family (ipEither, IPv4, IPv6 or
// IPBoth), applying the instance default.
func monitorFamily(m *store.Monitor, def int) int {
	if m.IPFamily != ipDefault {
		return m.IPFamily
	}
	if def == ipDefault {
		return ipEither
	}
	return def
}

func needsIPv6(f int) bool { return f == check.IPv6 || f == check.IPBoth }

// locationIPv6 returns the IPv6 connectivity of a location (check.IPv6Yes,
// IPv6No or IPv6Unknown). Offline agents keep the last reported state.
func (h *Hub) locationIPv6(loc string) int32 {
	if id, ok := parseAgentLocation(loc); ok {
		h.mu.Lock()
		ac := h.agents[id]
		h.mu.Unlock()
		if ac == nil {
			if a, err := h.store.Agent(id); err == nil {
				return int32(a.IPv6)
			}
			return check.IPv6Unknown
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.locationIPv6Locked(loc)
}

// locationIPv6Locked is locationIPv6 for online locations, with h.mu held.
func (h *Hub) locationIPv6Locked(loc string) int32 {
	if loc == LocalLocation {
		return h.localIPv6.State()
	}
	if id, ok := parseAgentLocation(loc); ok {
		if ac := h.agents[id]; ac != nil {
			return ac.ipv6.Load()
		}
	}
	return check.IPv6Unknown
}

// familyAtLocked is the IP family a monitor's check runs with at a location,
// as sent in the job. Where IPv6 does not work, "either" and the instance
// default check over IPv4 (an IPv6 one chosen on the monitor itself cannot
// be saved for that location, see checkIPv6Locations).
func (h *Hub) familyAtLocked(m *store.Monitor, loc string, def int) int {
	if m.Type == check.TypePush || m.Type == check.TypeDocker {
		return check.IPAny // no network check of their own
	}
	f := monitorFamily(m, def)
	if h.locationIPv6Locked(loc) == check.IPv6No && (f == ipEither || (m.IPFamily == ipDefault && needsIPv6(f))) {
		return check.IPv4
	}
	if f == ipEither {
		return check.IPAny
	}
	return f
}

// localWorker runs checks for the hub's built-in location. A fixed pool of
// workers bounds the number of checks (and goroutines) in flight.
func (h *Hub) localWorker(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case job := <-h.localQueue:
			r := check.Run(ctx, job)
			if ctx.Err() == nil {
				h.HandleResult(LocalLocation, r)
			}
			h.setIdle(job.MonitorID)
		}
	}
}

func (h *Hub) setIdle(id int64) {
	h.mu.Lock()
	if st := h.monitors[id]; st != nil {
		st.busy = false
	}
	h.mu.Unlock()
}

// HandleResult stores a result and re-evaluates the monitor status.
func (h *Hub) HandleResult(loc string, r check.Result) {
	gs := h.generalSettings()
	defPct := gs.DegradedPct
	h.mu.Lock()
	st, ok := h.monitors[r.MonitorID]
	if !ok || st.m.Paused {
		h.mu.Unlock()
		return
	}
	allowed := false
	for _, l := range h.locationsOf(st.m) {
		if l == loc {
			allowed = true
		}
	}
	if !allowed {
		h.mu.Unlock()
		return
	}
	m := st.m
	if msg := oldAgentError(m, loc, r); msg != "" {
		r.OK = false
		r.Message = msg
	}
	// An agent built before response rules existed ignores them and would
	// report the monitor up: fail instead, so the problem is visible.
	if r.OK && len(m.Assertions) > 0 && r.Asserted < len(m.Assertions) && loc != LocalLocation {
		r.OK = false
		r.Message = "this agent cannot check response rules: update it"
	}
	// Same for the IP family: an old agent would use either one.
	if fam := h.familyAtLocked(m, loc, gs.IPFamily); r.OK && fam != check.IPAny && loc != LocalLocation &&
		(r.IPFamily != fam || (fam == check.IPBoth && !r.Both)) {
		r.OK = false
		r.Message = "this agent cannot limit checks to IPv4 or IPv6: update it"
	}
	if r.OK && oldPingAgent(m, loc, r) {
		r.OK = false
		r.Message = errOldPingAgent
	}
	pct := m.DegradedPct
	if pct == 0 {
		pct = defPct
	}
	ls := st.locs[loc]
	if ls == nil {
		ls = &locState{}
		st.locs[loc] = ls
	}
	ls.lastMsg = r.Message
	st.lastAt = time.Now()
	if r.Diag != nil {
		// Agents older than these fields leave them out.
		if r.Diag.Type == "" {
			r.Diag.Type = st.m.Type
		}
		if r.Diag.Check == "" {
			r.Diag.Check = truncateUTF8(r.Message, 300)
		}
		ls.diag, ls.diagID, ls.diagAt = r.Diag, 0, time.Now()
	}
	if r.OK {
		ls.fails = 0
		ls.down = false
		ls.degraded = r.Degraded
		ls.addLatency(r.LatencyMs)
		ls.diag, ls.diagID = nil, 0
	} else {
		ls.fails++
		if ls.fails >= max(m.Retries, 1) {
			ls.down = true
		}
	}
	ls.slowLimit = slowLimit(st, loc)
	ls.slow = ls.slowLimit > 0 && ls.median() > ls.slowLimit
	// Evaluate over locations that are currently reachable. A failing
	// location is not also counted as slow.
	n, down, slow, reasons := h.locationStatesLocked(st)
	cause := joinReasons(reasons)
	status := classify(n, down, slow, pct)
	st.real = status
	if status == StatusDown && st.alerts != nil {
		st.alerts.cause = cause // reminders carry the latest cause
	}
	// Uptime is computed from the status kept with each result. Locations
	// that have not answered yet since the start count as not failing, so a
	// failing agent that happens to answer first does not count as downtime.
	pending := 0
	for _, l := range h.locationsOf(m) {
		if st.locs[l] != nil {
			continue
		}
		if id, ok := parseAgentLocation(l); ok && h.agents[id] == nil {
			continue
		}
		pending++
	}
	state := resultState(classify(n+pending, down, slow, pct))
	inMaint := st.inMaint
	display := status
	if inMaint {
		display = StatusMaintenance
	}
	prev := m.Status
	changed := display != prev
	if changed {
		m.Status = display
		m.StatusSince = r.At
	}
	since := m.StatusSince
	name := m.Name
	alert := h.alertLocked(st, time.Now(), true)
	h.queueRaiseLocked(st, alert, cause, r.At)
	degraded := ""
	if changed && !m.Paused && st.blockedBy == 0 {
		degraded = degradedChange(prev, display)
	}
	row := &store.ResultRow{
		MonitorID: r.MonitorID, Location: loc, TS: r.At, OK: r.OK, LatencyMs: r.LatencyMs,
		StatusCode: r.StatusCode, Message: r.Message, CertExpiry: r.CertExpiry, Maint: inMaint,
		MonState: state, Timing: phasesOf(r.Timing),
	}
	if st.stats != nil {
		st.stats.add(row)
	}
	h.mu.Unlock()

	if w := h.writer.Load(); w != nil {
		w.add(row)
	} else if err := h.store.InsertResult(row); err != nil {
		h.log.Error("insert result", "err", err)
	}
	if changed {
		_ = h.store.SetMonitorStatus(m.ID, display, since)
		h.log.Info("status change", "monitor", name, "from", prev, "to", display)
	}
	if r.Diag != nil && !r.OK {
		h.storeDiag(m, loc, r)
	}
	if r.Server != nil && m.Type == check.TypeServer {
		if err := h.store.InsertServerSample(m.ID, loc, r.At, r.Server); err != nil {
			h.log.Error("insert server metrics", "err", err)
		}
	}
	h.flushRaises(st)
	if degraded != "" {
		ev := Event{Kind: KindDegraded, MonitorID: m.ID, Monitor: name, Target: eventTarget(m), Status: degraded, At: r.At}
		if degraded == StatusDegraded {
			ev.Cause = cause
		}
		h.sendEvent(ev, m)
	}
}

// degradedChange gives the degraded event of a status change: "degraded"
// when the monitor turns degraded from up or down, "up" when it goes from
// degraded back to up, "" otherwise. Maintenance and the first checks
// (pending) send nothing.
func degradedChange(prev, cur string) string {
	switch {
	case cur == StatusDegraded && (prev == StatusUp || prev == StatusDown):
		return StatusDegraded
	case prev == StatusDegraded && cur == StatusUp:
		return StatusUp
	}
	return ""
}

// phasesOf converts the phases a check measured (nil from old agents and
// non-HTTP checks).
func phasesOf(t *check.Timing) *store.Phases {
	if t == nil {
		return nil
	}
	return &store.Phases{DNSMs: t.DNSMs, ConnectMs: t.ConnectMs, TLSMs: t.TLSMs, TTFBMs: t.TTFBMs}
}

// resultState maps a monitor status to the value stored with each result, which
// uptime is computed from.
func resultState(status string) int {
	switch status {
	case StatusDown:
		return store.MonDown
	case StatusDegraded:
		return store.MonDegraded
	}
	return store.MonUp
}

// Share of failing locations that marks a monitor degraded.
const (
	defaultDegradedPct = 35
	maxDegradedPct     = 50 // above half of the locations the monitor is down
)

// classify gives a monitor's status from how many of its n reachable
// locations are failing (down) or answering too slowly (slow): down when
// more than half fail, degraded when at least pct percent fail or are
// slow, up otherwise. Slow locations never make the monitor down.
func classify(n, down, slow, pct int) string {
	bad := down + slow
	switch {
	case bad == 0:
		return StatusUp
	case down*2 > n:
		return StatusDown
	case bad*100 >= pct*n:
		return StatusDegraded
	}
	return StatusUp
}

// Reason is one problem the monitor has right now and the locations that
// report it: locations with the same message are listed together, so ten
// agents reading the same status page give one line, not ten.
type Reason struct {
	// Kind is "down" (the check fails there), "degraded" (it passes but
	// reports a partial problem) or "slow" (above the slow threshold).
	Kind      string   `json:"kind"`
	Message   string   `json:"message"`
	Locations []string `json:"locations"`
}

// locationStatesLocked counts the reachable locations of a monitor, those
// failing (down) and those degraded or slow, and groups what they report.
// A failing location is not also counted as slow. h.mu must be held.
func (h *Hub) locationStatesLocked(st *monState) (n, down, slow int, reasons []Reason) {
	type item struct{ kind, loc, msg string }
	var items []item
	for l, s := range st.locs {
		if l != LocalLocation {
			if id, ok := parseAgentLocation(l); ok && h.agents[id] == nil {
				continue
			}
		}
		n++
		switch {
		case s.down:
			down++
			items = append(items, item{"down", h.locationNameLocked(l), s.lastMsg})
		case s.degraded:
			slow++
			items = append(items, item{"degraded", h.locationNameLocked(l), s.lastMsg})
		case s.slow && st.m.SlowMs != 0:
			slow++
			items = append(items, item{"slow", h.locationNameLocked(l), slowCause(s.median(), s.slowLimit)})
		}
	}
	slices.SortFunc(items, func(a, b item) int {
		return cmp.Or(strings.Compare(a.loc, b.loc), strings.Compare(a.msg, b.msg))
	})
	return n, down, slow, groupReasons(items, func(i item) (string, string, string) { return i.kind, i.loc, i.msg })
}

// groupReasons merges the locations that report the same problem, in the
// order of their first location. Failures come before degraded and slow.
func groupReasons[T any](items []T, get func(T) (kind, loc, msg string)) []Reason {
	var out []Reason
	at := map[[2]string]int{}
	for _, it := range items {
		kind, loc, msg := get(it)
		k := [2]string{kind, msg}
		if i, ok := at[k]; ok {
			out[i].Locations = append(out[i].Locations, loc)
			continue
		}
		at[k] = len(out)
		out = append(out, Reason{Kind: kind, Message: msg, Locations: []string{loc}})
	}
	slices.SortStableFunc(out, func(a, b Reason) int {
		return cmp.Compare(kindRank(a.Kind), kindRank(b.Kind))
	})
	return out
}

func kindRank(kind string) int {
	switch kind {
	case "down":
		return 0
	case "degraded":
		return 1
	}
	return 2
}

// joinReasons writes reasons as the one-line cause of incidents and
// notifications: "loc1, loc2: message; loc3: other message".
func joinReasons(reasons []Reason) string {
	parts := make([]string, len(reasons))
	for i, r := range reasons {
		parts[i] = strings.Join(r.Locations, ", ") + ": " + r.Message
	}
	return strings.Join(parts, "; ")
}

// slowCause describes a slow location for the degraded notifications.
func slowCause(median, limit float64) string {
	return fmt.Sprintf("slow, %.0f ms (threshold %.0f ms)", median, limit)
}

// slowLimit gives the slow threshold (ms) of a location, 0 = none.
func slowLimit(st *monState, loc string) float64 {
	switch {
	case st.m.SlowMs > 0:
		return float64(st.m.SlowMs)
	case st.m.SlowMs == store.SlowAuto:
		return st.autoSlow[loc]
	}
	return 0
}

// Automatic slow threshold: a location is slow when its response time is
// both slowAutoFactor times its usual one and slowAutoMinMs above it. The
// usual time is the median of its hourly averages over the last
// slowAutoDays, once there are at least slowAutoHours of them.
const (
	slowAutoFactor = 3
	slowAutoMinMs  = 100
	slowAutoDays   = 7
	slowAutoHours  = 24
)

// autoSlowLimit gives the automatic threshold from hourly averages, 0 when
// there are too few.
func autoSlowLimit(hourly []float64) float64 {
	if len(hourly) < slowAutoHours {
		return 0
	}
	v := slices.Clone(hourly)
	slices.Sort(v)
	base := v[len(v)/2]
	return max(base*slowAutoFactor, base+slowAutoMinMs)
}

// updateSlowLimits recomputes the automatic slow thresholds from the hourly
// rollups. It runs with the maintenance loop, after the rollups.
func (h *Hub) updateSlowLimits(now time.Time) {
	h.mu.Lock()
	var ids []int64
	for id, st := range h.monitors {
		if st.m.SlowMs == store.SlowAuto {
			ids = append(ids, id)
		}
	}
	h.mu.Unlock()
	if len(ids) == 0 {
		return
	}
	lat, err := h.store.HourlyLatencies(ids, now.Add(-slowAutoDays*24*time.Hour).UnixMilli())
	if err != nil {
		h.log.Error("slow thresholds", "err", err)
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, id := range ids {
		st := h.monitors[id]
		if st == nil {
			continue
		}
		lim := map[string]float64{}
		for loc, v := range lat[id] {
			if l := autoSlowLimit(v); l > 0 {
				lim[loc] = l
			}
		}
		st.autoSlow = lim
	}
}

// DegradedLocations lists the locations of a monitor whose last check
// passed but reported a partial problem.
func (h *Hub) DegradedLocations(id int64) map[string]bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := map[string]bool{}
	if st := h.monitors[id]; st != nil {
		for l, ls := range st.locs {
			if ls.degraded && !ls.down {
				out[l] = true
			}
		}
	}
	return out
}

// SlowLimits gives the slow threshold (ms) in use at each location of a
// monitor, leaving out locations without one.
func (h *Hub) SlowLimits(id int64) map[string]float64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := map[string]float64{}
	st := h.monitors[id]
	if st == nil {
		return out
	}
	for _, l := range h.locationsOf(st.m) {
		if v := slowLimit(st, l); v > 0 {
			out[l] = v
		}
	}
	return out
}

// alertLocked decides whether an incident must be opened ("down") or
// resolved ("up") given the monitor's real status. Nothing is raised during
// maintenance; pending alerts fire once the window ends. Down alerts of a
// monitor blocked by its dependencies wait. fresh is true when st just got
// a result. Call with h.mu held.
func (h *Hub) alertLocked(st *monState, now time.Time, fresh bool) string {
	if st.m.Paused {
		return ""
	}
	wait := h.depsLocked(st, now, fresh)
	if st.inMaint {
		return ""
	}
	switch {
	case st.real == StatusDown && !st.incident:
		if wait {
			return "" // blocked by a monitor it depends on, see dependencies.go
		}
		st.incident = true
		return StatusDown
	case st.real != "" && st.real != StatusDown && st.incident:
		st.incident = false
		return StatusUp
	}
	return ""
}

// queueRaiseLocked queues the incident change alertLocked just decided
// (nothing for an empty alert). Call with h.mu held, then flushRaises once
// h.mu is released.
//
// Results of one monitor arrive from several agents at the same time, each
// on its own goroutine, and raise runs after h.mu is released. Without the
// queue the resolve of a short outage can reach the database before the
// insert that opens it, and the incident then stays open for good.
func (h *Hub) queueRaiseLocked(st *monState, alert, cause string, at int64) {
	if alert == "" {
		return
	}
	st.raises = append(st.raises, pendingRaise{m: st.m, alert: alert, cause: cause, at: at})
}

// flushRaises runs the queued incident changes of a monitor one at a time,
// in the order they were decided. Call without h.mu held.
func (h *Hub) flushRaises(st *monState) {
	st.raiseMu.Lock()
	defer st.raiseMu.Unlock()
	for {
		h.mu.Lock()
		if len(st.raises) == 0 {
			h.mu.Unlock()
			return
		}
		p := st.raises[0]
		st.raises = st.raises[1:]
		h.mu.Unlock()
		h.raise(p.m, p.alert, p.cause, p.at)
	}
}

// raise opens or resolves the incident and sends notifications. Channels
// with a delay or repeat interval are then served by escalationLoop.
func (h *Hub) raise(m *store.Monitor, alert, cause string, at int64) {
	switch alert {
	case StatusDown:
		id, err := h.store.OpenIncident(m.ID, at, cause)
		if err != nil {
			h.log.Error("open incident", "err", err)
		}
		var diags []EventDiag
		var ids []int64
		h.mu.Lock()
		if st := h.monitors[m.ID]; st != nil {
			diags, ids = h.incidentDiagsLocked(st)
		}
		h.mu.Unlock()
		if err := h.store.LinkDiagnostics(id, ids); err != nil {
			h.log.Error("link diagnostics", "err", err)
		}
		h.openAlerts(m, id, at, cause, diags)
	case StatusUp:
		_ = h.store.ResolveIncident(m.ID, at)
		h.closeAlerts(m, at)
	}
	h.LiveActivitiesChanged()
}

func (h *Hub) locationNameLocked(loc string) string {
	if loc == LocalLocation {
		return h.localName()
	}
	if loc == PushLocation {
		return pushLocationName
	}
	if id, ok := parseAgentLocation(loc); ok {
		if ac := h.agents[id]; ac != nil {
			return ac.label()
		}
	}
	return loc
}

// AgentOnline reports whether an agent is connected.
func (h *Hub) AgentOnline(id int64) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.agents[id] != nil
}

// maintenance summarizes raw results into hourly rollups and deletes data
// past its retention: raw results after RawRetentionDays, hourly rollups
// after RetentionDays.
func (h *Hub) maintenance(ctx context.Context) {
	t := time.NewTicker(10 * time.Minute)
	defer t.Stop()
	for {
		h.compactResults(ctx, time.Now())
		h.cleanOAuth(time.Now())
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (h *Hub) compactResults(ctx context.Context, now time.Time) {
	g := h.generalSettings()
	t0 := time.Now()
	if n, err := h.store.RollupResults(now, ctx.Done()); err != nil {
		h.log.Error("roll up results", "err", err)
	} else if n > 1 {
		h.log.Info("rolled up results", "hours", n, "took", time.Since(t0).Round(time.Millisecond))
	}
	h.updateSlowLimits(now)
	day := 24 * time.Hour
	if n, err := h.store.PruneResults(now.Add(-time.Duration(g.RawRetentionDays) * day).UnixMilli()); err != nil {
		h.log.Error("prune results", "err", err)
	} else if n > 0 {
		h.log.Info("pruned raw results", "rows", n)
	}
	if n, err := h.store.PruneRollups(now.Add(-time.Duration(g.RetentionDays) * day).UnixMilli()); err != nil {
		h.log.Error("prune rollups", "err", err)
	} else if n > 0 {
		h.log.Info("pruned hourly rollups", "rows", n)
	}
	// Server metrics feed charts up to a week long.
	if n, err := h.store.PruneServerSamples(now.Add(-time.Duration(max(g.RawRetentionDays, 7)) * day).UnixMilli()); err != nil {
		h.log.Error("prune server metrics", "err", err)
	} else if n > 0 {
		h.log.Info("pruned server metrics", "rows", n)
	}
	if n, err := h.store.PruneAudit(now.Add(-time.Duration(g.AuditRetentionDays) * day).UnixMilli()); err != nil {
		h.log.Error("prune audit log", "err", err)
	} else if n > 0 {
		h.log.Info("pruned audit log", "rows", n)
	}
	// Diagnostics of failures that never became an incident go after a day.
	if n, err := h.store.PruneDiagnostics(now.Add(-day).UnixMilli(), now.Add(-time.Duration(g.DiagRetentionDays)*day).UnixMilli()); err != nil {
		h.log.Error("prune diagnostics", "err", err)
	} else if n > 0 {
		h.log.Info("pruned diagnostics", "rows", n)
	}
}
