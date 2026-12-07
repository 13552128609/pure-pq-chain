package core

import (
	"context"
	"errors"
	"testing"
	"time"
)

// An endless loop (JUMPDEST PUSH1 0 JUMP) simulated as a contract creation:
// without a context it burns the block gas limit; with a deadline it must be
// aborted and reported as ErrCallAborted.
func TestCallAbortedByContext(t *testing.T) {
	e := newEVMEnv(t)
	loop := []byte{0x5b, 0x60, 0x00, 0x56}

	start := time.Now()
	res, err := e.bc.Call(CallMsg{Data: loop}, nil)
	if err != nil || res.Err == nil {
		t.Fatalf("uncancelled loop: err=%v res=%+v", err, res)
	}
	full := time.Since(start)

	ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
	defer cancel()
	if _, err := e.bc.Call(CallMsg{Data: loop, Ctx: ctx}, nil); !errors.Is(err, ErrCallAborted) {
		t.Fatalf("deadline call: err=%v (full run took %v)", err, full)
	}
	if _, err := e.bc.EstimateGas(CallMsg{Data: loop, Ctx: ctx}); !errors.Is(err, ErrCallAborted) {
		t.Fatalf("deadline estimate: err=%v", err)
	}
	t.Logf("full loop run %v", full)
}

func TestGetLogsLimits(t *testing.T) {
	e := newEVMEnv(t)
	if _, err := e.bc.GetLogs(FilterQuery{From: 0, To: MaxLogRange + 1}); err == nil {
		t.Fatal("range above MaxLogRange accepted")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := e.bc.GetLogs(FilterQuery{From: 0, To: 0, Ctx: ctx}); !errors.Is(err, ErrCallAborted) {
		t.Fatalf("cancelled scan: err=%v", err)
	}
}
