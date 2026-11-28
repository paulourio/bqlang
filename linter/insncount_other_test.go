//go:build !linux

package linter

import "errors"

type insnCounter struct{}

func newInsnCounter() (*insnCounter, error) {
	return nil, errors.New("instruction counting needs Linux perf events")
}

func (*insnCounter) read() uint64 { return 0 }

func (*insnCounter) close() {}
