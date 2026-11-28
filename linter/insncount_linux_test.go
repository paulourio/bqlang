//go:build linux

package linter

import (
	"encoding/binary"
	"errors"
	"os"
	"runtime"
	"strconv"
	"strings"
	"unsafe"

	"golang.org/x/sys/unix"
)

// insnCounter counts user-space instructions retired by the calling OS
// thread. Instruction counts, unlike wall-clock time, do not depend on host
// load, so scaling tests can assert on CPU work.
type insnCounter struct {
	fd       int
	oldCPUs  unix.CPUSet
	restored bool
}

// newInsnCounter locks the calling goroutine to its OS thread, pins the
// thread to one CPU, and opens a hardware instruction counter on it. On
// hybrid CPUs a generic hardware event counts only on one core type, so
// the thread is pinned to a core of the type the kernel lists first.
// Callers must call close from the same goroutine.
func newInsnCounter() (*insnCounter, error) {
	runtime.LockOSThread()

	c := &insnCounter{fd: -1}
	if err := unix.SchedGetaffinity(0, &c.oldCPUs); err != nil {
		runtime.UnlockOSThread()

		return nil, err
	}

	cpu, ok := pickCountingCPU(&c.oldCPUs)
	if !ok {
		runtime.UnlockOSThread()

		return nil, errors.New("no CPU available for counting")
	}

	var pin unix.CPUSet
	pin.Set(cpu)
	if err := unix.SchedSetaffinity(0, &pin); err != nil {
		runtime.UnlockOSThread()

		return nil, err
	}

	attr := unix.PerfEventAttr{
		Type:   unix.PERF_TYPE_HARDWARE,
		Config: unix.PERF_COUNT_HW_INSTRUCTIONS,
		Bits:   unix.PerfBitExcludeKernel | unix.PerfBitExcludeHv,
	}
	attr.Size = uint32(unsafe.Sizeof(attr))

	fd, err := unix.PerfEventOpen(&attr, 0, -1, -1, unix.PERF_FLAG_FD_CLOEXEC)
	if err != nil {
		c.close()

		return nil, err
	}

	c.fd = fd

	// A counter on the wrong PMU of a hybrid CPU opens but never counts.
	sink := 0
	for i := range 10000 {
		sink += i
	}
	runtime.KeepAlive(sink)

	if c.read() == 0 {
		c.close()

		return nil, errors.New("instruction counter does not count")
	}

	return c, nil
}

func pickCountingCPU(allowed *unix.CPUSet) (int, bool) {
	if data, err := os.ReadFile("/sys/devices/cpu_core/cpus"); err == nil {
		for _, cpu := range parseCPUList(strings.TrimSpace(string(data))) {
			if allowed.IsSet(cpu) {
				return cpu, true
			}
		}
	}

	for cpu := range 1024 {
		if allowed.IsSet(cpu) {
			return cpu, true
		}
	}

	return 0, false
}

// parseCPUList parses a kernel CPU list such as "0-8,10,12-15".
func parseCPUList(s string) []int {
	var out []int
	for part := range strings.SplitSeq(s, ",") {
		lo, hi, isRange := strings.Cut(part, "-")
		a, err := strconv.Atoi(lo)
		if err != nil {
			continue
		}

		b := a
		if isRange {
			if b, err = strconv.Atoi(hi); err != nil {
				continue
			}
		}

		for cpu := a; cpu <= b; cpu++ {
			out = append(out, cpu)
		}
	}

	return out
}

// read returns the instructions counted so far, or 0 on error.
func (c *insnCounter) read() uint64 {
	var buf [8]byte
	if n, err := unix.Read(c.fd, buf[:]); err != nil || n != len(buf) {
		return 0
	}

	return binary.LittleEndian.Uint64(buf[:])
}

func (c *insnCounter) close() {
	if c.restored {
		return
	}

	c.restored = true
	if c.fd >= 0 {
		_ = unix.Close(c.fd)
	}

	_ = unix.SchedSetaffinity(0, &c.oldCPUs)
	runtime.UnlockOSThread()
}
