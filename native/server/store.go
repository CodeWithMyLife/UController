package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// Connection is the normalized form of one mihomo tracked connection.
type Connection struct {
	ID           string    `json:"id"`
	Host         string    `json:"host"`
	Network      string    `json:"network"`
	Type         string    `json:"type"`
	SourceIP     string    `json:"sourceIP"`
	SourcePort   uint32    `json:"sourcePort"`
	DestIP       string    `json:"destIP"`
	DestPort     uint32    `json:"destPort"`
	Process      string    `json:"process"`
	ProcessPath  string    `json:"processPath"`
	Rule         string    `json:"rule"`
	RulePayload  string    `json:"rulePayload"`
	Chains       []string  `json:"chains"`
	Upload       uint64    `json:"upload"`
	Download     uint64    `json:"download"`
	UploadSpeed  uint64    `json:"uploadSpeed"`
	DownSpeed    uint64    `json:"downloadSpeed"`
	Start        time.Time `json:"start"`
	ClosedAt     time.Time `json:"closedAt,omitempty"`
	Blocked      bool      `json:"blocked"`
	// FromLog marks a pseudo-connection synthesized from a core log line
	// (a "using …" record) rather than the connections table.
	FromLog bool `json:"fromLog,omitempty"`

	// lastSeen is the previous poll frame time used for speed deltas.
	lastSeen time.Time
}

// LogEntry is one core log line.
type LogEntry struct {
	Time    time.Time `json:"time"`
	Level   string    `json:"level"`
	Payload string    `json:"payload"`
}

// HostStat aggregates every visit of one host across all closed connections.
type HostStat struct {
	Host      string    `json:"host"`
	Count     int       `json:"count"`
	Upload    uint64    `json:"upload"`
	Download  uint64    `json:"download"`
	First     time.Time `json:"first"`
	Last      time.Time `json:"last"`
	Blocked   int       `json:"blocked"`
	Processes []string  `json:"processes"`
}

// Group is one process/source bucket; SubGroups split it by process path,
// mirroring the app's 来源归类 + 路径子分类 view.
type Group struct {
	Key          string     `json:"key"`
	Label        string     `json:"label"`
	Count        int        `json:"count"`
	Upload       uint64     `json:"upload"`
	Download     uint64     `json:"download"`
	UploadSpeed  uint64     `json:"uploadSpeed"`
	DownSpeed    uint64     `json:"downloadSpeed"`
	SubGroups    []SubGroup `json:"subs"`
}

// SubGroup aggregates group members sharing one process path. Sub-groups
// with Log=true are synthesized from parsed core log lines (the "using …"
// records) instead of real connections; the UI colors them differently.
type SubGroup struct {
	Path        string `json:"path"`
	Count       int    `json:"count"`
	Upload      uint64 `json:"upload"`
	Download    uint64 `json:"download"`
	UploadSpeed uint64 `json:"uploadSpeed"`
	DownSpeed   uint64 `json:"downloadSpeed"`
	Log         bool   `json:"log,omitempty"`
}

// LogRef is one parsed core log line that mentions a destination: the
// process (if the core knows it), the target host/IP and the outbound the
// core ended up using ("using DIRECT" etc.).
type LogRef struct {
	Time     time.Time `json:"time"`
	Process  string    `json:"process"`
	SourceIP string    `json:"sourceIP"`
	Dest     string    `json:"dest"`
	Outbound string    `json:"outbound"`
	Raw      string    `json:"raw"`
}

// logSubPath marks the synthetic log sub-group inside a process group. It
// can never collide with a real filesystem path.
const logSubPath = "\x00log"

// Config is the mutable runtime configuration exposed in the settings tab.
type Config struct {
	ClosedCapacity int `json:"closedCapacity"`
	LogCapacity    int `json:"logCapacity"`
}

const (
	maxClosedCapacity = 500000
	maxLogCapacity    = 1000000
	innerKey          = "inner"
	innerLabel        = "内部连接"
)

// Store holds all runtime state behind one mutex.
type Store struct {
	opt StoreOptions

	mu sync.Mutex

	active     map[string]*Connection
	closed     []*Connection // newest first
	closedByID map[string]*Connection

	logs      []LogEntry // newest first
	infoCount int

	hostStats map[string]*HostStat

	cfg Config

	// persistence
	journal   *os.File
	journalMu sync.Mutex
	dirty     bool

	// backend health
	lastErr     string
	lastErrAt   time.Time
	pollOK      bool
	logStreamOK bool

	// logRefs holds parsed "using …" log records, newest first.
	logRefs []LogRef
}

// StoreOptions parameterizes a Store.
type StoreOptions struct {
	Backend  string
	Secret   string
	DataDir  string
	Interval time.Duration
}

// NewStore creates an empty store with default capacities.
func NewStore(opt StoreOptions) *Store {
	return &Store{
		opt:        opt,
		active:     map[string]*Connection{},
		closedByID: map[string]*Connection{},
		hostStats:  map[string]*HostStat{},
		cfg:        Config{ClosedCapacity: 500, LogCapacity: 500},
	}
}

func (s *Store) snapshotPath() string { return filepath.Join(s.opt.DataDir, "snapshot.json") }
func (s *Store) journalPath() string  { return filepath.Join(s.opt.DataDir, "journal.log") }
func (s *Store) configPath() string   { return filepath.Join(s.opt.DataDir, "config.json") }

// ---------------- backend polling ----------------

type rawConnections struct {
	DownloadTotal uint64 `json:"downloadTotal"`
	UploadTotal   uint64 `json:"uploadTotal"`
	Memory        uint64 `json:"memory"`
	Connections   []struct {
		ID       string `json:"id"`
		Metadata struct {
			Network        string   `json:"network"`
			Type           string   `json:"type"`
			SourceIP       string   `json:"sourceIP"`
			SourcePort     json.Number `json:"sourcePort"`
			DestinationIP  string   `json:"destinationIP"`
			DestinationPort json.Number `json:"destinationPort"`
			Host           string   `json:"host"`
			Process        string   `json:"process"`
			ProcessPath    string   `json:"processPath"`
			SniffHost      string   `json:"sniffHost"`
			Rule           string   `json:"rule"`
			RulePayload    string   `json:"rulePayload"`
			Chains         []string `json:"chains"`
		} `json:"metadata"`
		Upload   uint64    `json:"upload"`
		Download uint64    `json:"download"`
		Start    time.Time `json:"start"`
	} `json:"connections"`
}

func (s *Store) backendURL(path string) string {
	return strings.TrimRight(s.opt.Backend, "/") + path
}

func (s *Store) newRequest(ctx context.Context, method, path string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, s.backendURL(path), nil)
	if err != nil {
		return nil, err
	}
	if s.opt.Secret != "" {
		req.Header.Set("Authorization", "Bearer "+s.opt.Secret)
	}
	return req, nil
}

func (s *Store) fetchConnections(ctx context.Context) (*rawConnections, error) {
	req, err := s.newRequest(ctx, http.MethodGet, "/connections")
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("backend status %s", resp.Status)
	}
	var raw rawConnections
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return nil, err
	}
	return &raw, nil
}

// PollLoop refreshes the connection table once per interval.
func (s *Store) PollLoop(ctx context.Context) {
	t := time.NewTicker(s.opt.Interval)
	defer t.Stop()
	for {
		s.pollOnce(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (s *Store) pollOnce(ctx context.Context) {
	raw, err := s.fetchConnections(ctx)
	now := time.Now()
	if err != nil {
		s.mu.Lock()
		s.lastErr, s.lastErrAt, s.pollOK = err.Error(), now, false
		s.mu.Unlock()
		return
	}

	s.mu.Lock()
	s.pollOK = true

	seen := make(map[string]bool, len(raw.Connections))
	for _, rc := range raw.Connections {
		seen[rc.ID] = true
		port, _ := rc.Metadata.SourcePort.Int64()
		dport, _ := rc.Metadata.DestinationPort.Int64()
		host := rc.Metadata.Host
		if host == "" {
			host = fmt.Sprintf("%s:%d", rc.Metadata.DestinationIP, dport)
		}
		blocked := strings.Contains(strings.ToLower(rc.Metadata.Rule), "reject")
		if cur, ok := s.active[rc.ID]; ok {
			// Update volatile counters; speeds come from the delta since
			// the previous poll frame.
			dt := now.Sub(cur.lastSeen).Seconds()
			cur.UploadSpeed = uint64(float64(rc.Upload-cur.Upload) / maxF(dt, 0.001))
			cur.DownSpeed = uint64(float64(rc.Download-cur.Download) / maxF(dt, 0.001))
			cur.Upload = rc.Upload
			cur.Download = rc.Download
			cur.lastSeen = now
			continue
		}
		s.active[rc.ID] = &Connection{
			ID:          rc.ID,
			Host:        host,
			Network:     rc.Metadata.Network,
			Type:        rc.Metadata.Type,
			SourceIP:    rc.Metadata.SourceIP,
			SourcePort:  uint32(port),
			DestIP:      rc.Metadata.DestinationIP,
			DestPort:    uint32(dport),
			Process:     rc.Metadata.Process,
			ProcessPath: rc.Metadata.ProcessPath,
			Rule:        rc.Metadata.Rule,
			RulePayload: rc.Metadata.RulePayload,
			Chains:      rc.Metadata.Chains,
			Upload:      rc.Upload,
			Download:    rc.Download,
			Start:       rc.Start,
			Blocked:     blocked,
			lastSeen:    now,
		}
	}

	// Anything not seen this frame has closed.
	for id, conn := range s.active {
		if seen[id] {
			continue
		}
		delete(s.active, id)
		conn.ClosedAt = now
		conn.UploadSpeed, conn.DownSpeed = 0, 0
		s.pushClosedLocked(conn)
	}
	s.mu.Unlock()
}

func (s *Store) pushClosedLocked(c *Connection) {
	s.closed = append([]*Connection{c}, s.closed...)
	s.closedByID[c.ID] = c
	// Host aggregation (unbounded until the user deletes it manually).
	hs := s.hostStats[c.Host]
	if hs == nil {
		hs = &HostStat{Host: c.Host, First: c.Start}
		s.hostStats[c.Host] = hs
	}
	hs.Count++
	hs.Upload += c.Upload
	hs.Download += c.Download
	hs.Last = c.ClosedAt
	if c.Blocked {
		hs.Blocked++
	}
	if c.Process != "" && !containsStr(hs.Processes, c.Process) {
		hs.Processes = append(hs.Processes, c.Process)
	}
	s.appendJournalLocked(journalRecord{Kind: "closed", Conn: c})
	if len(s.closed) > s.cfg.ClosedCapacity {
		for _, old := range s.closed[s.cfg.ClosedCapacity:] {
			delete(s.closedByID, old.ID)
		}
		s.closed = s.closed[:s.cfg.ClosedCapacity]
	}
}

// ---------------- log stream ----------------

type rawLogLine struct {
	Type    string `json:"type"`
	Payload string `json:"payload"`
}

// LogLoop tails the core log websocket, reconnecting with backoff.
func (s *Store) LogLoop(ctx context.Context) {
	backoff := time.Second
	for {
		if ctx.Err() != nil {
			return
		}
		err := s.streamLogs(ctx)
		s.mu.Lock()
		s.logStreamOK = false
		s.mu.Unlock()
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			s.mu.Lock()
			s.lastErr, s.lastErrAt = "日志流: "+err.Error(), time.Now()
			s.mu.Unlock()
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		if backoff < 30*time.Second {
			backoff *= 2
		}
	}
}

func (s *Store) streamLogs(ctx context.Context) error {
	ws, err := dialWS(ctx, s.backendURL("/logs?level=debug"), s.opt.Secret)
	if err != nil {
		return err
	}
	defer ws.Close()
	s.mu.Lock()
	s.logStreamOK = true
	s.mu.Unlock()
	for {
		payload, err := ws.ReadMessage(ctx)
		if err != nil {
			return err
		}
		var line rawLogLine
		if json.Unmarshal(payload, &line) != nil {
			continue
		}
		s.pushLog(LogEntry{
			Time:    time.Now(),
			Level:   strings.ToLower(line.Type),
			Payload: line.Payload,
		})
	}
}

func (s *Store) pushLog(e LogEntry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.logs = append([]LogEntry{e}, s.logs...)
	if e.Level != "debug" && e.Level != "silent" {
		s.infoCount++
	}
	s.appendJournalLocked(journalRecord{Kind: "log", Log: &e})
	totalCap := s.cfg.LogCapacity * 2
	for len(s.logs) > totalCap || s.infoCount > s.cfg.LogCapacity {
		tail := s.logs[len(s.logs)-1]
		if tail.Level != "debug" && tail.Level != "silent" {
			s.infoCount--
		}
		s.logs = s.logs[:len(s.logs)-1]
	}
	// Feed the process-group integration: keep parsed "using …" records so
	// each process group can show what the core logged for it.
	if ref, ok := parseLogRef(e); ok {
		s.logRefs = append([]LogRef{ref}, s.logRefs...)
		if len(s.logRefs) > s.cfg.LogCapacity {
			s.logRefs = s.logRefs[:s.cfg.LogCapacity]
		}
	}
}

// logRef patterns, mihomo style:
//
//	[TCP] 198.18.0.1:51414(chrome.exe) --> www.google.com:443 match DomainSuffix(google.com) using DIRECT
//	[UDP] 198.18.0.1:53 --> dns.google:853 match ... using REJECT
var (
	logProcRe  = regexp.MustCompile(`\(([^()]+)\)\s*-->`)
	logDestRe  = regexp.MustCompile(`-->\s*(\S+)`)
	logUsingRe = regexp.MustCompile(`using\s+(.+?)\s*$`)
	logSrcRe   = regexp.MustCompile(`\]\s*([0-9a-fA-F:.\[]+?)(?:\(|-->)`)
)

// parseLogRef extracts the process / destination / outbound triple from a
// core log line. Lines without a "using …" verdict are skipped.
func parseLogRef(e LogEntry) (LogRef, bool) {
	m := logUsingRe.FindStringSubmatch(e.Payload)
	if m == nil {
		return LogRef{}, false
	}
	ref := LogRef{Time: e.Time, Outbound: m[1], Raw: e.Payload}
	if dm := logDestRe.FindStringSubmatch(e.Payload); dm != nil {
		ref.Dest = dm[1]
	}
	if pm := logProcRe.FindStringSubmatch(e.Payload); pm != nil {
		ref.Process = pm[1]
	}
	if sm := logSrcRe.FindStringSubmatch(e.Payload); sm != nil {
		src := sm[1]
		if i := strings.LastIndex(src, ":"); i > 0 {
			src = src[:i]
		}
		ref.SourceIP = strings.Trim(src, "[]")
	}
	return ref, ref.Dest != ""
}

// logRefGroupKey buckets a log record exactly like a connection: process
// name first, source IP as fallback.
func logRefGroupKey(r LogRef) string {
	if r.Process != "" {
		return r.Process
	}
	return r.SourceIP
}

// ---------------- queries ----------------

func groupKeyOf(c *Connection) string {
	if strings.EqualFold(c.Type, "inner") {
		return innerKey
	}
	if c.Process != "" {
		return c.Process
	}
	return c.SourceIP
}

func groupLabelOf(c *Connection) string {
	if strings.EqualFold(c.Type, "inner") {
		return innerLabel
	}
	if c.Process != "" {
		return c.Process
	}
	return c.SourceIP
}

// matchesQuery mirrors the app's filter semantics: substring match over the
// main display fields, case-insensitive. A leading "!" inverts the match
// (反向筛选), same convention as the Flutter app's filter.
func matchesQuery(c *Connection, q string) bool {
	invert := false
	if strings.HasPrefix(q, "!") {
		invert = true
		q = strings.TrimSpace(strings.TrimPrefix(q, "!"))
	}
	if q == "" {
		return true
	}
	q = strings.ToLower(q)
	hit := matchFields(c, q)
	return invert != hit
}

func matchFields(c *Connection, q string) bool {
	has := func(v string) bool { return strings.Contains(strings.ToLower(v), q) }
	if has(c.Host) || has(c.Network) || has(c.Type) || has(c.SourceIP) ||
		has(c.DestIP) || has(c.Process) || has(c.ProcessPath) ||
		has(c.Rule) || has(c.RulePayload) {
		return true
	}
	for _, ch := range c.Chains {
		if has(ch) {
			return true
		}
	}
	return false
}

// Groups aggregates one tab (active|closed) by process/source, each group
// carrying path sub-groups.
func (s *Store) Groups(tab, query string) []Group {
	s.mu.Lock()
	conns := make([]*Connection, 0, 1024)
	if tab == "closed" {
		conns = append(conns, s.closed...)
	} else {
		for _, c := range s.active {
			conns = append(conns, c)
		}
	}
	refs := make([]LogRef, len(s.logRefs))
	copy(refs, s.logRefs)
	s.mu.Unlock()

	type agg struct {
		g    *Group
		subs map[string]*SubGroup
	}
	buckets := map[string]*agg{}
	for _, c := range conns {
		if !matchesQuery(c, query) {
			continue
		}
		key := groupKeyOf(c)
		a := buckets[key]
		if a == nil {
			a = &agg{g: &Group{Key: key, Label: groupLabelOf(c)}, subs: map[string]*SubGroup{}}
			buckets[key] = a
		}
		a.g.Count++
		a.g.Upload += c.Upload
		a.g.Download += c.Download
		a.g.UploadSpeed += c.UploadSpeed
		a.g.DownSpeed += c.DownSpeed
		sub := a.subs[c.ProcessPath]
		if sub == nil {
			sub = &SubGroup{Path: c.ProcessPath}
			a.subs[c.ProcessPath] = sub
		}
		sub.Count++
		sub.Upload += c.Upload
		sub.Download += c.Download
		sub.UploadSpeed += c.UploadSpeed
		sub.DownSpeed += c.DownSpeed
	}
	// Merge parsed log records: each process group gains a synthetic "日志"
	// sub-group counting the core's own log lines for that process, so log
	// mentions (域名 / IP / using X) show up inside the same tree, visually
	// distinct by color in the UI.
	logCounts := map[string]int{}
	for _, r := range refs {
		if !textHit(r.Raw, query) {
			continue
		}
		logCounts[logRefGroupKey(r)]++
	}
	out := make([]Group, 0, len(buckets))
	for _, a := range buckets {
		for _, sub := range a.subs {
			a.g.SubGroups = append(a.g.SubGroups, *sub)
		}
		sort.Slice(a.g.SubGroups, func(i, j int) bool {
			if a.g.SubGroups[i].Count != a.g.SubGroups[j].Count {
				return a.g.SubGroups[i].Count > a.g.SubGroups[j].Count
			}
			return a.g.SubGroups[i].Path < a.g.SubGroups[j].Path
		})
		if n := logCounts[a.g.Key]; n > 0 {
			a.g.SubGroups = append(a.g.SubGroups, SubGroup{
				Path:  logSubPath,
				Count: n,
				Log:   true,
			})
		}
		out = append(out, *a.g)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Label < out[j].Label
	})
	return out
}

// GroupMembers returns connections of one group (optionally one path
// sub-group), newest / most recent first, capped by limit.
func (s *Store) GroupMembers(tab, key, path string, hasPath bool, query string, limit int) []Connection {
	s.mu.Lock()
	conns := make([]*Connection, 0, 1024)
	if tab == "closed" {
		conns = append(conns, s.closed...)
	} else {
		for _, c := range s.active {
			conns = append(conns, c)
		}
	}
	var refs []LogRef
	if hasPath && path == logSubPath {
		refs = make([]LogRef, len(s.logRefs))
		copy(refs, s.logRefs)
	}
	s.mu.Unlock()

	// The synthetic log sub-group: serve parsed log records as
	// pseudo-connections so the existing member UI can render them with a
	// different color (FromLog flag).
	if hasPath && path == logSubPath {
		out := make([]Connection, 0, 256)
		for i, r := range refs {
			if logRefGroupKey(r) != key {
				continue
			}
			if !textHit(r.Raw, query) {
				continue
			}
			out = append(out, Connection{
				ID:         fmt.Sprintf("log-%d-%d", r.Time.UnixNano(), i),
				Host:       r.Dest,
				Process:    r.Process,
				SourceIP:   r.SourceIP,
				Chains:     []string{r.Outbound},
				Rule:       "LOG",
				RulePayload: r.Raw,
				Start:      r.Time,
				FromLog:    true,
			})
			if limit > 0 && len(out) >= limit {
				break
			}
		}
		return out
	}

	out := make([]Connection, 0, 256)
	for _, c := range conns {
		if groupKeyOf(c) != key {
			continue
		}
		if hasPath && c.ProcessPath != path {
			continue
		}
		if !matchesQuery(c, query) {
			continue
		}
		out = append(out, *c)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	if tab != "closed" {
		sort.Slice(out, func(i, j int) bool { return out[i].Start.After(out[j].Start) })
	}
	return out
}

// Logs returns buffered log entries, newest first, filtered by level/query.
func (s *Store) Logs(level, query string, offset, limit int) ([]LogEntry, int) {
	s.mu.Lock()
	src := make([]LogEntry, len(s.logs))
	copy(src, s.logs)
	s.mu.Unlock()

	out := make([]LogEntry, 0, limit)
	total := 0
	for _, e := range src {
		if level != "" && level != "all" && e.Level != level {
			continue
		}
		if !textHit(e.Payload, query) {
			continue
		}
		if total >= offset && len(out) < limit {
			out = append(out, e)
		}
		total++
	}
	return out, total
}

// HostStats returns aggregated per-host stats sorted by count desc.
func (s *Store) HostStats(query string) []HostStat {
	s.mu.Lock()
	out := make([]HostStat, 0, len(s.hostStats))
	for _, hs := range s.hostStats {
		if !textHit(hs.Host, query) {
			continue
		}
		out = append(out, *hs)
	}
	s.mu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Host < out[j].Host
	})
	return out
}

// Status is the small header summary polled by the UI.
type Status struct {
	ActiveCount int       `json:"activeCount"`
	ClosedCount int       `json:"closedCount"`
	LogCount    int       `json:"logCount"`
	HostCount   int       `json:"hostCount"`
	BackendOK   bool      `json:"backendOK"`
	LogStreamOK bool      `json:"logStreamOK"`
	LastError   string    `json:"lastError"`
	LastErrorAt time.Time `json:"lastErrorAt"`
	Config      Config    `json:"config"`
}

// Snapshot returns the current status summary.
func (s *Store) Status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	return Status{
		ActiveCount: len(s.active),
		ClosedCount: len(s.closed),
		LogCount:    len(s.logs),
		HostCount:   len(s.hostStats),
		BackendOK:   s.pollOK,
		LogStreamOK: s.logStreamOK,
		LastError:   s.lastErr,
		LastErrorAt: s.lastErrAt,
		Config:      s.cfg,
	}
}

// SetConfig updates capacities, clamping to the same ceilings as the app.
func (s *Store) SetConfig(cfg Config) {
	s.mu.Lock()
	if cfg.ClosedCapacity >= 50 && cfg.ClosedCapacity <= maxClosedCapacity {
		s.cfg.ClosedCapacity = cfg.ClosedCapacity
		if len(s.closed) > s.cfg.ClosedCapacity {
			for _, old := range s.closed[s.cfg.ClosedCapacity:] {
				delete(s.closedByID, old.ID)
			}
			s.closed = s.closed[:s.cfg.ClosedCapacity]
		}
	}
	if cfg.LogCapacity >= 50 && cfg.LogCapacity <= maxLogCapacity {
		s.cfg.LogCapacity = cfg.LogCapacity
	}
	s.mu.Unlock()
	s.saveConfig()
}

// DeleteClosed removes one closed entry by id.
func (s *Store) DeleteClosed(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.closedByID[id]
	if !ok {
		return false
	}
	delete(s.closedByID, id)
	for i, e := range s.closed {
		if e == c {
			s.closed = append(s.closed[:i], s.closed[i+1:]...)
			break
		}
	}
	s.dirty = true
	return true
}

// DeleteClosedGroup removes every closed entry of one process group.
func (s *Store) DeleteClosedGroup(key string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	kept := s.closed[:0]
	removed := 0
	for _, c := range s.closed {
		if groupKeyOf(c) == key {
			delete(s.closedByID, c.ID)
			removed++
			continue
		}
		kept = append(kept, c)
	}
	s.closed = kept
	if removed > 0 {
		s.dirty = true
	}
	return removed
}

// DeleteHost removes one host's aggregate stats (历史访问记录).
func (s *Store) DeleteHost(host string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.hostStats[host]; !ok {
		return false
	}
	delete(s.hostStats, host)
	s.dirty = true
	return true
}

// ClearClosed wipes the whole closed buffer.
func (s *Store) ClearClosed() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = nil
	s.closedByID = map[string]*Connection{}
	s.dirty = true
}

// CloseActive asks the core to drop one (or every) active connection.
func (s *Store) CloseActive(ctx context.Context, id string) error {
	path := "/connections"
	if id != "" {
		path = "/connections/" + id
	}
	req, err := s.newRequest(ctx, http.MethodDelete, path)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	if resp.StatusCode >= 300 {
		return fmt.Errorf("backend status %s", resp.Status)
	}
	return nil
}

// ---------------- persistence ----------------

// journalRecord is one line of the JSONL write-ahead journal.
type journalRecord struct {
	Kind string      `json:"kind"`
	Conn *Connection `json:"conn,omitempty"`
	Log  *LogEntry   `json:"log,omitempty"`
}

// appendJournalLocked writes one record immediately (每 1s 内产生的数据即时落盘，
// 强制结束进程也不丢). Caller must hold s.mu.
func (s *Store) appendJournalLocked(rec journalRecord) {
	s.journalMu.Lock()
	defer s.journalMu.Unlock()
	if s.journal == nil {
		f, err := os.OpenFile(s.journalPath(), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			return
		}
		s.journal = f
	}
	line, err := json.Marshal(rec)
	if err != nil {
		return
	}
	if _, err := s.journal.Write(append(line, '\n')); err == nil {
		// Sync on every write batch tick; the file is small between snapshots.
		_ = s.journal.Sync()
	}
}

type snapshotFile struct {
	Closed    []*Connection        `json:"closed"`
	Logs      []LogEntry           `json:"logs"`
	HostStats map[string]*HostStat `json:"hostStats"`
}

// Flush persists the config file; journals are already synchronous.
func (s *Store) Flush() {
	s.saveConfig()
	s.Snapshot()
}

// SnapshotLoop rewrites the full snapshot every minute and then truncates
// the journal, keeping restart replay bounded.
func (s *Store) SnapshotLoop(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.Snapshot()
		}
	}
}

// Snapshot writes snapshot.json atomically and truncates the journal.
func (s *Store) Snapshot() {
	s.mu.Lock()
	snap := snapshotFile{Closed: s.closed, Logs: s.logs, HostStats: s.hostStats}
	s.mu.Unlock()

	data, err := json.Marshal(snap)
	if err != nil {
		return
	}
	tmp := s.snapshotPath() + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return
	}
	if err := os.Rename(tmp, s.snapshotPath()); err != nil {
		return
	}
	s.journalMu.Lock()
	if s.journal != nil {
		_ = s.journal.Close()
		s.journal = nil
	}
	_ = os.Remove(s.journalPath())
	s.journalMu.Unlock()
}

// Load restores config + snapshot + journal replay.
func (s *Store) Load() error {
	if data, err := os.ReadFile(s.configPath()); err == nil {
		var cfg Config
		if json.Unmarshal(data, &cfg) == nil {
			s.SetConfig(cfg)
		}
	}
	if data, err := os.ReadFile(s.snapshotPath()); err == nil {
		var snap snapshotFile
		if err := json.Unmarshal(data, &snap); err == nil {
			s.mu.Lock()
			s.closed = snap.Closed
			s.logs = snap.Logs
			s.hostStats = snap.HostStats
			for _, c := range s.closed {
				s.closedByID[c.ID] = c
			}
			for _, e := range s.logs {
				if e.Level != "debug" && e.Level != "silent" {
					s.infoCount++
				}
			}
			s.mu.Unlock()
		}
	}
	// Replay the journal on top of the snapshot.
	f, err := os.Open(s.journalPath())
	if err != nil {
		return nil // no journal yet is fine
	}
	defer f.Close()
	s.mu.Lock()
	defer s.mu.Unlock()
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 1<<20), 16<<20)
	// Journal records are newest-first appends; replay into the same order
	// by prepending in reverse afterwards.
	var replayClosed []*Connection
	var replayLogs []LogEntry
	for scanner.Scan() {
		var rec journalRecord
		if json.Unmarshal(bytes.TrimSpace(scanner.Bytes()), &rec) != nil {
			continue
		}
		switch rec.Kind {
		case "closed":
			if rec.Conn != nil {
				replayClosed = append(replayClosed, rec.Conn)
			}
		case "log":
			if rec.Log != nil {
				replayLogs = append(replayLogs, *rec.Log)
			}
		}
	}
	for i := len(replayClosed) - 1; i >= 0; i-- {
		c := replayClosed[i]
		if _, dup := s.closedByID[c.ID]; dup {
			continue
		}
		s.closed = append([]*Connection{c}, s.closed...)
		s.closedByID[c.ID] = c
	}
	for i := len(replayLogs) - 1; i >= 0; i-- {
		s.logs = append([]LogEntry{replayLogs[i]}, s.logs...)
	}
	// Rebuild aggregates + counters to cover journal entries.
	s.hostStats = map[string]*HostStat{}
	s.infoCount = 0
	for _, c := range s.closed {
		hs := s.hostStats[c.Host]
		if hs == nil {
			hs = &HostStat{Host: c.Host, First: c.Start}
			s.hostStats[c.Host] = hs
		}
		hs.Count++
		hs.Upload += c.Upload
		hs.Download += c.Download
		if c.ClosedAt.After(hs.Last) {
			hs.Last = c.ClosedAt
		}
		if c.Start.Before(hs.First) {
			hs.First = c.Start
		}
		if c.Blocked {
			hs.Blocked++
		}
		if c.Process != "" && !containsStr(hs.Processes, c.Process) {
			hs.Processes = append(hs.Processes, c.Process)
		}
	}
	for _, e := range s.logs {
		if e.Level != "debug" && e.Level != "silent" {
			s.infoCount++
		}
	}
	return scanner.Err()
}

func (s *Store) saveConfig() {
	s.mu.Lock()
	data, err := json.Marshal(s.cfg)
	s.mu.Unlock()
	if err != nil {
		return
	}
	_ = os.WriteFile(s.configPath(), data, 0o644)
}

// textHit reports whether raw matches q case-insensitively, honoring the
// leading "!" inversion convention (反向筛选).
func textHit(raw, q string) bool {
	invert := false
	if strings.HasPrefix(q, "!") {
		invert = true
		q = strings.TrimSpace(strings.TrimPrefix(q, "!"))
	}
	if q == "" {
		return true
	}
	hit := strings.Contains(strings.ToLower(raw), strings.ToLower(q))
	return invert != hit
}

func containsStr(list []string, v string) bool {
	for _, e := range list {
		if e == v {
			return true
		}
	}
	return false
}

func maxF(a, b float64) float64 {
	if a > b {
		return a
	}
	return b
}
