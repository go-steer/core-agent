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

package effects

import (
	"context"
	"sync"
)

// MemoryIntentStore is an in-process, concurrency-safe IntentStore for
// tracking uncompleted mutating tool intents emitted by synchronous subagent
// and subtask runners (effects.WrapSubRunner / effects.NewSubRunRecorder).
//
// Paired with SubSessionScannerFor on durable stores, it closes both halves of
// Decision 6: same-process sub-run interruptions surface immediately via
// ExternalDangling, while cross-restart interruptions surface from the child
// session log.
type MemoryIntentStore struct {
	mu       sync.Mutex
	sessions map[string]map[string]DanglingIntent
}

// NewMemoryIntentStore constructs an empty MemoryIntentStore.
func NewMemoryIntentStore() *MemoryIntentStore {
	return &MemoryIntentStore{
		sessions: make(map[string]map[string]DanglingIntent),
	}
}

// RecordSubRunIntents records mutating intents raised during a sub-run under
// the parent sessionID.
func (s *MemoryIntentStore) RecordSubRunIntents(_ context.Context, sessionID, _ string, intents []DanglingIntent) error {
	if s == nil || sessionID == "" || len(intents) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	byCall := s.sessions[sessionID]
	if byCall == nil {
		byCall = make(map[string]DanglingIntent, len(intents))
		s.sessions[sessionID] = byCall
	}
	for _, intent := range intents {
		if intent.CallID == "" {
			continue
		}
		byCall[intent.CallID] = intent
	}
	return nil
}

// CompleteSubRunIntents removes completed (or parked) sub-run intents for
// sessionID.
func (s *MemoryIntentStore) CompleteSubRunIntents(_ context.Context, sessionID string, callIDs []string) error {
	if s == nil || sessionID == "" || len(callIDs) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	byCall := s.sessions[sessionID]
	if len(byCall) == 0 {
		return nil
	}
	for _, id := range callIDs {
		delete(byCall, id)
	}
	if len(byCall) == 0 {
		delete(s.sessions, sessionID)
	}
	return nil
}

// Dangling returns the unresolved sub-run intents currently tracked for
// sessionID, ordered oldest-first. Suitable for Config.ExternalDangling.
func (s *MemoryIntentStore) Dangling(_ context.Context, sessionID string) []DanglingIntent {
	if s == nil || sessionID == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	byCall := s.sessions[sessionID]
	if len(byCall) == 0 {
		return nil
	}
	out := make([]DanglingIntent, 0, len(byCall))
	for _, intent := range byCall {
		out = append(out, intent)
	}
	sortByTimestamp(out)
	return out
}

// ClearSession removes all tracked intents for sessionID.
func (s *MemoryIntentStore) ClearSession(sessionID string) {
	if s == nil || sessionID == "" {
		return
	}
	s.mu.Lock()
	delete(s.sessions, sessionID)
	s.mu.Unlock()
}
