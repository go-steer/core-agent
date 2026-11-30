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

package tools

import (
	"context"
	"sync"
	"testing"
	"time"

	adkagent "google.golang.org/adk/v2/agent"
	adktool "google.golang.org/adk/v2/tool"
	"google.golang.org/genai"
)

type serializeTestCtx struct {
	adkagent.Context
	ctx context.Context
}

type nilReturningToolCtx struct {
	adkagent.Context
}

func (nilReturningToolCtx) WithAgentContext(context.Context) adkagent.Context { return nil }
func (nilReturningToolCtx) WithAgentTimeout(time.Duration) (adkagent.Context, context.CancelFunc) {
	return nil, nil
}
func (nilReturningToolCtx) WithContext(context.Context) adkagent.InvocationContext { return nil }

func (c serializeTestCtx) Deadline() (time.Time, bool) { return c.ctx.Deadline() }
func (c serializeTestCtx) Done() <-chan struct{}       { return c.ctx.Done() }
func (c serializeTestCtx) Err() error                  { return c.ctx.Err() }
func (c serializeTestCtx) Value(key any) any           { return c.ctx.Value(key) }

type serializeFakeTool struct {
	name string
	run  func(ctx adkagent.Context, args any) (map[string]any, error)
}

func (f *serializeFakeTool) Name() string        { return f.name }
func (f *serializeFakeTool) Description() string { return "fake" }
func (f *serializeFakeTool) IsLongRunning() bool { return false }
func (f *serializeFakeTool) Declaration() *genai.FunctionDeclaration {
	return &genai.FunctionDeclaration{Name: f.name}
}
func (f *serializeFakeTool) Run(ctx adkagent.Context, args any) (map[string]any, error) {
	if f.run != nil {
		return f.run(ctx, args)
	}
	return map[string]any{"ok": true}, nil
}

// TestReleaseMutationLock_UnlocksEarlyForSibling proves that a
// serialized mutating tool can release the shared mutation lock mid-call
// via ReleaseMutationLock(ctx) so a sibling mutating tool can enter
// before the first returns, and that the deferred unlock on return is a
// no-op (#1563).
func TestReleaseMutationLock_UnlocksEarlyForSibling(t *testing.T) {
	t.Parallel()

	var mu MutationSerializer
	firstReleased := make(chan struct{})
	siblingEntered := make(chan struct{})
	allowFirstReturn := make(chan struct{})

	first := &serializeFakeTool{
		name: "first_mut",
		run: func(ctx adkagent.Context, _ any) (map[string]any, error) {
			ReleaseMutationLock(ctx)
			close(firstReleased)
			select {
			case <-allowFirstReturn:
			case <-time.After(5 * time.Second):
				t.Error("first_mut timed out waiting for sibling to enter")
			}
			return map[string]any{"from": "first"}, nil
		},
	}
	second := &serializeFakeTool{
		name: "second_mut",
		run: func(_ adkagent.Context, _ any) (map[string]any, error) {
			close(siblingEntered)
			return map[string]any{"from": "second"}, nil
		},
	}

	wrapped := SerializeMutating([]adktool.Tool{first, second}, &mu)
	rn1 := wrapped[0].(runnableTool)
	rn2 := wrapped[1].(runnableTool)

	firstDone := make(chan error, 1)
	go func() {
		_, err := rn1.Run(serializeTestCtx{ctx: context.Background()}, nil)
		firstDone <- err
	}()

	select {
	case <-firstReleased:
	case <-time.After(5 * time.Second):
		t.Fatal("first tool never released lock")
	}

	// Second mutating tool must now acquire mu while first is still blocked.
	secondDone := make(chan error, 1)
	go func() {
		_, err := rn2.Run(serializeTestCtx{ctx: context.Background()}, nil)
		secondDone <- err
	}()

	select {
	case <-siblingEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("sibling mutating tool could not enter after ReleaseMutationLock")
	}

	if err := <-secondDone; err != nil {
		t.Fatalf("second tool error: %v", err)
	}

	// Now let first return; its deferred unlock must be a no-op (not a
	// double-unlock panic, and must not corrupt a freshly locked mutex).
	mu.Lock()
	close(allowFirstReturn)
	if err := <-firstDone; err != nil {
		t.Fatalf("first tool error: %v", err)
	}
	// If first's deferred unlock had unlocked mu a second time, this
	// Unlock would panic with "unlock of unlocked mutex".
	mu.Unlock()
}

// TestReleaseMutationLock_IdempotentAndNoOpSafe pins that calling
// ReleaseMutationLock repeatedly, concurrently, on nil/unlocked
// contexts, or before/after a panic never panics or double-unlocks.
func TestReleaseMutationLock_IdempotentAndNoOpSafe(t *testing.T) {
	t.Parallel()

	// Safe on nil and plain unlocked contexts.
	//nolint:staticcheck // SA1012: the nil case is the contract being tested.
	ReleaseMutationLock(nil)
	ReleaseMutationLock(context.Background())

	// Safe on repeated and concurrent calls inside serializedTool.Run.
	var mu MutationSerializer
	multi := &serializeFakeTool{
		name: "multi_release",
		run: func(ctx adkagent.Context, _ any) (map[string]any, error) {
			var wg sync.WaitGroup
			for range 8 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					ReleaseMutationLock(ctx)
					ReleaseMutationLock(ctx)
				}()
			}
			wg.Wait()
			return nil, nil
		},
	}
	wrapped := SerializeMutating([]adktool.Tool{multi}, &mu)
	if _, err := wrapped[0].(runnableTool).Run(serializeTestCtx{ctx: context.Background()}, nil); err != nil {
		t.Fatalf("multi_release Run: %v", err)
	}
	// Mutex must be unlocked cleanly.
	if !mu.TryLock() {
		t.Fatal("mu still locked after multi_release returned")
	}
	mu.Unlock()

	// Panic after early release must not double-unlock.
	panicAfter := &serializeFakeTool{
		name: "panic_after",
		run: func(ctx adkagent.Context, _ any) (map[string]any, error) {
			ReleaseMutationLock(ctx)
			panic("boom after release")
		},
	}
	wrappedPanicAfter := SerializeMutating([]adktool.Tool{panicAfter}, &mu)
	func() {
		defer func() {
			if r := recover(); r == nil {
				t.Error("expected panic from panic_after")
			}
		}()
		_, _ = wrappedPanicAfter[0].(runnableTool).Run(serializeTestCtx{ctx: context.Background()}, nil)
	}()
	if !mu.TryLock() {
		t.Fatal("mu still locked after panic_after")
	}
	mu.Unlock()

	// Panic before release must still unlock via defer.
	panicBefore := &serializeFakeTool{
		name: "panic_before",
		run: func(_ adkagent.Context, _ any) (map[string]any, error) {
			panic("boom before release")
		},
	}
	wrappedPanicBefore := SerializeMutating([]adktool.Tool{panicBefore}, &mu)
	func() {
		defer func() {
			if r := recover(); r == nil {
				t.Error("expected panic from panic_before")
			}
		}()
		_, _ = wrappedPanicBefore[0].(runnableTool).Run(serializeTestCtx{ctx: context.Background()}, nil)
	}()
	if !mu.TryLock() {
		t.Fatal("mu still locked after panic_before — defer release failed to run")
	}
	mu.Unlock()
}

// TestWithoutMutationLock_PreventsChildUnlock verifies that stripping
// the release hook prevents a derived child context from unlocking the
// parent's mutation serializer while leaving the original context able
// to release it (#1563).
func TestWithoutMutationLock_PreventsChildUnlock(t *testing.T) {
	t.Parallel()

	//nolint:staticcheck // SA1012: the nil case is the contract being tested.
	if got := WithoutMutationLock(nil); got != nil {
		t.Errorf("WithoutMutationLock(nil) = %v, want nil", got)
	}

	var mu MutationSerializer
	type ctxKey struct{}
	parentVal := "preserved"

	tool := &serializeFakeTool{
		name: "parent_mut",
		run: func(ctx adkagent.Context, _ any) (map[string]any, error) {
			childCtx := WithoutMutationLock(ctx)
			if _, ok := childCtx.(adkagent.Context); !ok {
				t.Errorf("WithoutMutationLock dropped adkagent.Context type-assertability: got %T", childCtx)
			}
			if _, ok := childCtx.(adkagent.InvocationContext); !ok {
				t.Errorf("WithoutMutationLock dropped adkagent.InvocationContext type-assertability: got %T", childCtx)
			}
			if got := childCtx.Value(ctxKey{}); got != parentVal {
				t.Errorf("WithoutMutationLock dropped unrelated value: got %v, want %v", got, parentVal)
			}
			// Attempting to release via the stripped child context must be a no-op.
			ReleaseMutationLock(childCtx)
			if mu.TryLock() {
				mu.Unlock()
				t.Fatal("child context unlocked parent's mutation lock despite WithoutMutationLock")
			}
			// Re-promoting ctx (which holds the live release hook) inside an ADK
			// commonContext, masking it via WithoutMutationLock, and deriving via
			// ADK's context-producing methods must never drop the mask (#1563).
			promoted := adkagent.Promote(ctx)
			maskedPromoted := WithoutMutationLock(promoted).(adkagent.Context)
			derivedCancel, cancelFn := maskedPromoted.WithAgentCancel()
			defer cancelFn()
			derivedTimeout, timeoutFn := maskedPromoted.WithAgentTimeout(time.Second)
			defer timeoutFn()
			derivedBase := context.WithValue(promoted, ctxKey{}, "derived")
			derived := []struct {
				name string
				ctx  context.Context
			}{
				{"WithAgentCancel", derivedCancel},
				{"WithAgentTimeout", derivedTimeout},
				{"WithDelta", maskedPromoted.WithDelta(nil)},
				{"WithAgentContext", maskedPromoted.WithAgentContext(derivedBase)},
				{"WithContext", maskedPromoted.WithContext(derivedBase)},
				{"WithICDelta", maskedPromoted.WithICDelta(nil)},
				{"InvocationContext.WithContext", maskedPromoted.WithContext(derivedBase).WithContext(derivedBase)},
				{"InvocationContext.WithICDelta", maskedPromoted.WithICDelta(nil).WithICDelta(nil)},
			}
			for _, d := range derived {
				if _, ok := d.ctx.(adkagent.Context); !ok {
					t.Fatalf("%s stripped adkagent.Context type-assertability (%T)", d.name, d.ctx)
				}
				ReleaseMutationLock(d.ctx)
				if mu.TryLock() {
					mu.Unlock()
					t.Fatalf("%s dropped WithoutMutationLock mask and unlocked parent's mutation lock", d.name)
				}
			}
			// Nil-returning context-producing methods (such as ADK's
			// toolContextWrapper.WithAgentContext / WithAgentTimeout / WithContext)
			// must stay nil rather than returning a non-nil wrapper around nil.
			maskedNil := WithoutMutationLock(nilReturningToolCtx{}).(adkagent.Context)
			if got := maskedNil.WithAgentContext(context.Background()); got != nil {
				t.Errorf("maskedNil.WithAgentContext = %v, want nil", got)
			}
			if got, _ := maskedNil.WithAgentTimeout(time.Second); got != nil {
				t.Errorf("maskedNil.WithAgentTimeout = %v, want nil", got)
			}
			if got := maskedNil.WithContext(context.Background()); got != nil {
				t.Errorf("maskedNil.WithContext = %v, want nil", got)
			}
			// Original context still releases the lock cleanly.
			ReleaseMutationLock(ctx)
			if !mu.TryLock() {
				t.Fatal("parent context failed to release mutation lock")
			}
			mu.Unlock()
			return nil, nil
		},
	}

	wrapped := SerializeMutating([]adktool.Tool{tool}, &mu)
	base := context.WithValue(context.Background(), ctxKey{}, parentVal)
	if _, err := wrapped[0].(runnableTool).Run(serializeTestCtx{ctx: base}, nil); err != nil {
		t.Fatalf("Run: %v", err)
	}
}

// TestSerializeMutating_SpawnAgentRemainsMutating pins decision D2 of
// docs/subagent-coordination-design.md: spawn_agent is NOT reclassified
// as read-only via readOnlyBuiltins or ReadOnlyHinter.
func TestSerializeMutating_SpawnAgentRemainsMutating(t *testing.T) {
	t.Parallel()
	if IsReadOnlyToolName("spawn_agent") {
		t.Fatal("spawn_agent must remain classified mutating (D2)")
	}
	var mu MutationSerializer
	wrapped := SerializeMutating([]adktool.Tool{&serializeFakeTool{name: "spawn_agent"}}, &mu)
	if _, ok := wrapped[0].(*serializedTool); !ok {
		t.Fatalf("SerializeMutating(spawn_agent) = %T, want *serializedTool", wrapped[0])
	}
}
