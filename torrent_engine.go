package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	g "github.com/anacrolix/generics"
	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
	"golang.org/x/time/rate"
)

// torrentStateEntry is what we persist per torrent in state.json.
type torrentStateEntry struct {
	IH         string         `json:"ih"`
	IH2        string         `json:"ih2,omitempty"`
	Magnet     string         `json:"magnet,omitempty"`
	TorrentB64 string         `json:"torrent,omitempty"` // base64 bencoded .torrent
	Name       string         `json:"name,omitempty"`
	Trackers   [][]string     `json:"trackers,omitempty"`
	Webseeds   []string       `json:"webseeds,omitempty"`
	Sources    []string       `json:"sources,omitempty"`
	DhtNodes   []string       `json:"dht,omitempty"`
	Paused     bool           `json:"paused"`
	// AutoPaused marks entries parked by the active-queue enforcer (as
	// opposed to a user/client pause) — only these are auto-promoted when
	// a slot frees. StalledAt records when a download was parked for
	// stalling; it becomes re-eligible after a cooldown.
	AutoPaused bool           `json:"autoPaused,omitempty"`
	StalledAt  time.Time      `json:"stalledAt,omitempty"`
	CustomName string         `json:"customname,omitempty"`
	MaxConns   int            `json:"maxconns,omitempty"`
	Dir        string         `json:"dir"`
	Category   string         `json:"category,omitempty"`
	FilePrio   map[string]int `json:"fileprio,omitempty"`
	AddedAt    time.Time      `json:"addedAt"`
}

type rateSample struct {
	read, written int64
	ts            time.Time
}

// TorrentEngine wraps torrent.Client with persistence and an API-friendly facade.
type TorrentEngine struct {
	app       *App
	client    *torrent.Client
	storage   storage.ClientImplCloser
	mu        sync.Mutex
	states    map[string]*torrentStateEntry // by infohash hex
	order     []string                      // infohash hexes in add order
	dirs      map[string]string             // infohash hex -> absolute torrent dir
	cats      map[string]string             // infohash hex -> category
	rates     map[string]*rateSample
	lastRates map[string]lastRate
	ids       idGen
	persistMu sync.Mutex
	persistT  *time.Timer
	dlLimiter *rate.Limiter
	ulLimiter *rate.Limiter
	dlLim     int64
	ulLim     int64
	seedSince map[string]time.Time // first-observed-seeding time per ih
	limited   map[string]bool      // already auto-paused by seed limits
	stallSince map[string]time.Time // when an active torrent last had ~0 progress
	stopLim   chan struct{}
}

type lastRate struct{ down, up int64 }

func NewTorrentEngine(app *App) (*TorrentEngine, error) {
	e := &TorrentEngine{
		app:       app,
		states:    make(map[string]*torrentStateEntry),
		dirs:      make(map[string]string),
		cats:      make(map[string]string),
		rates:     make(map[string]*rateSample),
		lastRates: make(map[string]lastRate),
		seedSince:  make(map[string]time.Time),
		limited:    make(map[string]bool),
		stallSince: make(map[string]time.Time),
		stopLim:    make(chan struct{}),
	}

	base := filepath.Join(app.Config.DownloadDir, "torrents")
	if err := ensureDir(base); err != nil {
		return nil, err
	}
	pc, err := storage.NewBoltPieceCompletion(base)
	if err != nil {
		pc = storage.NewMapPieceCompletion()
	}

	claimed := make(map[string]string) // dirName -> infohash hex
	var claimMu sync.Mutex
	e.storage = storage.NewFileOpts(storage.NewFileClientOpts{
		ClientBaseDir:   base,
		PieceCompletion: pc,
		UsePartFiles:    g.Some(true),
		TorrentDirMaker: func(baseDir string, info *metainfo.Info, ih metainfo.Hash) string {
			name := ""
			if info != nil {
				name = info.BestName()
			}
			if name == "" || name == metainfo.NoName {
				name = ih.HexString()
			}
			dirName := sanitizeName(name)
			claimMu.Lock()
			if other, ok := claimed[dirName]; ok && other != ih.HexString() {
				dirName = fmt.Sprintf("%s-%s", dirName, ih.HexString()[:8])
				if o2, ok2 := claimed[dirName]; ok2 && o2 != ih.HexString() {
					dirName = fmt.Sprintf("%s-%d", dirName, time.Now().UnixNano()%100000)
				}
			}
			claimed[dirName] = ih.HexString()
			claimMu.Unlock()
			e.mu.Lock()
			root := baseDir
			if cat := e.cats[ih.HexString()]; cat != "" {
				root = filepath.Join(e.app.Config.DownloadDir, sanitizeName(cat))
			}
			tdir := filepath.Join(root, dirName)
			e.dirs[ih.HexString()] = tdir
			if st := e.states[ih.HexString()]; st != nil && st.Dir != tdir {
				st.Dir = tdir
				e.persistSoon()
			}
			e.mu.Unlock()
			return tdir
		},
	})

	cfg := torrent.NewDefaultClientConfig()
	cfg.ClientDhtConfig.NoDHT = !app.Config.EnableDHT
	cfg.DataDir = base
	cfg.DefaultStorage = e.storage
	cfg.ListenPort = app.Config.BTListenPort
	cfg.DisablePEX = !app.Config.EnablePEX
	cfg.NoDefaultPortForwarding = !app.Config.EnableUPnP
	cfg.HTTPUserAgent = "Stroom/" + app.version
	// Conn limits sized for rotational storage: each peer conn doing piece
	// I/O pins an OS thread while blocked — generous defaults let the
	// thread count spiral into the thousands once the disk saturates.
	cfg.EstablishedConnsPerTorrent = 20
	cfg.HalfOpenConnsPerTorrent = 10
	cfg.TotalHalfOpenConns = 60
	cfg.TorrentPeersLowWater = 15
	cfg.TorrentPeersHighWater = 60
	cfg.Seed = true // keep completed torrents seeding + accepting peers
	if os.Getenv("STROOM_DISABLE_UTP") != "" {
		cfg.DisableUTP = true
	}
	if os.Getenv("STROOM_DEBUG") != "" {
		cfg.Debug = true
		cfg.Slogger = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	// Unique peer ID per client instance (avoids self-connection drops).
	var pid [20]byte
	if _, err := rand.Read(pid[:]); err == nil {
		pid[0] = '-'
		pid[1] = 'S'
		pid[2] = 'T'
		cfg.PeerID = string(pid[:])
	}
	// The client requires non-nil limiters; rate.Inf = unlimited.
	dlLim := rate.Inf
	if app.Config.DownloadLimit > 0 {
		dlLim = rate.Limit(app.Config.DownloadLimit)
	}
	ulLim := rate.Inf
	if app.Config.UploadLimit > 0 {
		ulLim = rate.Limit(app.Config.UploadLimit)
	}
	_ = dlLim
	cfg.DownloadRateLimiter = app.downloadLimiter()
	cfg.UploadRateLimiter = rate.NewLimiter(ulLim, 4<<20)
	e.dlLimiter = cfg.DownloadRateLimiter
	e.ulLimiter = cfg.UploadRateLimiter
	e.dlLim = app.Config.DownloadLimit
	e.ulLim = app.Config.UploadLimit

	cl, err := torrent.NewClient(cfg)
	if err != nil {
		return nil, fmt.Errorf("torrent client: %w", err)
	}
	e.client = cl
	go e.seedLimitLoop()
	go e.queueLoop()
	return e, nil
}

func (e *TorrentEngine) Close() {
	close(e.stopLim)
	e.Save()
	if e.client != nil {
		e.client.Close()
	}
	if e.storage != nil {
		e.storage.Close()
	}
}

// ---------- persistence ----------

func (e *TorrentEngine) statePath() string {
	return filepath.Join(e.app.DataDir, "state.json")
}

type torrentOnlyState struct {
	Torrents []torrentStateEntry `json:"torrents"`
}

func (e *TorrentEngine) Save() error {
	e.mu.Lock()
	ts := torrentOnlyState{}
	for _, ih := range e.order {
		if s, ok := e.states[ih]; ok {
			ts.Torrents = append(ts.Torrents, *s)
		}
	}
	e.mu.Unlock()
	return writeStateJSON(e.statePath(), ts)
}

func (e *TorrentEngine) Load() error {
	var ts torrentOnlyState
	if err := readJSON(e.statePath(), &ts); err != nil {
		return err
	}
	// Stagger restores: hundreds of simultaneous AddTorrentSpec calls hold the
	// client lock through storage verification and starve snapshot readers.
	restoreSem := make(chan struct{}, 4)
	for i := range ts.Torrents {
		s := ts.Torrents[i]
		e.mu.Lock()
		e.states[s.IH] = &s
		e.order = append(e.order, s.IH)
		e.mu.Unlock()
		go func() {
			restoreSem <- struct{}{}
			defer func() { <-restoreSem }()
			e.restoreTorrent(&s)
		}()
		time.Sleep(25 * time.Millisecond)
	}
	return nil
}

// restoreTorrent re-adds a persisted torrent to the client.
func (e *TorrentEngine) restoreTorrent(s *torrentStateEntry) {
	if s.Paused {
		// Parked entries stay out of the client — hundreds of paused
		// torrents would flood the client lock on every restart for no
		// benefit. Resume re-adds them on demand.
		return
	}
	var spec *torrent.TorrentSpec
	var err error
	if s.TorrentB64 != "" {
		raw, derr := base64.StdEncoding.DecodeString(s.TorrentB64)
		if derr == nil {
			mi, merr := metainfo.Load(bytes.NewReader(raw))
			if merr == nil {
				spec, err = torrent.TorrentSpecFromMetaInfoErr(mi)
			}
		}
	}
	if spec == nil && s.Magnet != "" {
		spec, err = torrent.TorrentSpecFromMagnetUri(s.Magnet)
	}
	if spec == nil {
		spec, err = magnetSpecFromHash(s)
	}
	if err != nil || spec == nil {
		return
	}
	if len(s.Trackers) > 0 {
		spec.Trackers = mergeTrackers(spec.Trackers, s.Trackers)
	}
	if len(s.Webseeds) > 0 {
		spec.Webseeds = append(spec.Webseeds, s.Webseeds...)
	}
	if len(s.Sources) > 0 {
		spec.Sources = append(spec.Sources, s.Sources...)
	}
	if len(s.DhtNodes) > 0 {
		spec.DhtNodes = append(spec.DhtNodes, s.DhtNodes...)
	}
	if s.Name != "" && spec.DisplayName == "" {
		spec.DisplayName = s.Name
	}
	t, _, aerr := e.client.AddTorrentSpec(spec)
	if aerr != nil {
		slog.Warn("torrent restore failed", "ih", s.IH, "err", aerr)
		return
	}
	if s.Paused {
		t.DisallowDataDownload()
		t.DisallowDataUpload()
	}
	// Async: GotInfo can take minutes for cold magnets, and restoreSem
	// slots held waiting for metadata stall the whole restore wave.
	go e.onTorrentReady(t, s)
}

func mergeTrackers(a, b [][]string) [][]string {
	seen := map[string]bool{}
	var out [][]string
	for _, tier := range append(append([][]string{}, a...), b...) {
		var kept []string
		for _, u := range tier {
			if !seen[u] {
				seen[u] = true
				kept = append(kept, u)
			}
		}
		if len(kept) > 0 {
			out = append(out, kept)
		}
	}
	return out
}

func magnetSpecFromHash(s *torrentStateEntry) (*torrent.TorrentSpec, error) {
	h := metainfo.NewHashFromHex(s.IH)
	if h.IsZero() {
		return nil, errors.New("bad infohash")
	}
	return &torrent.TorrentSpec{
		AddTorrentOpts: torrent.AddTorrentOpts{InfoHash: h},
		Trackers:       s.Trackers,
		DisplayName:    s.Name,
	}, nil
}

// onTorrentReady applies file priorities and pause state once metadata arrives.
func (e *TorrentEngine) onTorrentReady(t *torrent.Torrent, s *torrentStateEntry) {
	select {
	case <-t.GotInfo():
	case <-t.Closed():
		return
	}
	e.mu.Lock()
	st := e.states[t.InfoHash().HexString()]
	e.mu.Unlock()
	if st == nil {
		st = s
	}
	if t.Info() == nil {
		return
	}
	for _, f := range t.Files() {
		prio := torrent.PiecePriorityNormal
		if st.FilePrio != nil {
			if v, ok := st.FilePrio[f.Path()]; ok {
				prio = torrent.PiecePriority(v)
			}
		}
		f.SetPriority(prio)
	}
	anyWanted := false
	for _, f := range t.Files() {
		if f.Priority() != torrent.PiecePriorityNone {
			anyWanted = true
			break
		}
	}
	if !anyWanted {
		t.DownloadAll()
	}
	if st.Paused {
		t.DisallowDataDownload()
		t.DisallowDataUpload()
	} else {
		t.AllowDataDownload()
		t.AllowDataUpload()
	}
	if st.MaxConns > 0 {
		t.SetMaxEstablishedConns(st.MaxConns)
	}
	if st.CustomName != "" {
		t.SetDisplayName(st.CustomName)
	}
	e.persistSoon()
}

// ---------- adding ----------

type AddInput struct {
	Magnet     string
	TorrentB64 string // base64 .torrent bytes
	Name       string
	Category   string
}

// AddTorrent adds a magnet or .torrent. Returns the job infohash hex.
func (e *TorrentEngine) AddTorrent(in AddInput) (string, error) {
	var spec *torrent.TorrentSpec
	var err error
	var mi *metainfo.MetaInfo

	switch {
	case in.TorrentB64 != "":
		raw, derr := base64.StdEncoding.DecodeString(in.TorrentB64)
		if derr != nil {
			return "", fmt.Errorf("bad torrent data: %w", derr)
		}
		mi, err = metainfo.Load(bytes.NewReader(raw))
		if err != nil {
			return "", fmt.Errorf("parsing .torrent: %w", err)
		}
		spec, err = torrent.TorrentSpecFromMetaInfoErr(mi)
		if err != nil {
			return "", fmt.Errorf("bad torrent: %w", err)
		}
	case in.Magnet != "":
		spec, err = torrent.TorrentSpecFromMagnetUri(in.Magnet)
		if err != nil {
			return "", fmt.Errorf("bad magnet: %w", err)
		}
	default:
		return "", errors.New("nothing to add")
	}

	t, _, err := e.client.AddTorrentSpec(spec)
	if err != nil {
		return "", err
	}
	ih := t.InfoHash().HexString()

	st := &torrentStateEntry{
		IH:       ih,
		Magnet:   in.Magnet,
		Name:     in.Name,
		AddedAt:  time.Now(),
		FilePrio: map[string]int{},
		Category: sanitizeName(in.Category),
	}
	e.mu.Lock()
	if st.Category != "" {
		e.cats[ih] = st.Category
	}
	e.mu.Unlock()
	if in.TorrentB64 != "" {
		st.TorrentB64 = in.TorrentB64
		if mi != nil {
			if info, ierr := mi.UnmarshalInfo(); ierr == nil {
				if n := info.BestName(); n != "" && n != metainfo.NoName {
					st.Name = n
				}
			}
			st.Trackers = mi.UpvertedAnnounceList()
			st.Webseeds = mi.UrlList
		}
	}
	if st.Name == "" {
		st.Name = spec.DisplayName
	}
	st.Trackers = mergeTrackers(st.Trackers, spec.Trackers)
	st.Webseeds = append(st.Webseeds, spec.Webseeds...)
	st.Sources = append(st.Sources, spec.Sources...)
	st.DhtNodes = append(st.DhtNodes, spec.DhtNodes...)

	e.mu.Lock()
	if old, exists := e.states[ih]; exists {
		// Already tracked — keep existing state (pause/priorities preserved).
		st = old
	} else {
		e.order = append(e.order, ih)
		e.states[ih] = st
	}
	e.mu.Unlock()
	// Global pause: adds park themselves as queue-managed entries so they
	// promote automatically when the pause lifts.
	if e.app.configSnapshot().TorrentPaused && !st.Paused {
		st.Paused = true
		st.AutoPaused = true
		t.DisallowDataDownload()
		t.DisallowDataUpload()
	}

	go e.onTorrentReady(t, st)
	e.persistSoon()
	return ih, nil
}

func (e *TorrentEngine) AddMagnetURI(uri string) (string, error) {
	return e.AddTorrent(AddInput{Magnet: uri})
}

func (e *TorrentEngine) AddTorrentBytes(raw []byte) (string, error) {
	return e.AddTorrent(AddInput{TorrentB64: base64.StdEncoding.EncodeToString(raw)})
}

// AddTorrentURL fetches a .torrent over HTTP(S) and adds it.
func (e *TorrentEngine) AddTorrentURL(ctx context.Context, url string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "Stroom/"+e.app.version)
	resp, err := httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", fmt.Errorf("fetch %s: %s", url, resp.Status)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return "", err
	}
	name := ""
	if cd := resp.Header.Get("Content-Disposition"); cd != "" {
		if i := strings.Index(cd, "filename="); i >= 0 {
			name = strings.Trim(cd[i+9:], "\"; ")
			name = strings.TrimSuffix(name, ".torrent")
		}
	}
	ih, err := e.AddTorrent(AddInput{TorrentB64: base64.StdEncoding.EncodeToString(raw), Name: name})
	return ih, err
}

// ---------- control ----------

func (e *TorrentEngine) find(ih string) (*torrent.Torrent, *torrentStateEntry, error) {
	h := metainfo.NewHashFromHex(ih)
	if t, ok := e.client.Torrent(h); ok {
		e.mu.Lock()
		st := e.states[ih]
		e.mu.Unlock()
		return t, st, nil
	}
	// The client's short-hash map can miss entries whose canonical hash
	// differs from the persisted one (v2/hybrid, or a magnet whose hash
	// flipped after metadata) — fall back to a scan so actions still work
	// on every listed torrent.
	for _, t := range e.client.Torrents() {
		if t.InfoHash().HexString() != ih {
			continue
		}
		e.mu.Lock()
		st := e.states[ih]
		if st == nil {
			// Bookkeeping lost under a different hash — recreate so
			// pause/limits/persistence track this torrent again.
			st = &torrentStateEntry{
				IH: ih, Dir: e.dirs[ih], AddedAt: time.Now(),
				FilePrio: map[string]int{},
			}
			e.states[ih] = st
			have := false
			for _, o := range e.order {
				if o == ih {
					have = true
					break
				}
			}
			if !have {
				e.order = append(e.order, ih)
			}
		}
		e.mu.Unlock()
		return t, st, nil
	}
	return nil, nil, errNotFound
}

func (e *TorrentEngine) Pause(ih string) error {
	t, st, err := e.find(ih)
	if err != nil {
		// No live torrent — flag the persisted state so the pause sticks
		// across restore and the queue manager can park it.
		e.mu.Lock()
		st = e.states[ih]
		e.mu.Unlock()
		if st == nil {
			return err
		}
		st.Paused = true
		st.AutoPaused = false
		e.persistSoon()
		return nil
	}
	if st != nil {
		st.Paused = true
		st.AutoPaused = false
	}
	if t != nil {
		t.DisallowDataDownload()
		t.DisallowDataUpload()
	}
	e.persistSoon()
	return nil
}

func (e *TorrentEngine) Resume(ih string) error {
	t, st, err := e.find(ih)
	if err != nil {
		e.mu.Lock()
		st = e.states[ih]
		e.mu.Unlock()
		if st == nil {
			return err
		}
		st.Paused = false
		st.AutoPaused = false
		st.StalledAt = time.Time{}
		e.persistSoon()
		// Ghost entry with no live torrent — re-add so it actually resumes.
		go e.restoreTorrent(st)
		return nil
	}
	if t != nil && t.Info() != nil {
		for _, f := range t.Files() {
			if st != nil && st.FilePrio != nil {
				if v, ok := st.FilePrio[f.Path()]; ok {
					f.SetPriority(torrent.PiecePriority(v))
					continue
				}
			}
			if f.Priority() == torrent.PiecePriorityNone {
				f.SetPriority(torrent.PiecePriorityNormal)
			}
		}
	}
	if st != nil {
		st.Paused = false
		st.AutoPaused = false
		st.StalledAt = time.Time{}
	}
	e.mu.Lock()
	delete(e.limited, ih)
	e.mu.Unlock()
	if t != nil {
		t.AllowDataDownload()
		t.AllowDataUpload()
	}
	e.persistSoon()
	return nil
}

func (e *TorrentEngine) Remove(ih string, deleteFiles bool) error {
	t, _, _ := e.find(ih)
	e.mu.Lock()
	dir := e.dirs[ih]
	delete(e.states, ih)
	delete(e.dirs, ih)
	delete(e.rates, ih)
	delete(e.lastRates, ih)
	e.mu.Unlock()
	e.rebuildOrder()
	if t != nil {
		// Drop() holds the client lock through a synchronous storage
		// close that can take minutes on a busy disk — every
		// client.Torrents() reader (list/stats) stalls behind it.
		// Drop async: callers and the API stay responsive; the torrent
		// leaves the live list when its close completes.
		go t.Drop()
	}
	if deleteFiles && dir != "" {
		_ = os.RemoveAll(dir)
	}
	e.persistSoon()
	return nil
}

func (e *TorrentEngine) rebuildOrder() {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []string
	for _, ih := range e.order {
		if _, ok := e.states[ih]; ok {
			out = append(out, ih)
		}
	}
	e.order = out
}

func (e *TorrentEngine) SetFilePriority(ih string, filePath string, prio int) error {
	t, st, err := e.find(ih)
	if err != nil {
		return err
	}
	if t.Info() == nil {
		return errors.New("metadata not available yet")
	}
	for _, f := range t.Files() {
		if f.Path() == filePath || f.DisplayPath() == filePath {
			f.SetPriority(torrent.PiecePriority(prio))
			if st != nil && st.FilePrio != nil {
				st.FilePrio[filePath] = prio
			}
			e.persistSoon()
			return nil
		}
	}
	return errNotFound
}

// persistSoon debounces state writes.
func (e *TorrentEngine) persistSoon() {
	e.persistMu.Lock()
	defer e.persistMu.Unlock()
	if e.persistT != nil {
		e.persistT.Reset(2 * time.Second)
		return
	}
	e.persistT = time.AfterFunc(2*time.Second, func() { _ = e.Save() })
}

// SetRateLimits applies new global rate limits live (0 = unlimited).
func (e *TorrentEngine) SetRateLimits(down, up int64) {
	e.mu.Lock()
	e.dlLim, e.ulLim = down, up
	e.mu.Unlock()
	if e.dlLimiter != nil {
		if down <= 0 {
			e.dlLimiter.SetLimit(rate.Inf)
		} else {
			e.dlLimiter.SetLimit(rate.Limit(down))
		}
	}
	if e.ulLimiter != nil {
		if up <= 0 {
			e.ulLimiter.SetLimit(rate.Inf)
		} else {
			e.ulLimiter.SetLimit(rate.Limit(up))
		}
	}
}

// queueLoop enforces TorrentMaxActive: at most N torrents may be in
// downloading/metadata state at once (done + seeding don't count).
// Actives that stall get parked and rotated to the back of the queue so
// dead releases can't clog the slots; queue-parked entries promote back
// oldest-first, with a cooldown on stall-parked ones.
func (e *TorrentEngine) queueLoop() {
	tick := time.NewTicker(20 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-e.stopLim:
			return
		case <-tick.C:
		}
		e.enforceQueue()
	}
}

func (e *TorrentEngine) enforceQueue() {
	cfg := e.app.configSnapshot()
	max := cfg.TorrentMaxActive
	if max == 0 {
		max = 10
	}
	if max < 0 {
		return
	}
	const stallRate = 4096 // bytes/s — below this counts as stalled
	const (
		dlGrace   = 90 * time.Second
		metaGrace = 3 * time.Minute
		stallCool = 30 * time.Minute
	)
	now := time.Now()

	type act struct {
		ih    string
		st    *torrentStateEntry
		down  int64
		meta  bool
		added time.Time
	}
	var active []act
	for _, t := range e.client.Torrents() {
		ih := t.InfoHash().HexString()
		st := e.stateFor(ih)
		if st != nil && st.Paused {
			continue
		}
		info := t.Info() != nil
		if info && t.Length() > 0 && t.BytesCompleted() >= t.Length() {
			continue // done/seeding — not an active slot
		}
		added := now
		if st != nil && !st.AddedAt.IsZero() {
			added = st.AddedAt
		}
		active = append(active, act{
			ih: ih, st: st, meta: !info, added: added,
			down: e.lastRateFor(ih).down,
		})
	}

	// Park stalled actives — they go back in the queue on cooldown.
	var live []act
	e.mu.Lock()
	for _, a := range active {
		grace := dlGrace
		if a.meta {
			grace = metaGrace
		}
		if a.down >= stallRate {
			delete(e.stallSince, a.ih)
			live = append(live, a)
			continue
		}
		since, ok := e.stallSince[a.ih]
		if !ok {
			e.stallSince[a.ih] = now
			live = append(live, a)
			continue
		}
		if now.Sub(since) < grace {
			live = append(live, a)
			continue
		}
		delete(e.stallSince, a.ih)
	}
	inQ := make(map[string]bool, len(active))
	for _, a := range active {
		inQ[a.ih] = true
	}
	for ih := range e.stallSince {
		if !inQ[ih] {
			delete(e.stallSince, ih)
		}
	}
	e.mu.Unlock()

	liveSet := make(map[string]bool, len(live))
	for _, a := range live {
		liveSet[a.ih] = true
	}
	for _, a := range active {
		if !liveSet[a.ih] {
			e.parkForQueue(a.ih, true)
		}
	}
	active = live

	// Over the cap: park extras — slowest first, newest breaks ties.
	if len(active) > max {
		sort.SliceStable(active, func(i, j int) bool {
			if active[i].down != active[j].down {
				return active[i].down < active[j].down
			}
			return active[i].added.After(active[j].added)
		})
		for _, a := range active[max:] {
			e.parkForQueue(a.ih, false)
		}
		active = active[:max]
	}

	// Under the cap: promote queue-parked entries, oldest first. Stall-
	// parked entries wait out their cooldown first. A global pause stops
	// promotion entirely — parked entries wait it out.
	if slots := max - len(active); slots > 0 && !cfg.TorrentPaused {
		e.mu.Lock()
		var next []*torrentStateEntry
		for _, ih := range e.order {
			st := e.states[ih]
			if st == nil || !st.Paused || !st.AutoPaused {
				continue
			}
			if !st.StalledAt.IsZero() && now.Sub(st.StalledAt) < stallCool {
				continue
			}
			next = append(next, st)
			if len(next) >= slots {
				break
			}
		}
		e.mu.Unlock()
		for _, st := range next {
			e.unparkForQueue(st.IH)
		}
	}
}

// parkForQueue pauses a torrent as a queue-managed park (eligible for
// auto-promotion later). stalled marks it as rotated-out for cooldown.
func (e *TorrentEngine) parkForQueue(ih string, stalled bool) {
	_ = e.Pause(ih)
	e.mu.Lock()
	if st := e.states[ih]; st != nil {
		st.AutoPaused = true
		if stalled {
			st.StalledAt = time.Now()
		}
	}
	e.mu.Unlock()
}

func (e *TorrentEngine) unparkForQueue(ih string) {
	e.mu.Lock()
	if st := e.states[ih]; st != nil {
		st.AutoPaused = false
		st.StalledAt = time.Time{}
	}
	e.mu.Unlock()
	_ = e.Resume(ih)
}

// seedLimitLoop enforces global SeedRatioLimit / SeedTimeMin: completed
// torrents are auto-paused once the configured share target is reached.
// A torrent paused this way stays paused until the user resumes it.
func (e *TorrentEngine) seedLimitLoop() {
	tick := time.NewTicker(30 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-e.stopLim:
			return
		case <-tick.C:
		}
		e.checkSeedLimits()
	}
}

func (e *TorrentEngine) checkSeedLimits() {
	cfg := e.app.configSnapshot()
	if cfg.SeedRatioLimit <= 0 && cfg.SeedTimeMin <= 0 {
		return
	}
	for _, t := range e.client.Torrents() {
		if !t.Seeding() {
			continue
		}
		ih := t.InfoHash().HexString()
		e.mu.Lock()
		if e.limited[ih] {
			e.mu.Unlock()
			continue
		}
		if _, ok := e.seedSince[ih]; !ok {
			e.seedSince[ih] = time.Now()
		}
		since := e.seedSince[ih]
		e.mu.Unlock()

		cs := t.Stats()
		size := t.Length()
		hitRatio := cfg.SeedRatioLimit > 0 && size > 0 &&
			float64(cs.BytesWrittenData.Int64())/float64(size) >= cfg.SeedRatioLimit
		hitTime := cfg.SeedTimeMin > 0 && time.Since(since) >= time.Duration(cfg.SeedTimeMin)*time.Minute
		if hitRatio || hitTime {
			e.mu.Lock()
			e.limited[ih] = true
			e.mu.Unlock()
			_ = e.Pause(ih)
		}
	}
}
