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

package permissions

import (
	"errors"
	"fmt"
)

// The gate's own refusals carry a sentinel, so a caller can class a
// denied call with errors.Is instead of matching the sentence. The
// sentence stays what the model reads; the sentinel adds nothing to it.
var (
	// ErrOutsideScope is a path outside the permission scope, refused
	// because the current mode does not prompt for it.
	ErrOutsideScope = errors.New("permissions: path is outside scope and the current mode does not prompt")

	// ErrPlanMode is a tool call refused because the permission mode is
	// "plan", which runs no tools.
	ErrPlanMode = errors.New("permissions: tool execution disabled in 'plan' mode")

	// ErrPlanRequired is a mutating call refused because plan-first
	// mode is on and record_plan has not been called yet.
	ErrPlanRequired = errors.New("permissions: plan-first mode requires record_plan before a mutating tool")

	// ErrDeniedByUser is a call the operator denied at the prompt, or a
	// repeat of it in the same turn.
	ErrDeniedByUser = errors.New("permissions: denied by the operator")

	// ErrDeniedByApprover is a call ModeAuto's approver model denied, or
	// a repeat of it in the same turn.
	ErrDeniedByApprover = errors.New("permissions: denied by the approver model")
)

// sentinelDenial is a refusal whose text is the formatted sentence alone
// and whose class is a sentinel, matched with errors.Is.
type sentinelDenial struct {
	msg   string
	class error
}

func (d *sentinelDenial) Error() string { return d.msg }
func (d *sentinelDenial) Unwrap() error { return d.class }

// denial formats a refusal sentence and classes it under the sentinel.
func denial(class error, format string, args ...any) error {
	return &sentinelDenial{msg: fmt.Sprintf(format, args...), class: class}
}

// repeatSentinelDenial marks a turn-scoped repeat refusal as a distinct
// type so errors.As finds it even when joined after a non-repeat
// sentinelDenial via errors.Join.
type repeatSentinelDenial struct {
	sentinelDenial
}

// repeatDenial formats a turn-scoped repeat refusal sentence and classes
// it under the sentinel of the refusal that armed it.
func repeatDenial(class error, format string, args ...any) error {
	return &repeatSentinelDenial{sentinelDenial: sentinelDenial{msg: fmt.Sprintf(format, args...), class: class}}
}

// IsRepeatRefusal reports whether err is a turn-scoped repeat refusal
// returned without re-prompting or re-invoking the approver.
func IsRepeatRefusal(err error) bool {
	var d *repeatSentinelDenial
	return errors.As(err, &d)
}
