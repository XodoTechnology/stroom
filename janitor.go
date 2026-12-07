package main

import (
	"os"
	"path/filepath"
	"sync/atomic"
	"time"
)

// reconcileOrphanDirs removes job payload dirs under DownloadDir that no
// live job references. Job records can disappear (state reset, manual
// edits, crashes mid-remove) while their extracted files stay behind —
// this sweep is the only thing that catches them.
//
// It only scans parent dirs that live jobs actually use, plus the two
// engine base dirs (nzb/, torrents/), so unrelated directories sharing
// DownloadDir (backups, db volumes, user files) are never touched.
// Runs async at startup; a 1h mtime guard keeps it away from anything
// freshly written.
func (a *App) reconcileOrphanDirs() {
	live := map[string]struct{}{}
	parents := map[string]struct{}{}
	add := func(dir string) {
		if dir == "" {
			return
		}
		clean := filepath.Clean(dir)
		live[clean] = struct{}{}
		parents[filepath.Dir(clean)] = struct{}{}
	}
	for _, j := range a.NZB.List() {
		add(j.Dir)
	}
	for _, j := range a.Torrent.List() {
		add(j.Dir)
	}
	parents[filepath.Join(a.Config.DownloadDir, "nzb")] = struct{}{}
	parents[filepath.Join(a.Config.DownloadDir, "torrents")] = struct{}{}

	var removed atomic.Int64
	go func() {
		start := time.Now()
		for p := range parents {
			entries, err := os.ReadDir(p)
			if err != nil {
				continue
			}
			for _, e := range entries {
				if !e.IsDir() {
					continue
				}
				full := filepath.Join(p, e.Name())
				if _, ok := live[full]; ok {
					continue
				}
				if fi, err := e.Info(); err == nil && time.Since(fi.ModTime()) < time.Hour {
					continue
				}
				if err := os.RemoveAll(full); err == nil {
					removed.Add(1)
				}
			}
		}
		if n := removed.Load(); n > 0 {
			logOut("Reclaimed %d orphaned download dir(s) in %s", n, time.Since(start).Round(time.Second))
		}
	}()
}
