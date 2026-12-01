// Copyright 2026 SandrPod
// Background batch uploader.
//
// Responsibilities:
//   - Walk the audit directory in chronological order.
//   - For each file, scan from the last-saved offset, batch lines into
//     `Batch` payloads, POST to the configured URL, and only after a 2xx
//     response advance the persisted cursor.
//   - Handle transient HTTP failures with exponential backoff.
//   - Delete fully-uploaded rotated files (active.log is never deleted).
//
// The cursor (`audit.cursor` in the audit dir) tracks `(filename, offset)`.
// At-least-once delivery is the guarantee — the server MUST dedupe by
// EventID. Doing exactly-once would require either two-phase commit with
// the server or destructive read on the agent side, both of which are
// worse trade-offs than asking the server to dedupe.

package audit

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// UploaderOptions configures an Uploader. URL and Token are required;
// everything else has sensible defaults.
type UploaderOptions struct {
	// URL of the server endpoint. POSTs a Batch as JSON.
	URL string
	// Token is sent verbatim as `Authorization: Bearer <Token>`.
	Token string
	// TokenFn, when set, supplies the token per request instead of Token. An
	// agent whose credential is replaced at runtime (a join token exchanged for
	// a worker key after a delayed enrolment) passes this so uploads do not keep
	// presenting the retired one.
	TokenFn func() string
	// Recorder is the live audit recorder. Uploader reads its Dir() to
	// find files; it does not touch the recorder's open file directly.
	Recorder *Recorder
	// HTTPClient is used for POSTs. Defaults to a 10s-timeout client.
	HTTPClient *http.Client
	// Interval between scan cycles. Default 30s — frequent enough that
	// admins see new events promptly, sparse enough not to bother the
	// server when the agent is idle.
	Interval time.Duration
	// BatchSize is the maximum events per POST. Default 200 keeps each
	// request well under typical server body limits while amortizing
	// HTTP overhead.
	BatchSize int
	// MaxBackoff caps the retry interval after consecutive failures.
	MaxBackoff time.Duration
	// AgentVersion / SandboxName / HostOS / HostArch fill the matching
	// fields on each Event before upload, so the recorder doesn't have
	// to know anything about the agent's identity.
	AgentVersion string
	SandboxName  string
	HostOS       string
	HostArch     string
}

// Uploader runs the upload loop. Stop() blocks until the loop has flushed
// any in-flight batch.
type Uploader struct {
	opts UploaderOptions

	mu     sync.Mutex
	cursor cursorState

	stop    chan struct{}
	stopped chan struct{}
	started atomic.Bool
	stopOne sync.Once
}

// errNoCredential means the uploader has no credential to present yet.
var errNoCredential = errors.New("audit upload: no credential to present")

// cursorState lives in audit.cursor (JSON). One file at a time is "in
// progress"; once we drain it, we delete the rotated file (or, for
// active.log, advance offset and stay).
type cursorState struct {
	File   string `json:"file"`
	Offset int64  `json:"offset"`
}

// NewUploader constructs an Uploader. If URL is empty, or there is no
// credential at all (neither Token nor TokenFn), it returns nil: uploads are
// disabled and auditing still happens locally. This lets the agent main wire
// the uploader unconditionally and let configuration drive the behavior.
func NewUploader(opts UploaderOptions) (*Uploader, error) {
	if opts.URL == "" || (opts.Token == "" && opts.TokenFn == nil) {
		return nil, nil
	}
	if opts.Recorder == nil {
		return nil, fmt.Errorf("audit.NewUploader: Recorder is required")
	}
	if opts.HTTPClient == nil {
		opts.HTTPClient = &http.Client{Timeout: 10 * time.Second}
	}
	if opts.Interval == 0 {
		opts.Interval = 30 * time.Second
	}
	if opts.BatchSize == 0 {
		opts.BatchSize = 200
	}
	if opts.MaxBackoff == 0 {
		opts.MaxBackoff = 10 * time.Minute
	}
	u := &Uploader{
		opts:    opts,
		stop:    make(chan struct{}),
		stopped: make(chan struct{}),
	}
	if err := u.loadCursor(); err != nil {
		return nil, err
	}
	return u, nil
}

// Start begins the background loop. Returns immediately; a second call is a
// no-op.
func (u *Uploader) Start(ctx context.Context) {
	if u.started.CompareAndSwap(false, true) {
		go u.run(ctx)
	}
}

// Stop signals the loop to halt and waits for it to drain. Safe to call twice,
// and safe before Start — it used to panic on the second call (double close)
// and block forever when the loop had never been started.
func (u *Uploader) Stop() {
	u.stopOne.Do(func() { close(u.stop) })
	if u.started.Load() {
		<-u.stopped
	}
}

func (u *Uploader) run(ctx context.Context) {
	defer close(u.stopped)
	// Two different waits: the normal poll interval, and an error backoff that
	// starts at a second and doubles. Using one variable made the first error
	// after a successful cycle wait 2×Interval (30s → 60s) instead of retrying
	// promptly.
	backoff := time.Second
	for {
		// One scan cycle: drain everything we can from the audit dir.
		err := u.cycle(ctx)
		wait := u.opts.Interval
		if err != nil {
			// Surface but do not crash; transient net failures are normal.
			fmt.Fprintf(os.Stderr, "audit upload cycle error: %v (next retry in %s)\n", err, backoff)
			wait = backoff
			backoff *= 2
			if backoff > u.opts.MaxBackoff {
				backoff = u.opts.MaxBackoff
			}
		} else {
			backoff = time.Second // next failure starts its retry promptly again
		}

		select {
		case <-ctx.Done():
			return
		case <-u.stop:
			return
		case <-time.After(wait):
		}
	}
}

// cycle drains pending events and posts batches until either the server
// rejects, no more events are available, or the deadline lapses.
func (u *Uploader) cycle(ctx context.Context) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-u.stop:
			return nil
		default:
		}

		batch, target, endOffset, fileToFinish, err := u.nextBatch()
		if err != nil {
			return err
		}
		if len(batch.Events) == 0 {
			if fileToFinish == "" {
				return nil
			}
			// A fully-read rotated file with nothing to send — empty, or every
			// line corrupt — still has to be removed. Returning here left it as
			// pendingFiles()[0] forever: every later file, active.log included,
			// stopped being uploaded. Continue the loop so the next file is
			// processed in this same cycle.
			if err := os.Remove(fileToFinish); err != nil && !os.IsNotExist(err) {
				fmt.Fprintf(os.Stderr, "audit upload: remove drained empty file %s: %v\n", fileToFinish, err)
				return nil // do not spin on a file we cannot remove
			}
			u.mu.Lock()
			u.cursor = cursorState{}
			u.mu.Unlock()
			if err := u.saveCursor(); err != nil {
				fmt.Fprintf(os.Stderr, "audit upload: reset cursor after %s: %v\n", fileToFinish, err)
			}
			continue
		}

		if err := u.post(ctx, batch); err != nil {
			// Cursor was NOT advanced past this batch (nextBatch is read-only
			// w.r.t. the committed offset), so a later retry re-reads and
			// re-sends it — preserving the at-least-once contract. Advancing
			// before the POST succeeded would silently drop the batch.
			return err
		}
		// Commit the offset only now that the batch is durably delivered.
		u.mu.Lock()
		u.cursor = cursorState{File: target, Offset: endOffset}
		u.mu.Unlock()
		if err := u.saveCursor(); err != nil {
			return fmt.Errorf("save cursor after upload: %w", err)
		}
		if fileToFinish != "" {
			// Rotated file fully drained — delete it so the dir doesn't grow.
			// A failed remove only leaks disk (no data loss); log so an
			// operator can notice a growing audit dir.
			if err := os.Remove(fileToFinish); err != nil && !os.IsNotExist(err) {
				fmt.Fprintf(os.Stderr, "audit upload: remove drained file %s: %v\n", fileToFinish, err)
			}
			u.mu.Lock()
			u.cursor = cursorState{}
			u.mu.Unlock()
			// A failed cursor reset means the next run may re-upload this
			// file's events (delivery is at-least-once, so dupes are safe),
			// but it should not pass silently.
			if err := u.saveCursor(); err != nil {
				fmt.Fprintf(os.Stderr, "audit upload: reset cursor after %s: %v\n", fileToFinish, err)
			}
		}
	}
}

// nextBatch reads up to BatchSize events from the next pending file WITHOUT
// mutating the committed cursor offset. It returns the batch, the target file,
// the offset the cursor should advance to ONCE the batch is delivered, the path
// of a fully-drained rotated file to delete (if any), and any error. The caller
// (cycle) commits endOffset only after a successful POST, so a failed upload is
// re-read and re-sent rather than silently skipped.
func (u *Uploader) nextBatch() (batch Batch, target string, endOffset int64, fileToFinish string, err error) {
	files, err := u.pendingFiles()
	if err != nil {
		return Batch{}, "", 0, "", err
	}
	if len(files) == 0 {
		return Batch{Version: CurrentBatchVersion}, "", 0, "", nil
	}

	target = files[0]
	u.mu.Lock()
	if u.cursor.File != target {
		u.cursor = cursorState{File: target, Offset: 0}
	}
	startOffset := u.cursor.Offset
	u.mu.Unlock()

	f, err := os.Open(target)
	if err != nil {
		return Batch{}, "", 0, "", fmt.Errorf("open %s: %w", target, err)
	}
	defer f.Close()

	// A file that shrank below the committed offset was rotated and recreated
	// (or truncated in place). Seeking past the end would silently sit there
	// and lose every event written before the file grew past the old offset;
	// re-read from the start instead. Delivery is at-least-once and the server
	// dedupes by EventID.
	if stat, serr := f.Stat(); serr == nil && startOffset > stat.Size() {
		startOffset = 0
		u.mu.Lock()
		u.cursor = cursorState{File: target, Offset: 0}
		u.mu.Unlock()
	}

	if _, err := f.Seek(startOffset, io.SeekStart); err != nil {
		return Batch{}, "", 0, "", fmt.Errorf("seek: %w", err)
	}

	batch = Batch{Version: CurrentBatchVersion}
	reader := newLineReader(f)
	// A rotated file is closed and will never gain another byte, so a trailing
	// partial line is final and must be consumed. On active.log the same bytes
	// may still be mid-write, so they are left for the next cycle.
	reader.final = isRotated(filepath.Base(target))
	for len(batch.Events) < u.opts.BatchSize {
		line, advance, err := reader.next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return Batch{}, "", 0, "", err
		}
		var ev Event
		if err := json.Unmarshal(line, &ev); err != nil {
			// Skip but advance — a corrupted line shouldn't wedge upload.
			startOffset += int64(advance)
			continue
		}
		// Enrich at upload time so the recorder layer stays identity-free.
		if ev.AgentVersion == "" {
			ev.AgentVersion = u.opts.AgentVersion
		}
		if ev.SandboxName == "" {
			ev.SandboxName = u.opts.SandboxName
		}
		if ev.HostOS == "" {
			ev.HostOS = u.opts.HostOS
		}
		if ev.HostArch == "" {
			ev.HostArch = u.opts.HostArch
		}
		batch.Events = append(batch.Events, ev)
		startOffset += int64(advance)
	}

	// startOffset is the offset the caller should commit AFTER a successful
	// POST — we deliberately do not touch u.cursor here.
	endOffset = startOffset

	// If we finished a rotated file completely, mark it for deletion.
	if isRotated(filepath.Base(target)) {
		stat, statErr := os.Stat(target)
		if statErr == nil && startOffset >= stat.Size() {
			return batch, target, endOffset, target, nil
		}
	}
	return batch, target, endOffset, "", nil
}

// post serializes the batch and POSTs it to the configured URL with bearer auth.
func (u *Uploader) post(ctx context.Context, batch Batch) error {
	if len(batch.Events) == 0 {
		return nil
	}
	body, err := json.Marshal(batch)
	if err != nil {
		return fmt.Errorf("marshal batch: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.opts.URL, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	tok := u.opts.Token
	if u.opts.TokenFn != nil {
		tok = u.opts.TokenFn()
	}
	if tok == "" {
		// TokenFn is how an agent whose credential is replaced at runtime
		// supplies it; before that replacement there is nothing to present.
		// Sending "Bearer " would only make the server log a malformed request
		// (and could lock the address under an auth-failure limit).
		return errNoCredential
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("X-Sandrpod-Agent-Version", u.opts.AgentVersion)
	req.Header.Set("X-Sandrpod-Sandbox-Name", u.opts.SandboxName)

	resp, err := u.opts.HTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		// Drain so the connection can be reused.
		_, _ = io.Copy(io.Discard, resp.Body)
		return fmt.Errorf("server returned %d", resp.StatusCode)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	return nil
}

// pendingFiles returns rotated files first (oldest → newest) followed by
// the active log if it has unread bytes. Sorted so we always upload in the
// order events occurred.
func (u *Uploader) pendingFiles() ([]string, error) {
	dir := u.opts.Recorder.Dir()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read audit dir: %w", err)
	}
	var rotated []string
	hasActive := false
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if name == "active.log" {
			hasActive = true
			continue
		}
		if isRotated(name) {
			rotated = append(rotated, filepath.Join(dir, name))
		}
	}
	sort.Strings(rotated)
	if hasActive {
		rotated = append(rotated, filepath.Join(dir, "active.log"))
	}
	return rotated, nil
}

func isRotated(name string) bool {
	return strings.HasPrefix(name, "audit-") && strings.HasSuffix(name, ".log")
}

// loadCursor / saveCursor persist (file, offset) so a restart resumes from
// where we left off rather than re-uploading from the beginning of every
// rotated log.
func (u *Uploader) loadCursor() error {
	path := filepath.Join(u.opts.Recorder.Dir(), "audit.cursor")
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("read cursor: %w", err)
	}
	var c cursorState
	if err := json.Unmarshal(data, &c); err != nil {
		// Cursor corruption shouldn't bring down audit — log and continue
		// from zero, accepting that we'll re-upload some events. Server
		// dedup is the safety net.
		return nil
	}
	u.mu.Lock()
	u.cursor = c
	u.mu.Unlock()
	return nil
}

func (u *Uploader) saveCursor() error {
	u.mu.Lock()
	c := u.cursor
	u.mu.Unlock()

	path := filepath.Join(u.opts.Recorder.Dir(), "audit.cursor")
	tmp := path + ".tmp"
	data, _ := json.Marshal(c)
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// lineReader returns NDJSON lines plus the byte advance (including the
// trailing newline) so callers can update a file offset.
//
// It reads through a bufio.Reader with a fixed buffer: the previous version
// allocated a fresh 4 KiB chunk per line and appended without limit, so one
// corrupt line could grow the buffer until the process died.
type lineReader struct {
	br    *bufio.Reader
	final bool // the file is closed and will never grow (rotated)
}

// maxAuditLine bounds one event line. An event is a few hundred bytes; a
// megabyte is already far past "corrupt".
const maxAuditLine = 1 << 20

func newLineReader(r io.Reader) *lineReader {
	return &lineReader{br: bufio.NewReaderSize(r, 64<<10)}
}

// next reads up to and including the next \n. Returns the line WITHOUT the
// trailing newline, the number of bytes consumed (line + newline), and any
// error.
//
// EOF on a partial line returns io.EOF and no advance — partial writes happen
// during rotation and for the active file we would rather wait for the next
// cycle than upload a truncated event. For a rotated file the partial line is
// final (nothing will ever complete it), so it is returned and consumed;
// otherwise the file could never be drained and every later file would stall
// behind it.
func (l *lineReader) next() ([]byte, int, error) {
	line, err := l.br.ReadSlice('\n')
	if err == bufio.ErrBufferFull {
		// Oversized line: discard the rest of it and report a line with no
		// content, which the caller skips (unmarshal fails) and advances past.
		consumed := len(line)
		// Bounded discard: a line that never ends must not keep this call
		// reading forever. Stopping mid-line is safe — the caller advances past
		// these bytes and the remainder is discarded the same way next time.
		for consumed < maxAuditLine {
			more, e := l.br.ReadSlice('\n')
			consumed += len(more)
			if e == bufio.ErrBufferFull {
				continue
			}
			if e != nil {
				if e == io.EOF && l.final {
					// The oversized line is the last thing in a closed file and
					// has no newline. It is discarded like the rest of an
					// oversized line, but the bytes must still count as consumed:
					// returning 0 advance left startOffset short of the file's
					// size, so the file was never drained or removed and every
					// later file stalled behind it.
					break
				}
				return nil, 0, e
			}
			break
		}
		return nil, consumed, nil
	}
	if err == io.EOF {
		if l.final && len(line) > 0 {
			return line, len(line), nil
		}
		return nil, 0, err
	}
	if err != nil {
		return nil, 0, err
	}
	return line[:len(line)-1], len(line), nil
}
