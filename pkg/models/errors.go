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

package models

import "github.com/go-steer/core-models/llm"

// ErrEmptyResponse is the provider-agnostic sentinel for "the call
// succeeded and the model produced nothing usable". It aliases
// core-models' llm.ErrEmptyResponse so every backend built on
// core-models — both the direct facades (pkg/models/gemini) and
// provider profiles (pkg/models/profiles via models.Adapt) — satisfies
// errors.Is(err, models.ErrEmptyResponse) without extra wrapping.
//
// It exists because "no content" needs opposite handling in the two
// places it shows up. Inside the agentic loop it is a fault: a turn
// that produces nothing leaves the loop with no next action and the
// session goes idle forever, so the Gemini adapter retries it once and
// then surfaces it as an error (#220). For a one-shot side question
// (/btw) or compaction summarizer (#1234) the same condition is an
// empty answer rather than a transport failure.
//
// Match with errors.Is. Never compare messages: the adapters wrap this
// with their own diagnostic text, which is the part that changes.
var ErrEmptyResponse = llm.ErrEmptyResponse
