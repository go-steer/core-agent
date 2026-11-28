// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

import (
	"context"
	"os"
	"os/signal"
	"sync"
	"syscall"
)

// runContext is run()'s context. SIGTERM cancels it in every mode.
// SIGINT (Ctrl+C) does not in the REPL or TUI: the REPL takes it over for
// its own double-Ctrl+C-exits state machine, and the per-turn
// turnInterrupter handles Ctrl+C as a raw byte while a turn is in flight
// (raw mode disables ISIG). In headless mode SIGINT and SIGHUP cancel it
// too (cancelOnInterrupt).
//
// stop cancels ctx and releases every handler. run defers finish with
// its exit code: finish calls stop and, after a headless interrupt, sets
// the code to 128+signal, as the signal would have exited uncaught
// (standard one-shot-CLI behavior).
func runContext(headless bool) (ctx context.Context, stop context.CancelFunc, finish func(code *int)) {
	ctx, stopTerm := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	ctx, stopInterrupts, caught := cancelOnInterrupt(ctx, headless)
	stop = func() {
		stopInterrupts()
		stopTerm()
	}
	finish = func(code *int) {
		stop()
		if sig := caught(); sig != 0 {
			*code = 128 + int(sig)
		}
	}
	return ctx, stop, finish
}

// headlessInterrupts are the signals a headless (-p) run turns into a
// cancel, as SIGTERM already is in every mode. The bash tool runs its
// command in its own process group (#1597), so a terminal's Ctrl-C or
// hangup reaches core-agent alone: left uncaught, it kills core-agent
// before the tool's cancel runs, and the command is orphaned. The REPL
// and the TUI keep SIGINT for their own Ctrl-C handling.
var headlessInterrupts = []os.Signal{os.Interrupt, syscall.SIGHUP}

// cancelOnInterrupt derives a context that a headless interrupt cancels.
// caught reports the signal that did, so the run can still exit
// 128+signal, as it would have uncaught. Only the first is caught: the
// handler is reset then, so a second Ctrl-C ends core-agent at once,
// without waiting for the cleanup. stop releases the handler.
//
// With headless false it returns parent and catches nothing.
func cancelOnInterrupt(parent context.Context, headless bool) (ctx context.Context, stop func(), caught func() syscall.Signal) {
	if !headless {
		return parent, func() {}, func() syscall.Signal { return 0 }
	}
	ctx, cancel := context.WithCancel(parent)
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, headlessInterrupts...)

	var mu sync.Mutex
	var got syscall.Signal
	go func() {
		select {
		case s := <-ch:
			signal.Reset(headlessInterrupts...)
			if sig, ok := s.(syscall.Signal); ok {
				mu.Lock()
				got = sig
				mu.Unlock()
			}
			cancel()
		case <-ctx.Done():
		}
	}()
	var once sync.Once
	stop = func() {
		once.Do(func() {
			signal.Stop(ch)
			cancel()
		})
	}
	caught = func() syscall.Signal {
		mu.Lock()
		defer mu.Unlock()
		return got
	}
	return ctx, stop, caught
}
