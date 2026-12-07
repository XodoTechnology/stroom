package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	nzbMaxAttempts    = 3
	nzbPartsDirName   = ".parts"
	nzbDefaultWorkers = 12
	// nzbAbortMinSample is the minimum attempted segments before the
	// missing-articles cutoff is evaluated (avoids early-fluke kills).
	nzbAbortMinSample = 64
)

// segTask is one article download unit.
type segTask struct {
	fileIdx int
	segPos  int
	seg     NZBSegment
}

// runningCount reports jobs with live worker runtimes.
func (e *NZBEngine) runningCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	n := 0
	for _, rt := range e.runtimes {
		select {
		case <-rt.done:
		default:
			n++
		}
	}
	return n
}

// maybeStart starts a job only if the active-job cap has room — extra
// jobs stay queued so concurrent worker counts stay bounded (each job
// spawns up to 64 workers; unbounded adds on a slow disk spawn thousands
// of write-blocked threads).
func (e *NZBEngine) maybeStart(j *NZBJob) {
	cfg := e.app.configSnapshot()
	if cfg.NZBPaused {
		return // global pause — job stays queued until resumed
	}
	max := cfg.NZBMaxActive
	if max == 0 {
		max = 6
	}
	if max > 0 && e.runningCount() >= max {
		j.mu.Lock()
		if j.Status == "downloading" {
			j.Status = "queued"
		}
		j.mu.Unlock()
		e.persistSoon()
		return
	}
	e.startJob(j)
}

// promoteLoop periodically retries queued jobs. Promotion is otherwise
// purely event-driven (job finalize/remove), so a missed trigger can
// strand the queue with free worker slots — observed as jobs sitting in
// 'queued' for hours while nothing downloads.
func (e *NZBEngine) promoteLoop() {
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-e.stop:
			return
		case <-t.C:
			e.promoteQueued()
		}
	}
}

// promoteQueued fills freed worker slots with the oldest queued jobs.
func (e *NZBEngine) promoteQueued() {
	cfg := e.app.configSnapshot()
	if cfg.NZBPaused {
		return
	}
	max := cfg.NZBMaxActive
	if max < 0 {
		return
	}
	if max == 0 {
		max = 6
	}
	for _, id := range e.orderSnapshot() {
		if e.runningCount() >= max {
			return
		}
		j := e.find(id)
		if j == nil {
			continue
		}
		// Skip jobs whose lock is busy rather than jamming promotion
		// behind them — a wedged job must not stall the whole queue.
		if !j.mu.TryLock() {
			continue
		}
		q := j.Status == "queued"
		j.mu.Unlock()
		if q {
			e.maybeStart(j)
		}
	}
}

// startJob launches the feeder + workers for a job.
func (e *NZBEngine) startJob(j *NZBJob) {
	srv := e.serverByID(j.ServerID)
	if srv == nil {
		j.mu.Lock()
		j.Status = "error"
		j.Error = "news server no longer configured"
		j.mu.Unlock()
		e.persistSoon()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	rt := &nzbRuntime{cancel: cancel, done: make(chan struct{})}

	e.mu.Lock()
	// Already running — never double-spawn worker armies. Stuck workers
	// can't observe cancel mid-write, so a second army would just pile
	// on top of the old one.
	if old := e.runtimes[j.ID]; old != nil {
		select {
		case <-old.done:
		default:
			e.mu.Unlock()
			return
		}
	}
	e.runtimes[j.ID] = rt
	e.mu.Unlock()

	j.mu.Lock()
	j.Status = "downloading"
	if j.StartedAt.IsZero() {
		j.StartedAt = time.Now()
	}
	fileCount := len(j.Files)
	j.mu.Unlock()
	// Pre-create parts dirs outside the lock — MkdirAll on a saturated
	// disk held j.mu for minutes and jammed promoteQueued/snapshots.
	for i := 0; i < fileCount; i++ {
		_ = ensureDir(e.partsDir(j, i))
	}

	workers := srv.Connections
	if workers <= 0 {
		workers = e.app.configSnapshot().NZBMaxConnections
	}
	if workers <= 0 {
		workers = nzbDefaultWorkers
	}
	workers = clampInt(workers, 1, 64)

	taskCh := make(chan segTask, workers*4)
	var wg sync.WaitGroup

	// Feeder: enumerate pending segments, honour ctx for pause.
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer close(taskCh)
		e.feedSegments(ctx, j, taskCh)
	}()

	// Workers.
	pool := e.poolFor(srv)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			e.segWorker(ctx, j, rt, pool, taskCh)
		}()
	}

	// Monitor: when all workers + assemblies exit, finalize status.
	go func() {
		wg.Wait()
		rt.asmWg.Wait()
		e.finalizeJob(j, rt)
	}()
}

// resumeJob restarts a paused/queued/failed job (clears failed segs).
func (e *NZBEngine) resumeJob(j *NZBJob) {
	// Stop any stale runtime first and wait for its workers to drain —
	// spawning a fresh army on top of write-blocked workers is how the
	// goroutine count explodes.
	e.mu.Lock()
	rt := e.runtimes[j.ID]
	e.mu.Unlock()
	if rt != nil {
		rt.cancel()
		<-rt.done
	}

	// Rebuild done-state from disk so missing parts get retried.
	e.rebuildDoneFromDisk(j)

	j.mu.Lock()
	// Clear failed marks so feeder retries them.
	for _, f := range j.Files {
		f.Failed = f.Failed[:0]
		if m := j.failedSet[f.Name]; m != nil {
			for k := range m {
				delete(m, k)
			}
		}
	}
	j.Error = ""
	j.Status = "queued"
	j.mu.Unlock()

	e.maybeStart(j)
}

// feedSegments pushes all pending segment tasks into ch until exhausted or ctx done.
// Never holds j.mu while sending (workers need it to commit).
func (e *NZBEngine) feedSegments(ctx context.Context, j *NZBJob, ch chan<- segTask) {
	for fi := range j.Files {
		f := j.Files[fi]
		for pos, seg := range f.SegList {
			if ctx.Err() != nil {
				return
			}
			j.mu.Lock()
			skip := f.Complete || j.doneSet[f.Name][seg.Number] || j.failedSet[f.Name][seg.Number]
			j.mu.Unlock()
			if skip {
				continue
			}
			select {
			case <-ctx.Done():
				return
			case ch <- segTask{fileIdx: fi, segPos: pos, seg: seg}:
			}
		}
	}
}

// segWorker pulls tasks and downloads them.
func (e *NZBEngine) segWorker(ctx context.Context, j *NZBJob, rt *nzbRuntime, pool *nntpPool, ch <-chan segTask) {
	for {
		select {
		case <-ctx.Done():
			return
		case t, ok := <-ch:
			if !ok {
				return
			}
			e.doSegment(ctx, j, rt, pool, t)
		}
	}
}

// doSegment fetches, decodes and stores one segment with retries.
func (e *NZBEngine) doSegment(ctx context.Context, j *NZBJob, rt *nzbRuntime, pool *nntpPool, t segTask) {
	f := j.Files[t.fileIdx]
	for attempt := 0; attempt < nzbMaxAttempts; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Duration(attempt) * 700 * time.Millisecond):
			}
		}
		data, err := e.fetchDecode(ctx, pool, t.seg.MessageID)
		if errors.Is(err, errNoSuchArticle) {
			// Primary provider lacks it — another backbone may carry it.
			data, err = e.fetchFallback(ctx, j.ServerID, t.seg.MessageID)
		}
		if err != nil {
			if errors.Is(err, errNoSuchArticle) {
				break // article missing on every provider; retrying won't help
			}
			continue
		}
		if len(data) == 0 {
			continue
		}
		// Commit bookkeeping, then hand the payload to the stream.
		j.mu.Lock()
		f.SegDone++
		f.DoneBytes += int64(len(data))
		j.DoneBytes += int64(len(data))
		j.doneSet[f.Name][t.seg.Number] = true
		asm := f.asmLock()
		j.mu.Unlock()

		asm.Lock()
		completed, cerr := e.streamCommit(j, t.fileIdx, t.segPos, data)
		asm.Unlock()
		if cerr != nil {
			j.mu.Lock()
			j.Error = fmt.Sprintf("stream %s: %v", f.Name, cerr)
			j.mu.Unlock()
			rt.cancel()
			return
		}
		if completed {
			// File finished — job done when every file is.
			j.mu.Lock()
			allDone := true
			for _, fj := range j.Files {
				if !fj.Complete {
					allDone = false
					break
				}
			}
			if allDone {
				j.Status = "done"
				j.FinishedAt = time.Now()
				if rt := e.runtimes[j.ID]; rt != nil {
					rt.cancel()
				}
			}
			j.mu.Unlock()
			e.persistSoon()
		}
		return
	}
	// Failed after retries — nothing was committed, just record it.
	// configSnapshot takes cfgMu — never under j.mu.
	abortPct := e.app.configSnapshot().NZBMissingAbortPct
	abort := false
	j.mu.Lock()
	if !j.failedSet[f.Name][t.seg.Number] {
		f.Failed = append(f.Failed, t.seg.Number)
		j.failedSet[f.Name][t.seg.Number] = true
	}
	// SABnzbd-style dead-post cutoff: if too many attempted articles are
	// missing on every provider, the rest of the post is almost certainly
	// gone too — stop hammering servers and fail the job now.
	if pct := abortPct; pct > 0 && !j.Aborted {
		var attempted, failed int
		for _, fj := range j.Files {
			attempted += fj.SegDone + len(fj.Failed)
			failed += len(fj.Failed)
		}
		if attempted >= nzbAbortMinSample && float64(failed)/float64(attempted) > pct {
			j.Aborted = true
			j.Error = fmt.Sprintf("aborted: %d of %d attempted articles missing (%.0f%% > %.0f%% cutoff)",
				failed, attempted, 100*float64(failed)/float64(attempted), 100*pct)
			abort = true
		}
	}
	j.mu.Unlock()
	if abort {
		rt.cancel()
	}
}

// fetchDecode gets article body and yEnc-decodes it.
func (e *NZBEngine) fetchDecode(ctx context.Context, pool *nntpPool, msgID string) ([]byte, error) {
	c, err := pool.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	body, err := c.fetchBody(msgID)
	bad := err != nil
	pool.Release(c, bad)
	if err != nil {
		return nil, err
	}
	res, derr := decodeYEnc(body)
	if derr != nil {
		return nil, derr
	}
	// Shared download limit: article payload bytes count against the same
	// bucket as BitTorrent traffic.
	if lim := e.app.downloadLimiter(); lim != nil {
		_ = lim.WaitN(ctx, max(len(res.Data), 1))
	}
	return res.Data, nil
}

// fetchFallback asks every other configured server for an article the
// primary reported missing (430). Returns the first hit. errNoSuchArticle
// means every reachable server said 430; a transient error is returned as-is
// so the caller retries rather than giving up on a temporarily-down server.
func (e *NZBEngine) fetchFallback(ctx context.Context, primaryID, msgID string) ([]byte, error) {
	var lastErr error
	sawMissing := false
	servers := e.app.servers()
	// Two passes: primaries first, BackupOnly (block/fill) accounts last so
	// metered bandwidth is only spent when no primary has the article.
	ordered := make([]NNTPServer, 0, len(servers))
	for _, s := range servers {
		if !s.BackupOnly {
			ordered = append(ordered, s)
		}
	}
	for _, s := range servers {
		if s.BackupOnly {
			ordered = append(ordered, s)
		}
	}
	for _, srv := range ordered {
		if srv.ID == primaryID {
			continue
		}
		data, err := e.fetchDecode(ctx, e.poolFor(&srv), msgID)
		if err == nil {
			return data, nil
		}
		if errors.Is(err, errNoSuchArticle) {
			sawMissing = true
		} else {
			lastErr = err
		}
	}
	// A reachable backbone confirming 430 settles it — the article is gone
	// there; unreachable servers (dead creds, timeouts) can't help anyway.
	if sawMissing {
		return nil, errNoSuchArticle
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, errNoSuchArticle
}

// partsDir returns the per-file parts directory.
func (e *NZBEngine) partsDir(j *NZBJob, fileIdx int) string {
	return filepath.Join(j.Dir, nzbPartsDirName, fmt.Sprintf("f%03d", fileIdx))
}

func (e *NZBEngine) partPath(j *NZBJob, fileIdx, segPos int) string {
	return filepath.Join(e.partsDir(j, fileIdx), fmt.Sprintf("seg-%06d", segPos))
}

// streamPath is the file's in-progress assembled output.
func (e *NZBEngine) streamPath(j *NZBJob, fileIdx int) string {
	return filepath.Join(j.Dir, j.Files[fileIdx].Name+".assembling")
}

// streamWrite appends data to the file's .assembling stream, opening it
// lazily. Caller must hold f.asmMu.
func (e *NZBEngine) streamWrite(j *NZBJob, fileIdx int, data []byte) error {
	f := j.Files[fileIdx]
	if f.asmW == nil {
		w, err := os.OpenFile(e.streamPath(j, fileIdx), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			return err
		}
		f.asmW = w
	}
	_, err := f.asmW.Write(data)
	return err
}

// freeBuf drops a file's RAM buffer and returns its bytes to the global
// budget. Caller must hold f.asmMu.
func (e *NZBEngine) freeBuf(j *NZBJob, fileIdx int) {
	f := j.Files[fileIdx]
	for pos, b := range f.buf {
		n := int64(len(b))
		delete(f.buf, pos)
		f.bufBytes -= n
		e.asmBufUsed.Add(-n)
	}
}

// streamDrain appends contiguous data — RAM buffer first, then spilled
// part files — while the cursor can advance. Caller must hold f.asmMu.
func (e *NZBEngine) streamDrain(j *NZBJob, fileIdx int) error {
	f := j.Files[fileIdx]
	for f.AsmPos < len(f.SegList) {
		pos := f.AsmPos
		if b, ok := f.buf[pos]; ok {
			if err := e.streamWrite(j, fileIdx, b); err != nil {
				return err
			}
			n := int64(len(b))
			delete(f.buf, pos)
			f.bufBytes -= n
			e.asmBufUsed.Add(-n)
			f.AsmBytes += n
			f.AsmPos++
			continue
		}
		pp := e.partPath(j, fileIdx, pos)
		d, err := os.ReadFile(pp)
		if err != nil {
			break
		}
		if err := e.streamWrite(j, fileIdx, d); err != nil {
			return err
		}
		_ = os.Remove(pp)
		f.AsmBytes += int64(len(d))
		f.AsmPos++
	}
	return nil
}

// streamCommit hands one decoded segment to the file's output stream.
// In-order data appends directly; stragglers buffer in RAM or spill to a
// part file, then any newly-contiguous run drains. This removes the old
// read-every-part-again assembly pass — each byte is written once.
// Caller must hold f.asmMu. Returns true when the file completed.
func (e *NZBEngine) streamCommit(j *NZBJob, fileIdx, segPos int, data []byte) (bool, error) {
	f := j.Files[fileIdx]
	if f.Complete || segPos < f.AsmPos {
		return false, nil
	}
	if segPos == f.AsmPos {
		if err := e.streamWrite(j, fileIdx, data); err != nil {
			return false, err
		}
		f.AsmBytes += int64(len(data))
		f.AsmPos++
	} else {
		n := int64(len(data))
		if f.bufBytes+n <= asmBufMaxFile && e.asmBufUsed.Load()+n <= asmBufMaxTotal {
			if f.buf == nil {
				f.buf = map[int][]byte{}
			}
			f.buf[segPos] = data
			f.bufBytes += n
			e.asmBufUsed.Add(n)
		} else {
			pp := e.partPath(j, fileIdx, segPos)
			if err := os.MkdirAll(filepath.Dir(pp), 0o755); err != nil {
				return false, err
			}
			if err := os.WriteFile(pp, data, 0o644); err != nil {
				return false, err
			}
		}
	}
	if err := e.streamDrain(j, fileIdx); err != nil {
		return false, err
	}
	if len(f.SegList) > 0 && f.AsmPos >= len(f.SegList) {
		if err := e.finishStream(j, fileIdx); err != nil {
			return false, err
		}
		return true, nil
	}
	return false, nil
}

// finishStream closes the stream and moves it to the final filename.
// Caller must hold f.asmMu.
func (e *NZBEngine) finishStream(j *NZBJob, fileIdx int) error {
	f := j.Files[fileIdx]
	if f.asmW != nil {
		_ = f.asmW.Close()
		f.asmW = nil
	}
	outPath := filepath.Join(j.Dir, f.Name)
	if err := os.Rename(e.streamPath(j, fileIdx), outPath); err != nil {
		return err
	}
	e.freeBuf(j, fileIdx)
	_ = os.RemoveAll(e.partsDir(j, fileIdx))
	j.mu.Lock()
	f.Complete = true
	j.mu.Unlock()
	return nil
}

// rebuildDoneFromDisk reconstructs doneSet/SegDone/DoneBytes from .parts files.
// Called on load and resume; parts on disk are the source of truth.
func (e *NZBEngine) rebuildDoneFromDisk(j *NZBJob) {
	// Snapshot what the scan needs under j.mu, then do the directory
	// walks unlocked — thousands of stats on a busy disk held j.mu for
	// minutes and stalled every snapshot/pause behind it.
	j.mu.Lock()
	type scanTarget struct {
		fi         int
		name       string
		dir        string
		segs       []NZBSegment
		asmPos     int
		asmBytes   int64
		streamPath string
	}
	var targets []scanTarget
	for fi, f := range j.Files {
		if f.Complete {
			continue
		}
		targets = append(targets, scanTarget{fi: fi, name: f.Name, dir: e.partsDir(j, fi),
			segs: f.SegList, asmPos: f.AsmPos, asmBytes: f.AsmBytes,
			streamPath: e.streamPath(j, fi)})
	}
	j.mu.Unlock()

	type scanResult struct {
		fi        int
		done      map[int]bool
		doneBytes int64
		streamBad bool
	}
	var results []scanResult
	for _, t := range targets {
		done := map[int]bool{}
		var doneBytes int64
		streamBad := false
		if t.asmPos == 0 {
			// A stream file without a cursor is stale — the legacy
			// assembler may have been killed mid-write. Remove it or the
			// stream would append onto garbage.
			if _, serr := os.Stat(t.streamPath); serr == nil {
				streamBad = true
			}
		}
		if t.asmPos > 0 {
			// Streamed prefix counts as done only if the stream file
			// validates; otherwise the file resets to part-state and its
			// segments are simply re-fetched.
			if st, serr := os.Stat(t.streamPath); serr == nil && st.Size() == t.asmBytes {
				for pos := 0; pos < t.asmPos && pos < len(t.segs); pos++ {
					done[t.segs[pos].Number] = true
				}
				doneBytes += t.asmBytes
			} else {
				streamBad = true
			}
		}
		if entries, err := os.ReadDir(t.dir); err == nil {
			for _, en := range entries {
				var pos int
				if _, err := fmt.Sscanf(en.Name(), "seg-%d", &pos); err != nil {
					continue
				}
				if pos < 0 || pos >= len(t.segs) {
					continue
				}
				seg := t.segs[pos]
				info, serr := en.Info()
				if serr != nil {
					continue
				}
				done[seg.Number] = true
				doneBytes += info.Size()
			}
		}
		results = append(results, scanResult{fi: t.fi, done: done, doneBytes: doneBytes, streamBad: streamBad})
	}

	var full []int
	j.mu.Lock()
	for _, r := range results {
		f := j.Files[r.fi]
		if f.Complete {
			continue // finished while we were scanning — leave its state
		}
		if r.streamBad {
			// Stream file missing/corrupt — drop the cursor; the file's
			// parts (if any) remain and its segments re-download.
			f.AsmPos = 0
			f.AsmBytes = 0
			_ = os.Remove(e.streamPath(j, r.fi))
		}
		j.doneSet[f.Name] = r.done
		f.SegDone = len(r.done)
		f.DoneBytes = r.doneBytes
		if !r.streamBad && len(r.done) == len(f.SegList) {
			full = append(full, r.fi)
		}
	}
	var total int64
	for _, f := range j.Files {
		total += f.DoneBytes
	}
	j.DoneBytes = total
	j.mu.Unlock()

	// Files that were already fully downloaded produce no worker tasks —
	// drain/finish their streams here or they'd stall until finalize.
	for _, fi := range full {
		f := j.Files[fi]
		j.mu.Lock()
		asm := f.asmLock()
		j.mu.Unlock()
		asm.Lock()
		if !f.Complete {
			if err := e.streamDrain(j, fi); err == nil && f.AsmPos >= len(f.SegList) {
				_ = e.finishStream(j, fi)
			}
		}
		asm.Unlock()
	}
}

// finalizeJob runs after feeder+workers exit; sets terminal status.
// When PAR2 recovery files are present (and the par2 binary exists), the job
// goes through "verifying" — par2 repairs missing/corrupt data, then the job
// resolves to done or error.
func (e *NZBEngine) finalizeJob(j *NZBJob, rt *nzbRuntime) {
	close(rt.done)
	j.mu.Lock()
	if j.Status == "done" || j.Status == "paused" {
		j.mu.Unlock()
		return
	}
	incomplete := false
	for _, f := range j.Files {
		if !f.Complete {
			incomplete = true
			break
		}
	}
	j.mu.Unlock()
	// par2 detection does ReadDir/LookPath — must run outside j.mu or a
	// slow scan on a saturated disk wedges every snapshot/save behind it.
	hasPar := par2ControlFile(j.Dir) != ""
	par2Ok := par2Available()
	j.mu.Lock()
	if j.Status == "done" || j.Status == "paused" {
		j.mu.Unlock()
		return
	}
	incomplete = false
	for _, f := range j.Files {
		if !f.Complete {
			incomplete = true
			break
		}
	}
	verify := false
	needUnpack := false
	switch {
	case j.Status == "paused":
		// keep paused state
	case j.Aborted:
		// Killed by missing-articles cutoff — the post is dead; repairing
		// tens of thousands of gaps via par2 is hopeless and slow.
		j.Status = "error"
	case !incomplete:
		// Every segment passed its yEnc CRC on download and assembly is
		// deterministic — a complete job is provably intact, so skip the
		// par2 verify pass entirely (it re-reads every byte for nothing).
		j.Status = "done"
		j.FinishedAt = time.Now()
		needUnpack = true
	case incomplete && hasPar && par2Ok:
		verify = true // repair missing segments from recovery blocks
		j.Status = "verifying"
	case incomplete && hasPar:
		j.Status = "error"
		j.Error = "repair needed but par2 not installed"
	default:
		j.Status = "error"
		if j.Error == "" {
			j.Error = "download incomplete"
		}
	}
	j.mu.Unlock()
	e.persistSoon()
	// Archive extraction runs outside the job lock — unrar on a multi-GB
	// payload can take minutes and must not stall the engine.
	if needUnpack {
		if msg := unpackIfNeeded(j.Dir); msg != "" {
			j.mu.Lock()
			j.Error = msg
			j.mu.Unlock()
			e.persistSoon()
		}
	}
	if verify {
		go e.repairWithPar(j)
	}
	go e.promoteQueued()
}

// repairWithPar runs par2 verify/repair in the job dir, then resolves the job.
func (e *NZBEngine) repairWithPar(j *NZBJob) {
	// par2 costs scale with job size (verify reads every byte) and repair
	// volume — hours on multi-GB packs. Per-segment yEnc CRC already
	// validated the downloaded data, so over-limit jobs skip par2:
	// complete jobs resolve done, gapped jobs fail fast for a re-search.
	cfg := e.app.configSnapshot()
	maxJob, maxMissing := cfg.Par2MaxJobMB<<20, cfg.Par2MaxMissingMB<<20
	if maxJob == 0 {
		maxJob = 4096 << 20
	}
	if maxMissing == 0 {
		maxMissing = 512 << 20
	}
	j.mu.Lock()
	missing := j.TotalBytes - j.DoneBytes
	oversize := (maxJob > 0 && j.TotalBytes > maxJob) ||
		(maxMissing > 0 && missing > maxMissing)
	if oversize {
		unpack := false
		var rmDirs []string
		if missing > 0 {
			j.Status = "error"
			j.Error = "repair needed but job exceeds par2 limits — failed for re-search"
		} else {
			for i := range j.Files {
				j.Files[i].Complete = true
				rmDirs = append(rmDirs, e.partsDir(j, i))
			}
			reconcileComplete(j)
			j.Status = "done"
			j.FinishedAt = time.Now()
			j.Error = ""
			unpack = true
		}
		j.mu.Unlock()
		for _, d := range rmDirs {
			_ = os.RemoveAll(d)
		}
		if unpack {
			if msg := unpackIfNeeded(j.Dir); msg != "" {
				j.mu.Lock()
				j.Error = msg
				j.mu.Unlock()
			}
		}
		e.persistSoon()
		return
	}
	j.mu.Unlock()
	// Bound concurrent assembleGapped/par2 — each repair rewrites and
	// re-reads whole payloads, so unbounded parallelism just thrashes
	// the spindle.
	e.repairSem <- struct{}{}
	defer func() { <-e.repairSem }()
	// The job may have been resumed while parked on the semaphore — its
	// missing segments are being re-fetched, so repairing now would be
	// wasted disk IO on data that's about to be replaced anyway.
	j.mu.Lock()
	stillVerifying := j.Status == "verifying"
	j.mu.Unlock()
	if !stillVerifying {
		return
	}
	// Materialize incomplete files with zero-filled gaps so par2 treats them
	// as damaged (repairable) rather than fully missing (not repairable
	// unless recovery data covers the whole file).
	for i := range j.Files {
		if !j.Files[i].Complete {
			if err := e.assembleGapped(j, i); err != nil {
				j.mu.Lock()
				j.Status = "error"
				j.Error = fmt.Sprintf("assemble %s: %v", j.Files[i].Name, err)
				j.mu.Unlock()
				e.persistSoon()
				return
			}
		}
	}
	ok, errStr := runPar2Repair(j.Dir)
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.Status != "verifying" {
		return // paused/removed meanwhile
	}
	if ok {
		var rmDirs []string
		for i := range j.Files {
			j.Files[i].Complete = true
			rmDirs = append(rmDirs, e.partsDir(j, i))
		}
		reconcileComplete(j)
		j.Status = "done"
		j.FinishedAt = time.Now()
		j.Error = ""
		j.mu.Unlock()
		for _, d := range rmDirs {
			_ = os.RemoveAll(d)
		}
		if msg := unpackIfNeeded(j.Dir); msg != "" {
			j.mu.Lock()
			j.Error = msg
			j.mu.Unlock()
		}
		j.mu.Lock()
	} else {
		j.Status = "error"
		j.Error = errStr
	}
	e.persistSoon()
}

// assembleGapped writes an incomplete file for par2 repair: present parts in
// order, missing segments zero-filled. Gap size = decoded size implied by the
// encoded/decoded ratio of present parts; the final segment's gap is clamped
// so the file lands exactly at TotalBytes.
// reconcileComplete syncs the display counters for completed files —
// repair/verify paths mark Complete wholesale (par2-verified bytes)
// without bumping SegDone, so progress would stick at ~90-97%.
// Caller must hold j.mu.
func reconcileComplete(j *NZBJob) {
	var done int64
	for _, f := range j.Files {
		if f.Complete {
			f.SegDone = f.Segments
			f.DoneBytes = f.TotalBytes
		}
		done += f.DoneBytes
	}
	j.DoneBytes = done
}

func (e *NZBEngine) assembleGapped(j *NZBJob, fileIdx int) error {
	f := j.Files[fileIdx]

	// Close the stream and flush RAM-buffered segments to parts so the
	// disk layout is uniform for the rest of the pass.
	j.mu.Lock()
	asm := f.asmLock()
	j.mu.Unlock()
	asm.Lock()
	if f.asmW != nil {
		_ = f.asmW.Close()
		f.asmW = nil
	}
	for pos, b := range f.buf {
		pp := e.partPath(j, fileIdx, pos)
		if os.MkdirAll(filepath.Dir(pp), 0o755) == nil {
			_ = os.WriteFile(pp, b, 0o644)
		}
		delete(f.buf, pos)
		f.bufBytes -= int64(len(b))
		e.asmBufUsed.Add(-int64(len(b)))
	}
	asm.Unlock()

	// The stream holds positions < AsmPos contiguously — continue it and
	// zero-fill gaps from there on.
	var encSum, decSum int64
	decSum += f.AsmBytes
	for pos, seg := range f.SegList {
		if pos < f.AsmPos {
			encSum += seg.Bytes
			continue
		}
		if st, err := os.Stat(e.partPath(j, fileIdx, pos)); err == nil {
			decSum += st.Size()
			encSum += seg.Bytes
		}
	}
	gapFor := func(seg NZBSegment, pos int, written int64) int64 {
		if pos == len(f.SegList)-1 && f.TotalBytes > written {
			return f.TotalBytes - written
		}
		if encSum > 0 && seg.Bytes > 0 {
			if g := seg.Bytes * decSum / encSum; g > 0 {
				return g
			}
		}
		if n := int64(len(f.SegList)); n > 0 && f.TotalBytes > 0 {
			return f.TotalBytes / n
		}
		return 0
	}

	tmpPath := e.streamPath(j, fileIdx)
	start := f.AsmPos
	out, err := os.OpenFile(tmpPath, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		// No stream file (e.g. reset on resume) — assemble from parts.
		start = 0
		out, err = os.Create(tmpPath)
		if err != nil {
			return err
		}
	}
	var written int64
	if st, serr := out.Stat(); serr == nil && start > 0 {
		written = st.Size()
	}
	zeros := make([]byte, 1<<20)
	fail := func(e2 error) error { out.Close(); return e2 }
	for pos := start; pos < len(f.SegList); pos++ {
		seg := f.SegList[pos]
		pp := e.partPath(j, fileIdx, pos)
		if pf, rerr := os.Open(pp); rerr == nil {
			n, werr := io.Copy(out, pf)
			pf.Close()
			if werr != nil {
				return fail(werr)
			}
			written += n
			continue
		}
		for gap := gapFor(seg, pos, written); gap > 0; {
			chunk := gap
			if chunk > int64(len(zeros)) {
				chunk = int64(len(zeros))
			}
			if _, werr := out.Write(zeros[:chunk]); werr != nil {
				return fail(werr)
			}
			gap -= chunk
			written += chunk
		}
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Rename(tmpPath, filepath.Join(j.Dir, f.Name))
}

// par2Available reports whether a par2cmdline binary is on PATH.
func par2Available() bool {
	_, err := exec.LookPath("par2")
	return err == nil
}

// par2ControlFile finds a .par2 control file (non-volume preferred) in dir.
func par2ControlFile(dir string) string {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	volume := ""
	for _, en := range ents {
		n := strings.ToLower(en.Name())
		if en.IsDir() || !strings.HasSuffix(n, ".par2") {
			continue
		}
		if !strings.Contains(n, ".vol") {
			return en.Name() // index/recovery control file
		}
		volume = en.Name()
	}
	return volume // only volume files found — still usable
}

// runPar2Repair executes `par2 repair` on the control file. par2 verifies
// first and only rebuilds what's missing/corrupt; exit 0 = complete set.
func runPar2Repair(dir string) (bool, string) {
	ctrl := par2ControlFile(dir)
	if ctrl == "" {
		return true, ""
	}
	// A hung par2 would hold the repair semaphore forever and starve every
	// queued repair — bound it.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "par2", "repair", "-q", "-q", ctrl)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if ctx.Err() == context.DeadlineExceeded {
		return false, "par2: timed out after 30m"
	}
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if len(msg) > 300 {
			msg = msg[len(msg)-300:]
		}
		if msg == "" {
			msg = err.Error()
		}
		return false, "par2: " + msg
	}
	return true, ""
}

var (
	_ = io.EOF
	_ = sort.Ints
	_ = sync.Once{}
)
