// Package workerpool runs CPU-bound requests in child processes of the
// current executable.
//
// go-googlesql has one parser per process and serializes every call into it,
// so a batch tool that parses many files uses one core for parsing however
// many it has. A Pool starts up to Max copies of the running executable in
// worker mode, each with its own parser, and hands each request to an idle
// one. A pool made with NewWithLocal also counts this process's own parser as
// a slot and prefers it while it is idle. Workers start only when a request
// finds no slot idle, so a run that never has two requests in flight never
// starts one.
//
// A worker is the same binary started with EnvRole set to a role name. Its
// main function calls Role and, when it is set, Serve with the handler for
// that role instead of running the command. Requests and responses are opaque
// byte frames; the caller defines their encoding.
package workerpool

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
)

// EnvRole names the environment variable that starts a process as a worker
// for the role it holds.
const EnvRole = "BQLANG_WORKER_ROLE"

// maxFrame bounds one request or response, so a corrupt length prefix cannot
// make either side allocate without limit.
const maxFrame = 64 << 20

// ErrUnavailable reports that no worker could be started; the caller should
// do the work in-process.
var ErrUnavailable = errors.New("workerpool: no worker available")

// Role reports the worker role this process was started for, or "" for a
// normal run.
func Role() string {
	return os.Getenv(EnvRole)
}

// Pool hands requests to worker processes, starting them on demand.
type Pool struct {
	role string
	max  int
	exe  string
	env  []string

	// local, when set, handles requests in this process through localW,
	// a slot that is never started or stopped.
	local     func(ctx context.Context, req []byte) []byte
	localW    *worker
	localIdle bool

	mu      sync.Mutex
	idle    []*worker
	live    int
	started int
	waiters []chan *worker
	closed  bool
	broken  bool
	spawns  sync.WaitGroup
}

// New returns a pool of at most maxWorkers workers for role. With
// maxWorkers < 1 the pool never starts a worker and every Call returns
// ErrUnavailable.
func New(role string, maxWorkers int) *Pool {
	exe, err := os.Executable()

	return &Pool{role: role, max: maxWorkers, exe: exe, broken: err != nil}
}

// NewWithLocal returns a pool whose first slot is local, a handler run in
// this process, plus at most maxWorkers workers. Callers waiting for a slot take
// whichever frees first, local or worker, so the process's own parser stays
// busy alongside the workers.
func NewWithLocal(role string, maxWorkers int, local func(req []byte) []byte) *Pool {
	return NewWithLocalContext(role, maxWorkers, func(_ context.Context, req []byte) []byte {
		return local(req)
	})
}

// NewWithLocalContext is like NewWithLocal but passes the caller's context
// into the in-process local handler.
func NewWithLocalContext(role string, maxWorkers int, local func(ctx context.Context, req []byte) []byte) *Pool {
	p := New(role, maxWorkers)
	p.local = local
	p.localW = &worker{local: true}
	p.localIdle = true

	return p
}

// WithEnv adds key=value entries to the environment of the workers the pool
// starts, for example the arguments a worker needs to rebuild its caller's
// state. Call it before the first Call.
func (p *Pool) WithEnv(kv ...string) *Pool {
	p.env = append(p.env, kv...)

	return p
}

// Started reports how many workers the pool has started.
func (p *Pool) Started() int {
	p.mu.Lock()
	defer p.mu.Unlock()

	return p.started
}

// Call sends req to a worker and returns its response. It returns
// ErrUnavailable when no worker can be started, and any other error when the
// worker failed mid-request; in both cases the caller can redo the work
// in-process.
func (p *Pool) Call(ctx context.Context, req []byte) ([]byte, error) {
	w, err := p.acquire(ctx)
	if err != nil {
		return nil, err
	}

	if w.local {
		resp := p.local(ctx, req)
		p.release(w)

		return resp, nil
	}

	cancelDone := make(chan struct{})
	stopCancel := context.AfterFunc(ctx, func() {
		defer close(cancelDone)
		_ = w.in.Close()

		if w.cmd != nil && w.cmd.Process != nil {
			_ = w.cmd.Process.Kill()
		}
	})
	resp, err := w.roundTrip(req)
	if !stopCancel() {
		<-cancelDone
		w.kill()
		p.release(nil)

		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}

			return nil, fmt.Errorf("workerpool: %s worker: %w", p.role, err)
		}

		return resp, nil
	}

	if err != nil {
		w.kill()
		p.release(nil)

		return nil, fmt.Errorf("workerpool: %s worker: %w", p.role, err)
	}

	p.release(w)

	return resp, nil
}

func (p *Pool) acquire(ctx context.Context) (*worker, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()

		return nil, ErrUnavailable
	}

	if p.localW != nil && p.localIdle {
		p.localIdle = false
		p.mu.Unlock()

		return p.localW, nil
	}

	if n := len(p.idle); n > 0 {
		w := p.idle[n-1]
		p.idle = p.idle[:n-1]
		p.mu.Unlock()

		return w, nil
	}

	if !p.broken && p.live < p.max {
		p.live++
		p.started++
		p.mu.Unlock()

		w, err := startWorker(p.exe, p.role, p.env)
		if err != nil {
			p.mu.Lock()
			p.live--
			p.broken = true
			p.wakeDeadlockedWaitersLocked()
			p.mu.Unlock()

			return nil, ErrUnavailable
		}

		return w, nil
	}

	// Nothing idle and nothing to start: wait, unless no slot will ever free.
	if p.localW == nil && p.live == 0 {
		p.mu.Unlock()

		return nil, ErrUnavailable
	}

	ch := make(chan *worker, 1)
	p.waiters = append(p.waiters, ch)
	p.mu.Unlock()

	return p.wait(ctx, ch)
}

// wait blocks until release hands ch a slot, or ctx ends; ch is already
// queued in p.waiters.
func (p *Pool) wait(ctx context.Context, ch chan *worker) (*worker, error) {
	select {
	case w := <-ch:
		if w == nil {
			return nil, ErrUnavailable
		}

		return w, nil
	case <-ctx.Done():
		p.mu.Lock()
		for i, c := range p.waiters {
			if c == ch {
				p.waiters = append(p.waiters[:i], p.waiters[i+1:]...)

				break
			}
		}
		p.mu.Unlock()

		// A worker may have been handed over just before the removal.
		select {
		case w := <-ch:
			if w != nil {
				p.release(w)
			}
		default:
		}

		return nil, ctx.Err()
	}
}

// wakeDeadlockedWaitersLocked wakes every waiting caller with nil when no
// slot (local or worker) can ever become available again.
func (p *Pool) wakeDeadlockedWaitersLocked() {
	if p.localW != nil || p.live > 0 || (!p.broken && !p.closed) {
		return
	}

	for _, ch := range p.waiters {
		ch <- nil
	}

	p.waiters = nil
}

// release returns w to the pool, or records that a worker died when w is nil.
func (p *Pool) release(w *worker) {
	p.mu.Lock()

	if w != nil && w.local {
		if len(p.waiters) > 0 && !p.closed {
			ch := p.waiters[0]
			p.waiters = p.waiters[1:]
			ch <- w
			p.mu.Unlock()

			return
		}

		p.localIdle = true
		p.mu.Unlock()

		return
	}

	if w == nil {
		p.live--
		// A waiter can take the freed slot: start a replacement and hand it
		// back through release so cancellation or Close never orphans a child.
		if len(p.waiters) > 0 && !p.closed && !p.broken {
			p.live++
			p.started++
			p.spawns.Go(func() {
				nw, err := startWorker(p.exe, p.role, p.env)
				if err != nil {
					p.mu.Lock()
					p.live--
					p.broken = true
					p.wakeDeadlockedWaitersLocked()
					p.mu.Unlock()

					return
				}

				p.release(nw)
			})
			p.mu.Unlock()

			return
		}

		p.wakeDeadlockedWaitersLocked()
		p.mu.Unlock()

		return
	}

	if p.closed {
		p.live--
		p.mu.Unlock()
		w.stop()

		return
	}

	if len(p.waiters) > 0 {
		ch := p.waiters[0]
		p.waiters = p.waiters[1:]
		ch <- w
		p.mu.Unlock()

		return
	}

	p.idle = append(p.idle, w)
	p.mu.Unlock()
}

// Close stops the idle workers and makes later calls return ErrUnavailable;
// workers still busy stop when their request finishes.
func (p *Pool) Close() {
	p.mu.Lock()
	p.closed = true
	idle := p.idle
	p.idle = nil
	p.live -= len(idle)

	for _, ch := range p.waiters {
		ch <- nil
	}

	p.waiters = nil
	p.mu.Unlock()

	for _, w := range idle {
		w.stop()
	}

	p.spawns.Wait()
}

type worker struct {
	local bool // the in-process slot of NewWithLocal

	cmd *exec.Cmd
	in  io.WriteCloser
	out *bufio.Reader
}

func startWorker(exe, role string, env []string) (*worker, error) {
	// Workers outlive any one request; Close and release stop them by
	// closing their input, so no request context applies.
	cmd := exec.CommandContext(context.Background(), exe)
	cmd.Env = append(append(os.Environ(), env...), EnvRole+"="+role)
	cmd.Stderr = os.Stderr

	return startWorkerCmd(cmd)
}

func startWorkerCmd(cmd *exec.Cmd) (*worker, error) {
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}

	out, err := cmd.StdoutPipe()
	if err != nil {
		_ = in.Close()
		if c, ok := cmd.Stdin.(io.Closer); ok {
			_ = c.Close()
		}

		return nil, err
	}

	if err := cmd.Start(); err != nil {
		_ = in.Close()
		_ = out.Close()
		if c, ok := cmd.Stdin.(io.Closer); ok {
			_ = c.Close()
		}
		if c, ok := cmd.Stdout.(io.Closer); ok {
			_ = c.Close()
		}

		return nil, err
	}

	return &worker{cmd: cmd, in: in, out: bufio.NewReader(out)}, nil
}

func (w *worker) roundTrip(req []byte) ([]byte, error) {
	if err := writeFrame(w.in, req); err != nil {
		return nil, err
	}

	return readFrame(w.out)
}

// stop closes the worker's input, which ends its Serve loop, and waits.
func (w *worker) stop() {
	_ = w.in.Close()
	_ = w.cmd.Wait()
}

func (w *worker) kill() {
	_ = w.in.Close()
	_ = w.cmd.Process.Kill()
	_ = w.cmd.Wait()
}

// Serve runs the worker side: it answers each request frame from r with the
// frame handle returns, until r ends.
func Serve(r io.Reader, w io.Writer, handle func(req []byte) []byte) error {
	br := bufio.NewReader(r)
	bw := bufio.NewWriter(w)

	for {
		req, err := readFrame(br)
		if errors.Is(err, io.EOF) {
			return nil
		}

		if err != nil {
			return err
		}

		if err := writeFrame(bw, handle(req)); err != nil {
			return err
		}

		if err := bw.Flush(); err != nil {
			return err
		}
	}
}

func writeFrame(w io.Writer, b []byte) error {
	if len(b) > maxFrame {
		return fmt.Errorf("workerpool: frame of %d bytes exceeds %d", len(b), maxFrame)
	}

	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(len(b))) //nolint:gosec // bounded by maxFrame above

	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}

	_, err := w.Write(b)

	return err
}

func readFrame(r io.Reader) ([]byte, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}

	n := binary.BigEndian.Uint32(hdr[:])
	if n > maxFrame {
		return nil, fmt.Errorf("workerpool: frame of %d bytes exceeds %d", n, maxFrame)
	}

	b := make([]byte, n)
	if _, err := io.ReadFull(r, b); err != nil {
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}

		return nil, err
	}

	return b, nil
}

// Size returns the number of parsers a batch run should use: requested when
// it is positive, taken as given, and otherwise the smaller of maxAuto and
// cpus, the CPUs this process may run on. It is never less than one.
func Size(requested, maxAuto, cpus int) int {
	n := requested
	if n <= 0 {
		n = min(maxAuto, cpus)
	}

	return max(n, 1)
}
