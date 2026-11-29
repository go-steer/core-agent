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

// The tools-side half of the plan-churn wire (#1300), mirroring
// record_plan_noop_test.go: only planOutcomeUpdated carries the
// reserved `updated_artifact` key with the overwritten path; recorded
// and unchanged omit it.

package tools

import (
	"encoding/json"
	"testing"
)

func TestRecordPlan_OnlyTheUpdatedOutcomeCarriesUpdatedArtifact(t *testing.T) {
	t.Parallel()
	d := newPlanDriver(t, armedGate())
	const first = "## Goal\nRestart the deployment."
	const revised = first + "\n\nThen drain the node."

	recorded := d.call("core_agent", "s1", "inv-1", first)
	updated := d.call("core_agent", "s1", "inv-1", revised)
	unchanged := d.call("core_agent", "s1", "inv-1", revised)

	if recorded.UpdatedArtifact != "" {
		t.Errorf("recorded: UpdatedArtifact = %q, want empty", recorded.UpdatedArtifact)
	}
	if updated.UpdatedArtifact != updated.Path || updated.UpdatedArtifact == "" {
		t.Errorf("updated: UpdatedArtifact = %q, want non-empty path %q", updated.UpdatedArtifact, updated.Path)
	}
	if unchanged.UpdatedArtifact != "" {
		t.Errorf("unchanged: UpdatedArtifact = %q, want empty (unchanged uses no_op)", unchanged.UpdatedArtifact)
	}
}

func TestRecordPlan_UpdatedArtifactMarshalsUnderTheReservedKey(t *testing.T) {
	t.Parallel()

	upd, err := json.Marshal(recordPlanResult{
		Path:            "/tmp/plan-1.md",
		Outcome:         planOutcomeUpdated,
		UpdatedArtifact: "/tmp/plan-1.md",
	})
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(upd, &got); err != nil {
		t.Fatal(err)
	}
	if got["updated_artifact"] != "/tmp/plan-1.md" {
		t.Errorf(`marshalled updated result = %s, want "updated_artifact": "/tmp/plan-1.md"`, upd)
	}

	rec, err := json.Marshal(recordPlanResult{
		Path:    "/tmp/plan-1.md",
		Outcome: planOutcomeRecorded,
	})
	if err != nil {
		t.Fatal(err)
	}
	var got2 map[string]any
	if err := json.Unmarshal(rec, &got2); err != nil {
		t.Fatal(err)
	}
	if _, present := got2["updated_artifact"]; present {
		t.Errorf("marshalled recorded result = %s, want no updated_artifact key", rec)
	}
}
