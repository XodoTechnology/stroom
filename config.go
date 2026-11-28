package main

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"golang.org/x/time/rate"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
)

// NNTPServer describes a Usenet news server used for NZB downloads.
type NNTPServer struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Host     string `json:"host"`
	Port     int    `json:"port"`
	TLS      bool   `json:"tls"`
	Username string `json:"username,omitempty"`
	Password string `json:"password,omitempty"`
	// Max simultaneous connections to this server.
	Connections int `json:"connections"`
	// BackupOnly (block/fill account): only tried for missing articles after
	// all primary servers, never picked as default server.
	BackupOnly bool `json:"backupOnly,omitempty"`
}

func (s NNTPServer) Addr() string {
	return net.JoinHostPort(s.Host, fmt.Sprint(s.Port))
}

// Config is the user-editable configuration, persisted to config.json.
type Config struct {
	// Address the web UI + API listens on.
	ListenAddr string `json:"listenAddr"`
	// Optional token required to use the UI/API (empty = no auth).
	UIToken string `json:"uiToken,omitempty"`
	// Base directory for all downloads (torrents + NZB output).
	DownloadDir string `json:"downloadDir"`
	// BitTorrent listen port. 0 = random.
	BTListenPort int `json:"btListenPort"`
	// Enable DHT.
	EnableDHT bool `json:"enableDHT"`
	// Enable UPnP/NAT-PMP port forwarding.
	EnableUPnP bool `json:"enableUpnp"`
	// Enable peer exchange.
	EnablePEX bool `json:"enablePex"`
	// Global rate limits in bytes/sec. 0 = unlimited.
	DownloadLimit int64 `json:"downloadLimit"`
	UploadLimit   int64 `json:"uploadLimit"`
	// Default NZB worker connections per server.
	NZBMaxConnections int `json:"nzbMaxConnections"`
	// NZBMaxActive caps how many NZB jobs download concurrently — extra
	// jobs stay queued and promote as slots free. Each active job spawns
	// up to NZBMaxConnections workers, so unbounded job counts explode
	// the thread count on slow disks. 0 = default (6), negative = unlimited.
	NZBMaxActive int `json:"nzbMaxActive,omitempty"`
	// Abort an NZB job early when this fraction of attempted segments is
	// missing on every provider (SABnzbd-style dead-post cutoff). A small
	// minimum sample applies so early flukes don't kill recoverable posts.
	// 0 disables.
	NZBMissingAbortPct float64 `json:"nzbMissingAbortPct"`
	// PAR2 verify/repair limits — par2 on multi-GB jobs costs hours of
	// disk I/O (verify reads every byte; repairs are worse). Per-segment
	// yEnc CRC already validates downloaded data, so large jobs skip par2
	// entirely: fully-downloaded jobs resolve done, jobs with missing
	// data fail fast so the caller can pick another release.
	// Par2MaxJobMB caps the job size eligible for par2 (0 = use default).
	// Par2MaxMissingMB caps missing bytes eligible for repair (0 = default).
	// Negative value on either disables that limit.
	Par2MaxJobMB     int64 `json:"par2MaxJobMB,omitempty"`
	Par2MaxMissingMB int64 `json:"par2MaxMissingMB,omitempty"`
	// TorrentMaxActive caps how many torrents may be actively downloading
	// or resolving metadata at once — completed/seeding ones don't count.
	// Stalled actives are parked and rotated back in after a cooldown.
	// 0 = default (10), negative = disable the queue.
	TorrentMaxActive int `json:"torrentMaxActive,omitempty"`
	// Global pause gates — stop new work starting while in-flight jobs
	// finish into the done pile (lets importers drain it). Persisted so
	// a pause survives restart.
	NZBPaused     bool `json:"nzbPaused,omitempty"`
	TorrentPaused bool `json:"torrentPaused,omitempty"`
	// SeedRatioLimit pauses seeding torrents at this share ratio (0 = seed forever).
	SeedRatioLimit float64 `json:"seedRatio,omitempty"`
	// SeedTimeMin pauses seeding after this many minutes (0 = no limit).
	SeedTimeMin int `json:"seedTime,omitempty"`
	// News servers for NZB downloads.
	NNTPServers []NNTPServer `json:"nntpServers"`
	// Watch folder: auto-add .torrent/.nzb files dropped here.
	WatchDir string `json:"watchDir,omitempty"`
	// Disable the web UI: the app then only serves the API on an
	// ephemeral loopback port for the native window (no browser UI).
	DisableWebUI bool `json:"disableWebUI,omitempty"`
	// Last time an update check ran (RFC3339), for daily throttling.
	LastUpdateCheck string `json:"lastUpdateCheck,omitempty"`
}

func DefaultConfig() Config {
	home, _ := os.UserHomeDir()
	if home == "" {
		home = "."
	}
	return Config{
		ListenAddr:         "127.0.0.1:8080",
		DownloadDir:        filepath.Join(home, "Downloads", "Stroom"),
		BTListenPort:       6881,
		EnableDHT:          true,
		EnableUPnP:         true,
		EnablePEX:          true,
		NZBMaxConnections:  12,
		NZBMissingAbortPct: 0.20,
		Par2MaxJobMB:       4096,
		Par2MaxMissingMB:   512,
	}
}

// resolveDataDir picks the data directory: flag > STROOM_DATA > ~/.stroom
func resolveDataDir(flag string) string {
	if flag != "" {
		return flag
	}
	if v := os.Getenv("STROOM_DATA"); v != "" {
		return v
	}
	home, _ := os.UserHomeDir()
	if home == "" {
		home = "."
	}
	return filepath.Join(home, ".stroom")
}

// App bundles runtime state for one running instance.
type App struct {
	DataDir string
	Config  Config
	Torrent *TorrentEngine
	NZB     *NZBEngine
	GUI     bool
	version string
	cfgMu   sync.RWMutex  // guards Config fields read on hot paths
	dlLim   *rate.Limiter // shared by BitTorrent + NNTP download paths
	updMu   sync.Mutex    // guards upd
	upd     *updateInfo   // cached update check result
}

// downloadLimiter returns the shared download token bucket (rate.Inf until
// SetDownloadLimit applies a real cap). NZB + torrent engines share it so a
// single DownloadLimit governs combined bandwidth.
func (a *App) downloadLimiter() *rate.Limiter {
	a.cfgMu.Lock()
	defer a.cfgMu.Unlock()
	if a.dlLim == nil {
		l := rate.Inf
		if a.Config.DownloadLimit > 0 {
			l = rate.Limit(a.Config.DownloadLimit)
		}
		a.dlLim = rate.NewLimiter(l, 4<<20)
	}
	return a.dlLim
}

// uiToken returns the configured UI token (lock-safe).
func (a *App) uiToken() string {
	a.cfgMu.RLock()
	defer a.cfgMu.RUnlock()
	return a.Config.UIToken
}

// watchDir returns the configured watch folder (lock-safe).
func (a *App) watchDir() string {
	a.cfgMu.RLock()
	defer a.cfgMu.RUnlock()
	return a.Config.WatchDir
}

// downloadDir returns the configured download dir (lock-safe).
func (a *App) downloadDir() string {
	a.cfgMu.RLock()
	defer a.cfgMu.RUnlock()
	return a.Config.DownloadDir
}

// servers returns a copy of the NNTP server list (lock-safe).
func (a *App) servers() []NNTPServer {
	a.cfgMu.RLock()
	defer a.cfgMu.RUnlock()
	out := make([]NNTPServer, len(a.Config.NNTPServers))
	copy(out, a.Config.NNTPServers)
	return out
}

// configSnapshot returns a shallow copy of Config for read-only display.
// Slice fields must be cloned separately via servers().
func (a *App) configSnapshot() Config {
	a.cfgMu.RLock()
	defer a.cfgMu.RUnlock()
	return a.Config
}

// lockConfig exposes the config mutex for handlers that mutate+save atomically.
func (a *App) lockConfig()   { a.cfgMu.Lock() }
func (a *App) unlockConfig() { a.cfgMu.Unlock() }

func loadConfig(dataDir string) (Config, error) {
	cfg := DefaultConfig()
	path := filepath.Join(dataDir, "config.json")
	b, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return cfg, nil
		}
		return cfg, err
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		return cfg, fmt.Errorf("parsing %s: %w", path, err)
	}
	return cfg, nil
}

func (a *App) saveConfig() error {
	// Snapshot under RLock — callers must not hold cfgMu across the
	// disk write (a stalled write would block every configSnapshot).
	a.cfgMu.RLock()
	b, err := json.MarshalIndent(a.Config, "", "  ")
	a.cfgMu.RUnlock()
	if err != nil {
		return err
	}
	path := filepath.Join(a.DataDir, "config.json")
	return writeFileAtomic(path, b, 0o600)
}

func (a *App) saveState() error {
	if a.Torrent != nil {
		if err := a.Torrent.Save(); err != nil {
			return err
		}
	}
	if a.NZB != nil {
		return a.NZB.Save()
	}
	return nil
}

var platformName = runtime.GOOS + "/" + runtime.GOARCH

func ensureDir(p string) error { return os.MkdirAll(p, 0o755) }

// sanitizeName makes a string safe for use as a single path component.
func sanitizeName(s string) string {
	out := make([]rune, 0, len(s))
	for _, r := range s {
		switch {
		case r == '/' || r == '\\' || r == 0:
			out = append(out, '_')
		case r < 32:
			// drop control chars
		default:
			out = append(out, r)
		}
	}
	res := string(out)
	if len(res) > 120 {
		res = res[:120]
	}
	res = filepath.Clean(res)
	if res == "." || res == ".." || res == "" {
		res = "unnamed"
	}
	return res
}

func shortHash(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for x := n / unit; x >= unit; x /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

var errNotFound = errors.New("not found")

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	return writeFileAtomicBak(path, data, perm, 0)
}

func writeFileAtomicBak(path string, data []byte, perm os.FileMode, bakMinAge time.Duration) error {
	// Unique tmp name — two concurrent writers sharing one .tmp interleave
	// their writes and rename garbage into place (this corrupted the 245MB
	// nzb-state). Unique names make every rename a complete, coherent file.
	tmp := fmt.Sprintf("%s.tmp.%d.%d", path, os.Getpid(), time.Now().UnixNano())
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	// fsync on the multi-hundred-MB state saves stalls every writer behind
	// the journal commit; the .bak swap below is the crash-recovery path
	// anyway, so big saves rely on rename atomicity + writeback.
	if len(data) <= 4<<20 {
		_ = f.Sync()
	}
	if err := f.Close(); err != nil {
		return err
	}
	// Rotate the previous live file into .bak with a rename (zero-copy —
	// the old read+rewrite of a >100MB state was a major IO cost), so the
	// recovery file is always the previous generation. bakMinAge is kept
	// for API compatibility but no longer throttles: renames are free.
	bakPath := path + ".bak"
	if bakMinAge > 0 {
		if st, serr := os.Stat(bakPath); serr == nil && time.Since(st.ModTime()) < bakMinAge {
			return os.Rename(tmp, path)
		}
	}
	_ = os.Remove(bakPath)
	_ = os.Rename(path, bakPath)
	return os.Rename(tmp, path)
}

// maybeGunzip transparently decompresses gzip'd state payloads.
func maybeGunzip(b []byte) []byte {
	if len(b) < 2 || b[0] != 0x1f || b[1] != 0x8b {
		return b
	}
	zr, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		return b
	}
	out, err := io.ReadAll(zr)
	if err != nil {
		return b
	}
	return out
}

func readJSON(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	b = maybeGunzip(b)
	if err := json.Unmarshal(b, v); err != nil {
		// Main file unreadable — try the .bak kept by writeFileAtomic before
		// giving up. A killed mid-write restart should recover the queue,
		// not drop it.
		if bb, berr := os.ReadFile(path + ".bak"); berr == nil {
			bb = maybeGunzip(bb)
			if uerr := json.Unmarshal(bb, v); uerr == nil {
				slog.Warn("state file corrupt — recovered from .bak",
					"path", path, "err", err)
				_ = os.Rename(path, path+".corrupt")
				_ = os.WriteFile(path, bb, 0o600)
				return nil
			}
		}
		// Preserve it for forensics and continue with empty state.
		slog.Warn("state file corrupt, starting empty",
			"path", path, "err", err)
		_ = os.Rename(path, path+".corrupt")
		return nil
	}
	return nil
}

func writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(path, b, 0o600)
}

// writeStateJSON persists engine state files: compact JSON, gzip above a
// size threshold, and throttled .bak refreshes. Segment maps make these
// files huge — at 645MB indented, each save plus .bak copy was ~1.9GB of
// IO and the single largest writer on the box.
func writeStateJSON(path string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if len(b) > 256*1024 {
		var buf bytes.Buffer
		if zw, zerr := gzip.NewWriterLevel(&buf, gzip.BestSpeed); zerr == nil {
			if _, werr := zw.Write(b); werr == nil && zw.Close() == nil {
				b = buf.Bytes()
			}
		}
	}
	return writeFileAtomicBak(path, b, 0o600, 300*time.Second)
}

// idGen produces short unique job ids.
type idGen struct{ n atomic.Int64 }

func (g *idGen) next(prefix string) string {
	return fmt.Sprintf("%s-%d-%d", prefix, os.Getpid(), g.n.Add(1))
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func ptr[T any](v T) *T { return &v }

func deref[T any](p *T, def T) T {
	if p == nil {
		return def
	}
	return *p
}
