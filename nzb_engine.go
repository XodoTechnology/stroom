package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// httpClient fetches remote .torrent/.nzb URLs through an SSRF-guarded
// dialer: loopback, link-local and unspecified destinations are refused
// (STROOM_ALLOW_LOCAL_FETCH=1 opts back in for LAN indexers).
var httpClient = &http.Client{
	Timeout:   60 * time.Second,
	Transport: &http.Transport{DialContext: safeDialContext},
}

func safeDialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	if os.Getenv("STROOM_ALLOW_LOCAL_FETCH") == "" {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		ips, err := net.DefaultResolver.LookupIP(ctx, "ip", host)
		if err != nil {
			return nil, err
		}
		for _, ip := range ips {
			if ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() {
				return nil, fmt.Errorf("refusing local fetch target %s", ip)
			}
		}
		addr = net.JoinHostPort(ips[0].String(), port)
	}
	var d net.Dialer
	d.Timeout = 20 * time.Second
	return d.DialContext(ctx, network, addr)
}

func httpNewRequest(ctx context.Context, url string) (*http.Request, error) {
	return http.NewRequestWithContext(ctx, "GET", url, nil)
}

func filenameFromDisposition(cd string) string {
	if i := strings.Index(cd, "filename="); i >= 0 {
		name := strings.Trim(cd[i+9:], "\"; ")
		name = strings.TrimSuffix(name, ".nzb")
		return name
	}
	return ""
}

// NZBFileState is the persisted+API view of one file inside an NZB job.
type NZBFileState struct {
	Name       string       `json:"name"`
	Subject    string       `json:"subject,omitempty"`
	TotalBytes int64        `json:"totalBytes"`
	DoneBytes  int64        `json:"doneBytes"`
	Segments   int          `json:"segments"`
	SegDone    int          `json:"segDone"`
	Failed     []int        `json:"failed,omitempty"` // segment numbers that failed
	Complete   bool         `json:"complete"`
	Encoding   string       `json:"encoding,omitempty"`
	SegList    []NZBSegment `json:"segs,omitempty"` // full segment list (needed after restart)
	// AsmPos/AsmBytes track the streaming assembly: decoded bytes for
	// SegList[:AsmPos] are already appended to <name>.assembling on disk,
	// AsmBytes long. Persisted so a restart can validate the stream and
	// resume appending instead of re-assembling from part files.
	AsmPos   int   `json:"asmPos,omitempty"`
	AsmBytes int64 `json:"asmBytes,omitempty"`

	asmMu    *sync.Mutex     // serializes stream appends/drains for this file
	asmW     *os.File        // open .assembling stream (lazy)
	buf      map[int][]byte  // out-of-order decoded segments pending the cursor
	bufBytes int64           // bytes held in buf
}

// asmLock lazily provides the file's stream mutex. Caller holds j.mu.
func (f *NZBFileState) asmLock() *sync.Mutex {
	if f.asmMu == nil {
		f.asmMu = &sync.Mutex{}
	}
	return f.asmMu
}

// NZBJob is the API representation of one NZB download.
type NZBJob struct {
	ID             string          `json:"id"`
	Kind           string          `json:"kind"` // "nzb"
	Name           string          `json:"name"`
	ServerID       string          `json:"serverID"`
	ServerName     string          `json:"serverName,omitempty"`
	Category       string          `json:"category,omitempty"`
	Dir            string          `json:"dir"`    // absolute output dir
	Status         string          `json:"status"` // queued|downloading|paused|done|error
	Error          string          `json:"error,omitempty"`
	TotalBytes     int64           `json:"totalBytes"`
	DoneBytes      int64           `json:"doneBytes"`
	Progress       float64         `json:"progress"`
	DownSpeed      int64           `json:"downSpeed"`
	SegmentsTotal  int             `json:"segmentsTotal"`
	SegmentsDone   int             `json:"segmentsDone"`
	SegmentsFailed int             `json:"segmentsFailed"`
	Files          []*NZBFileState `json:"files"`
	// Aborted marks a job killed early by the missing-articles cutoff —
	// finalize skips the (hopeless) par2 repair attempt.
	Aborted    bool      `json:"aborted,omitempty"`
	AddedAt    time.Time `json:"addedAt"`
	StartedAt  time.Time `json:"startedAt,omitempty"`
	FinishedAt time.Time `json:"finishedAt,omitempty"`

	// runtime-only (not persisted)
	doneSet   map[string]map[int]bool
	failedSet map[string]map[int]bool
	mu        *sync.Mutex // guards Files fields, counters, doneSet, failedSet
}

// asmBuf* bound decoded segments buffered in RAM while waiting for the
// stream cursor — out-of-order completions resolve quickly so a modest
// budget absorbs nearly all of them without touching disk.
const (
	asmBufMaxTotal = 384 << 20
	asmBufMaxFile  = 64 << 20
)

// NZBEngine manages NZB downloads over NNTP.
type NZBEngine struct {
	app       *App
	mu        sync.Mutex
	jobs      map[string]*NZBJob
	order     []string
	pools     map[string]*nntpPool
	ids       idGen
	asmBufUsed atomic.Int64 // decoded bytes buffered across all jobs
	persistMu sync.Mutex
	saveMu    sync.Mutex
	persistT  *time.Timer
	runtimes  map[string]*nzbRuntime
	repairSem chan struct{}      // serializes par2 verify/repair — it's heavy disk I/O
	nzbDir    string             // <downloadDir>/nzb
	activeN   atomic.Int64       // active job count cached by List()
	totalN    atomic.Int64       // total job count cached by List()
	snapCache map[string]*NZBJob // last-good snapshots; served when j.mu is busy
	stop      chan struct{}      // closed by Close() to end promoteLoop
}

type nzbRuntime struct {
	cancel context.CancelFunc
	done   chan struct{}
	asmWg  sync.WaitGroup // tracks in-flight file assemblies
	// speed sampling
	mu       sync.Mutex
	lastDone int64
	lastTS   time.Time
	down     int64
	up       int64
}

func NewNZBEngine(app *App) (*NZBEngine, error) {
	e := &NZBEngine{
		app:       app,
		jobs:      make(map[string]*NZBJob),
		pools:     make(map[string]*nntpPool),
		runtimes:  make(map[string]*nzbRuntime),
		repairSem: make(chan struct{}, 3),
		snapCache: map[string]*NZBJob{},
		nzbDir:    filepath.Join(app.Config.DownloadDir, "nzb"),
		stop:      make(chan struct{}),
	}
	if err := ensureDir(e.nzbDir); err != nil {
		return nil, err
	}
	go e.promoteLoop()
	return e, nil
}

func (e *NZBEngine) Close() {
	close(e.stop)
	e.mu.Lock()
	for _, rt := range e.runtimes {
		rt.cancel()
	}
	pools := e.pools
	e.pools = map[string]*nntpPool{}
	e.mu.Unlock()
	for _, p := range pools {
		p.Close()
	}
	e.Save()
}

// ---------- persistence ----------

type nzbStateFile struct {
	Jobs []persistedNZBJob `json:"jobs"`
}

// persistedNZBJob strips runtime fields for JSON.
type persistedNZBJob struct {
	ID         string          `json:"id"`
	Name       string          `json:"name"`
	ServerID   string          `json:"serverID"`
	Dir        string          `json:"dir"`
	Status     string          `json:"status"`
	Error      string          `json:"error,omitempty"`
	TotalBytes int64           `json:"totalBytes"`
	DoneBytes  int64           `json:"doneBytes"`
	AddedAt    time.Time       `json:"addedAt"`
	Files      []*NZBFileState `json:"files"`
}

func (e *NZBEngine) statePath() string {
	return filepath.Join(e.app.DataDir, "nzb-state.json")
}

func (e *NZBEngine) Save() error {
	// Serialize writers — Close()'s direct Save can overlap a persistSoon
	// timer's Save; concurrent writes must never race on the state file.
	e.saveMu.Lock()
	defer e.saveMu.Unlock()
	// Grab job pointers under e.mu only — a worker holding j.mu across
	// disk I/O (rebuild, assemble) must not stall e.mu and every
	// add/list behind it. Snapshot, marshal and write all happen after
	// releasing it.
	e.mu.Lock()
	jobs := make([]*NZBJob, 0, len(e.order))
	for _, id := range e.order {
		if j := e.jobs[id]; j != nil {
			jobs = append(jobs, j)
		}
	}
	e.mu.Unlock()

	var out nzbStateFile
	for _, j := range jobs {
		if !j.mu.TryLock() {
			// Job lock is held elsewhere — persist the last-good snapshot
			// instead of stalling the entire save behind one busy job.
			e.mu.Lock()
			cp := e.snapCache[j.ID]
			e.mu.Unlock()
			if cp == nil {
				continue
			}
			out.Jobs = append(out.Jobs, persistedNZBJob{
				ID: cp.ID, Name: cp.Name, ServerID: cp.ServerID, Dir: cp.Dir,
				Status: cp.Status, Error: cp.Error,
				TotalBytes: cp.TotalBytes, DoneBytes: cp.DoneBytes,
				AddedAt: cp.AddedAt, Files: cp.Files,
			})
			continue
		}
		files := make([]*NZBFileState, len(j.Files))
		for i, f := range j.Files {
			fc := *f
			fc.Failed = append([]int{}, f.Failed...)
			files[i] = &fc
		}
		out.Jobs = append(out.Jobs, persistedNZBJob{
			ID: j.ID, Name: j.Name, ServerID: j.ServerID, Dir: j.Dir,
			Status: j.Status, Error: j.Error,
			TotalBytes: j.TotalBytes, DoneBytes: j.DoneBytes,
			AddedAt: j.AddedAt, Files: files,
		})
		j.mu.Unlock()
	}
	return writeStateJSON(e.statePath(), out)
}

func (e *NZBEngine) Load() error {
	var sf nzbStateFile
	if err := readJSON(e.statePath(), &sf); err != nil {
		return err
	}
	// Bound restore scans: one goroutine per job on a slow disk means
	// thousands of threads blocked in syscalls — checkmcount panics
	// past ~10k. A handful of concurrent rebuilds is plenty.
	scanSem := make(chan struct{}, 8)
	for i := range sf.Jobs {
		p := sf.Jobs[i]
		j := &NZBJob{
			ID: p.ID, Kind: "nzb", Name: p.Name, ServerID: p.ServerID,
			Dir: p.Dir, Status: p.Status, Error: p.Error,
			TotalBytes: p.TotalBytes, DoneBytes: p.DoneBytes,
			AddedAt: p.AddedAt, Files: p.Files,
			doneSet: map[string]map[int]bool{}, failedSet: map[string]map[int]bool{},
			mu: new(sync.Mutex),
		}
		for _, f := range j.Files {
			if f.Failed == nil {
				f.Failed = []int{}
			}
			j.doneSet[f.Name] = map[int]bool{}
			j.failedSet[f.Name] = map[int]bool{}
			for _, n := range f.Failed {
				j.failedSet[f.Name][n] = true
			}
		}
		e.mu.Lock()
		e.jobs[j.ID] = j
		e.order = append(e.order, j.ID)
		e.mu.Unlock()
		// Rebuild done-state from parts on disk (source of truth), then
		// auto-resume incomplete jobs.
		go func(job *NZBJob) {
			scanSem <- struct{}{}
			defer func() { <-scanSem }()
			e.rebuildDoneFromDisk(job)
			job.mu.Lock()
			resume := job.Status == "downloading" || job.Status == "queued"
			verify := job.Status == "verifying"
			job.mu.Unlock()
			if resume {
				e.resumeJob(job)
			} else if verify {
				// Restarted mid-PAR2 — the repair goroutine died with
				// the process; respawn it so the job resolves.
				go e.repairWithPar(job)
			}
		}(j)
	}
	return nil
}

// ---------- adding ----------

// AddNZB registers a parsed NZB for download. serverID may be "" → first server.
func (e *NZBEngine) AddNZB(doc *NZBDoc, nzbName, serverID string, category ...string) (string, error) {
	if len(doc.Files) == 0 {
		return "", fmt.Errorf("nzb has no files")
	}
	if serverID == "" {
		if srv := e.defaultServer(); srv != nil {
			serverID = srv.ID
		} else {
			return "", fmt.Errorf("no news server configured — add one in Settings")
		}
	}
	if e.serverByID(serverID) == nil {
		return "", fmt.Errorf("unknown server %q", serverID)
	}

	// Dedupe: regrab sweeps re-dispatch the same release — if an identical
	// job is already in-flight, hand back its id instead of queueing a copy.
	norm := strings.ToLower(strings.TrimSpace(nzbName))
	e.mu.Lock()
	for _, ex := range e.jobs {
		if ex == nil || strings.ToLower(ex.Name) != norm {
			continue
		}
		if !ex.mu.TryLock() {
			// Busy job — conservatively treat as live.
			id0 := ex.ID
			e.mu.Unlock()
			return id0, nil
		}
		st := ex.Status
		id0 := ex.ID
		ex.mu.Unlock()
		if st != "done" && st != "error" {
			e.mu.Unlock()
			return id0, nil
		}
	}
	e.mu.Unlock()

	id := e.ids.next("nzb")
	dirName := sanitizeName(nzbName)
	if dirName == "" || dirName == "nzb" {
		dirName = fmt.Sprintf("nzb-%s", id[len(id)-6:])
	}
	base := e.nzbDir
	cat := ""
	// An empty/blank category must NOT become a dir — sanitizeName("")
	// returns "unnamed", which used to send every category-less job into
	// DownloadDir/unnamed instead of the default nzb dir.
	if len(category) > 0 && strings.TrimSpace(category[0]) != "" {
		cat = sanitizeName(category[0])
	}
	if cat != "" {
		base = filepath.Join(e.app.Config.DownloadDir, cat)
	}
	dir := filepath.Join(base, dirName+"-"+shortHash(id))
	if err := ensureDir(dir); err != nil {
		return "", err
	}

	j := &NZBJob{
		ID: id, Kind: "nzb", Name: nzbName, ServerID: serverID,
		Dir: dir, Status: "queued", Category: cat,
		AddedAt:   time.Now(),
		doneSet:   map[string]map[int]bool{},
		failedSet: map[string]map[int]bool{},
		mu:        new(sync.Mutex),
	}
	for _, nf := range doc.Files {
		fs := &NZBFileState{
			Name: nf.Name, Subject: nf.Subject,
			TotalBytes: nf.TotalBytes, Segments: len(nf.Segments),
			Failed:  []int{},
			SegList: append([]NZBSegment{}, nf.Segments...),
		}
		j.Files = append(j.Files, fs)
		j.doneSet[nf.Name] = map[int]bool{}
		j.failedSet[nf.Name] = map[int]bool{}
		j.TotalBytes += nf.TotalBytes
		j.SegmentsTotal += len(nf.Segments)
	}

	e.mu.Lock()
	e.jobs[id] = j
	e.order = append(e.order, id)
	e.mu.Unlock()
	e.persistSoon()
	go e.maybeStart(j)
	return id, nil
}

// ParseAndAdd handles raw .nzb bytes (already gunzipped-or-not) + optional name.
func (e *NZBEngine) ParseAndAdd(data []byte, nzbName, serverID string, category ...string) (string, error) {
	doc, err := ParseNZB(data)
	if err != nil {
		return "", err
	}
	if nzbName == "" {
		nzbName = doc.Name
	}
	return e.AddNZB(doc, nzbName, serverID, category...)
}

// FetchAndAdd downloads an .nzb over HTTP(S) then adds it.
func (e *NZBEngine) FetchAndAdd(ctx context.Context, url, serverID string, category ...string) (string, error) {
	req, err := httpNewRequest(ctx, url)
	if err != nil {
		return "", err
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", fmt.Errorf("fetch %s: %s", url, resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return "", err
	}
	name := ""
	if cd := resp.Header.Get("Content-Disposition"); cd != "" {
		name = filenameFromDisposition(cd)
	}
	if name == "" {
		name = strings.TrimSuffix(filepath.Base(url), ".nzb")
	}
	return e.ParseAndAdd(data, name, serverID, category...)
}

// ---------- control ----------

func (e *NZBEngine) orderSnapshot() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]string, len(e.order))
	copy(out, e.order)
	return out
}

func (e *NZBEngine) find(id string) *NZBJob {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.jobs[id]
}

func (e *NZBEngine) Pause(id string) error {
	j := e.find(id)
	if j == nil {
		return errNotFound
	}
	// j.mu must never be taken under e.mu — workers hold j.mu across
	// long disk scans (rebuildDoneFromDisk/assembleGapped), which would
	// wedge every e.mu consumer (adds, listing, save) behind it.
	e.mu.Lock()
	rt := e.runtimes[id]
	e.mu.Unlock()
	if rt != nil {
		rt.cancel()
	}
	j.mu.Lock()
	j.Status = "paused"
	j.mu.Unlock()
	e.persistSoon()
	return nil
}

func (e *NZBEngine) Resume(id string) error {
	j := e.find(id)
	if j == nil {
		return errNotFound
	}
	j.mu.Lock()
	if j.Status == "done" {
		j.mu.Unlock()
		return nil
	}
	j.Status = "queued"
	j.Error = ""
	j.mu.Unlock()
	e.persistSoon()
	go e.resumeJob(j)
	return nil
}

func (e *NZBEngine) Remove(id string, deleteFiles bool) error {
	j := e.find(id)
	if j == nil {
		return errNotFound
	}
	e.mu.Lock()
	if rt := e.runtimes[id]; rt != nil {
		rt.cancel()
	}
	delete(e.jobs, id)
	delete(e.runtimes, id)
	e.mu.Unlock()
	for i := range j.Files {
		j.mu.Lock()
		asm := j.Files[i].asmLock()
		j.mu.Unlock()
		asm.Lock()
		e.freeBuf(j, i)
		if j.Files[i].asmW != nil {
			_ = j.Files[i].asmW.Close()
			j.Files[i].asmW = nil
		}
		asm.Unlock()
	}
	e.rebuildOrder()
	if deleteFiles && j.Dir != "" {
		_ = os.RemoveAll(j.Dir)
	}
	e.persistSoon()
	go e.promoteQueued()
	return nil
}

func (e *NZBEngine) rebuildOrder() {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []string
	for _, id := range e.order {
		if _, ok := e.jobs[id]; ok {
			out = append(out, id)
		}
	}
	e.order = out
}

// ---------- listing / stats ----------

func (e *NZBEngine) List() []*NZBJob {
	e.mu.Lock()
	jobs := make([]*NZBJob, 0, len(e.order))
	for _, id := range e.order {
		if j := e.jobs[id]; j != nil {
			jobs = append(jobs, j)
		}
	}
	e.mu.Unlock()
	out := make([]*NZBJob, 0, len(jobs))
	var active int64
	for _, j := range jobs {
		s := e.snapshotLocked(j)
		if s.Status == "downloading" || s.Status == "queued" {
			active++
		}
		out = append(out, s)
	}
	e.activeN.Store(active)
	e.totalN.Store(int64(len(out)))
	return out
}

// snapshotLocked builds an API-safe copy + refreshes progress/speed.
// Uses TryLock + a last-good cache: a job whose lock is held by slow
// disk work must not wedge the whole snapshot behind it.
func (e *NZBEngine) snapshotLocked(j *NZBJob) *NZBJob {
	if !j.mu.TryLock() {
		e.mu.Lock()
		cp := e.snapCache[j.ID]
		e.mu.Unlock()
		if cp != nil {
			return cp
		}
		// No snapshot yet — report a minimal placeholder.
		return &NZBJob{ID: j.ID, Kind: j.Kind, Name: j.Name, Status: "busy"}
	}
	cp := *j
	cp.mu = nil // never copy the mutex pointer into API snapshots
	// Files stay out of the state payload — at ~2k jobs the serialized
	// per-file state was pushing /api/state to 16MB+/25s responses. The
	// UI lazy-loads per-job files via /api/jobs/{kind}/{id}/files.
	cp.Files = nil
	var total, done int64
	var segs, segDone, segFail int
	for _, f := range j.Files {
		total += f.TotalBytes
		done += f.DoneBytes
		segs += f.Segments
		segDone += f.SegDone
		segFail += len(f.Failed)
	}
	cp.TotalBytes = total
	cp.DoneBytes = done
	cp.SegmentsTotal = segs
	cp.SegmentsDone = segDone
	cp.SegmentsFailed = segFail
	// Progress: segments, not bytes — TotalBytes is the encoded (yEnc)
	// size while DoneBytes is decoded payload, so byte math caps ~97%.
	if segs > 0 {
		cp.Progress = float64(segDone) / float64(segs)
	} else if total > 0 {
		cp.Progress = float64(done) / float64(total)
	}
	if cp.Status == "done" || cp.Status == "seeding" {
		// Terminal jobs are verified complete — persisted counters can
		// lag after repair/parts-cleanup; report full for every field
		// the UI uses, not just Progress.
		cp.Progress = 1
		cp.DoneBytes = cp.TotalBytes
		cp.SegmentsDone = cp.SegmentsTotal
		cp.SegmentsFailed = 0
	} else if cp.Progress > 1 {
		cp.Progress = 1
	}
	j.mu.Unlock()
	// ServerName + runtime speed: read outside j.mu — taking cfgMu/rt.mu
	// under j.mu meant a stalled config lock wedged every job waiter.
	if cp.ServerName == "" {
		cp.ServerName = e.ServerName(j.ServerID)
	}
	e.mu.Lock()
	rt := e.runtimes[j.ID]
	e.mu.Unlock()
	if rt != nil {
		rt.mu.Lock()
		now := time.Now()
		if !rt.lastTS.IsZero() {
			if dt := now.Sub(rt.lastTS).Seconds(); dt > 0 {
				rt.down = int64(float64(cp.DoneBytes-rt.lastDone) / dt)
			}
		}
		rt.lastDone = cp.DoneBytes
		rt.lastTS = now
		cp.DownSpeed = rt.down
		rt.mu.Unlock()
	} else {
		cp.DownSpeed = 0
	}
	e.mu.Lock()
	e.snapCache[j.ID] = &cp
	e.mu.Unlock()
	return &cp
}

// ActiveCount returns the count cached by the last List() — taking j.mu
// under e.mu here meant one job whose lock is held by slow disk work
// (unpack, parts rebuild) wedged the entire engine behind e.mu.
func (e *NZBEngine) ActiveCount() int {
	return int(e.activeN.Load())
}

// TotalCount returns all NZB jobs (any status) cached by the last List() —
// matches the torrent side's total-job semantics for the UI counter.
func (e *NZBEngine) TotalCount() int {
	return int(e.totalN.Load())
}

// GlobalDownSpeed sums the cached per-job download speeds (updated by
// snapshotLocked during List()). Must not resample here — a second sample
// taken microseconds after List() would zero out rt.down for the snapshot.
func (e *NZBEngine) GlobalDownSpeed() int64 {
	e.mu.Lock()
	rts := make([]*nzbRuntime, 0, len(e.runtimes))
	for _, rt := range e.runtimes {
		rts = append(rts, rt)
	}
	e.mu.Unlock()
	var sum int64
	for _, rt := range rts {
		rt.mu.Lock()
		sum += rt.down
		rt.mu.Unlock()
	}
	return sum
}

// FileDiskPath returns absolute path for an NZB output file.
func (e *NZBEngine) FileDiskPath(jobID, name string) (string, bool) {
	j := e.find(jobID)
	if j == nil {
		return "", false
	}
	// Guard against traversal.
	clean := filepath.Clean(name)
	if strings.HasPrefix(clean, "..") || filepath.IsAbs(clean) {
		return "", false
	}
	p := filepath.Join(j.Dir, clean)
	return p, true
}

// persistSoon debounces state writes.
func (e *NZBEngine) persistSoon() {
	e.persistMu.Lock()
	defer e.persistMu.Unlock()
	if e.persistT != nil {
		e.persistT.Reset(60 * time.Second)
		return
	}
	e.persistT = time.AfterFunc(60*time.Second, func() { _ = e.Save() })
}

// ---------- server helpers ----------

func (e *NZBEngine) serverByID(id string) *NNTPServer {
	srvs := e.app.servers()
	for i := range srvs {
		if srvs[i].ID == id {
			return &srvs[i]
		}
	}
	return nil
}

func (e *NZBEngine) defaultServer() *NNTPServer {
	servers := e.app.servers()
	if len(servers) == 0 {
		return nil
	}
	for i := range servers {
		if !servers[i].BackupOnly {
			return &servers[i]
		}
	}
	return &servers[0]
}

func (e *NZBEngine) poolFor(srv *NNTPServer) *nntpPool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if p, ok := e.pools[srv.ID]; ok {
		return p
	}
	p := newNNTPPool(*srv)
	e.pools[srv.ID] = p
	return p
}

// ResetPools drops all NNTP pools (call after server config changes).
func (e *NZBEngine) ResetPools() {
	e.mu.Lock()
	pools := e.pools
	e.pools = map[string]*nntpPool{}
	e.mu.Unlock()
	for _, p := range pools {
		p.Close()
	}
}

// ServerName returns display name for a server id.
func (e *NZBEngine) ServerName(id string) string {
	if s := e.serverByID(id); s != nil {
		if s.Name != "" {
			return s.Name
		}
		return s.Host
	}
	return ""
}

// Files returns API view of an NZB job's files.
func (e *NZBEngine) Files(id string) ([]map[string]any, error) {
	j := e.find(id)
	if j == nil {
		return nil, errNotFound
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	out := make([]map[string]any, 0, len(j.Files))
	for _, f := range j.Files {
		out = append(out, map[string]any{
			"name":     f.Name,
			"size":     f.TotalBytes,
			"done":     f.DoneBytes,
			"segments": f.Segments,
			"segDone":  f.SegDone,
			"failed":   len(f.Failed),
			"complete": f.Complete,
			"subject":  f.Subject,
		})
	}
	return out, nil
}

// JobDir returns the output directory for an NZB job.
func (e *NZBEngine) JobDir(id string) (string, bool) {
	j := e.find(id)
	if j == nil || j.Dir == "" {
		return "", false
	}
	return j.Dir, true
}
