// Copyright 2026 The A2A Authors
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

package agentsrv

import (
	"cmp"
	"time"

	"github.com/a2aproject/a2a-serve/internal/agentsrv/agentproxy"
	"github.com/a2aproject/a2a-serve/internal/agentsrv/chat"
	"github.com/a2aproject/a2a-serve/internal/jsonhttp"
)

// Timings are the delays and timeouts of the server. Zero fields take their
// defaults.
type Timings struct {
	// WatchInterval is the first delay between checks of a watched task; it
	// grows to WatchMaxInterval.
	WatchInterval    time.Duration
	WatchMaxInterval time.Duration
	// WatchStale stops a watch whose task kept its state this long, not
	// counting the time it waits for the user's answer to its approval.
	WatchStale time.Duration
	// WatchMaxAge stops a watch this old.
	WatchMaxAge time.Duration
	// EditInterval throttles streaming edits; messengers rate-limit them.
	EditInterval time.Duration
	// SendRetry is the first delay before a message that must reach the
	// chat, such as a question, is sent again; it doubles on each failure.
	SendRetry time.Duration
	// ScheduleMinWait is the shortest wait between checks of the schedules.
	ScheduleMinWait time.Duration
	// WebhookRetries are the delays before each wake delivery attempt to a
	// webhook node; nil uses the defaults of the nodes package.
	WebhookRetries []time.Duration
	// MessengerRetryMin is the first delay before a failed messenger restarts.
	MessengerRetryMin time.Duration
	// FirstBackupDelay keeps the first snapshot of a run, when one is due,
	// from slowing down the start.
	FirstBackupDelay time.Duration
	// GuestQuestionTimeout is how long the approvals of guests wait for an
	// owner.
	GuestQuestionTimeout time.Duration
	// UserQuestionTimeout is how long the approvals of members wait for an
	// answer. An open approval keeps the user's agent process
	// busy, so the pool of these processes fills up if nobody answers.
	UserQuestionTimeout time.Duration
	// TurnStallTimeout fails a turn in which the agent sent nothing this
	// long while none of its tool calls ran.
	TurnStallTimeout time.Duration
	// ToolStallTimeout fails a turn in which the agent sent nothing this
	// long while one of its tool calls ran.
	ToolStallTimeout time.Duration
	// StateCheckInterval is how often the server checks that its state
	// directory still exists.
	StateCheckInterval time.Duration
	// SandboxCheckInterval is how often the server stops the idle agent
	// processes whose sandbox rules changed.
	SandboxCheckInterval time.Duration
	// NarrowedCancelGrace is how long the server waits for the tasks of an
	// agent process whose sandbox rules now give less to cancel before it
	// stops the process.
	NarrowedCancelGrace time.Duration
	// PairReadTimeout bounds reading the whole body of a pairing request or
	// of an approval page, which callers send before they authenticate.
	PairReadTimeout time.Duration
	// DownloadTimeout bounds writing a whole download of a binary, which
	// callers fetch before they authenticate.
	DownloadTimeout time.Duration
	// DownloadIdleTimeout bounds each 64 KiB of a download, and DownloadWait
	// how long a download over its limit waits for room.
	DownloadIdleTimeout time.Duration
	DownloadWait        time.Duration
	// ResponseTimeout bounds writing a whole A2A response that isn't a
	// stream, and IdleTimeout each 64 KiB of any A2A response. They bound
	// how long a client that doesn't read holds its request.
	ResponseTimeout time.Duration
	IdleTimeout     time.Duration
	// BodyIdleTimeout bounds the wait for more of the body of an A2A
	// request.
	BodyIdleTimeout time.Duration
	// CardRefresh replaces --contact-refresh, the time between refreshes
	// of the cards of contacts and peers, when set.
	CardRefresh time.Duration
}

func (t Timings) chat() chat.Timings {
	return chat.Timings{EditInterval: t.EditInterval, SendRetry: t.SendRetry, GuestQuestionTimeout: t.GuestQuestionTimeout}
}

func (t Timings) agentproxy() agentproxy.Timings {
	return agentproxy.Timings{WatchInterval: t.WatchInterval, WatchMaxInterval: t.WatchMaxInterval, WatchStale: t.WatchStale, WatchMaxAge: t.WatchMaxAge}
}

func (t Timings) withDefaults() Timings {
	t.WatchInterval = cmp.Or(t.WatchInterval, 5*time.Second)
	t.WatchMaxInterval = cmp.Or(t.WatchMaxInterval, 30*time.Second)
	t.WatchStale = cmp.Or(t.WatchStale, 24*time.Hour)
	t.WatchMaxAge = cmp.Or(t.WatchMaxAge, 7*24*time.Hour)
	t.EditInterval = cmp.Or(t.EditInterval, time.Second)
	t.SendRetry = cmp.Or(t.SendRetry, time.Second)
	t.ScheduleMinWait = cmp.Or(t.ScheduleMinWait, time.Second)
	t.MessengerRetryMin = cmp.Or(t.MessengerRetryMin, 5*time.Second)
	t.FirstBackupDelay = cmp.Or(t.FirstBackupDelay, time.Minute)
	t.GuestQuestionTimeout = cmp.Or(t.GuestQuestionTimeout, 10*time.Minute)
	t.UserQuestionTimeout = cmp.Or(t.UserQuestionTimeout, 4*time.Hour)
	t.TurnStallTimeout = cmp.Or(t.TurnStallTimeout, 10*time.Minute)
	t.ToolStallTimeout = cmp.Or(t.ToolStallTimeout, time.Hour)
	t.StateCheckInterval = cmp.Or(t.StateCheckInterval, 5*time.Second)
	t.SandboxCheckInterval = cmp.Or(t.SandboxCheckInterval, 5*time.Second)
	t.NarrowedCancelGrace = cmp.Or(t.NarrowedCancelGrace, 10*time.Second)
	t.PairReadTimeout = cmp.Or(t.PairReadTimeout, jsonhttp.UnauthenticatedReadTimeout)
	t.DownloadTimeout = cmp.Or(t.DownloadTimeout, 10*time.Minute)
	t.DownloadIdleTimeout = cmp.Or(t.DownloadIdleTimeout, time.Minute)
	t.DownloadWait = cmp.Or(t.DownloadWait, 30*time.Second)
	t.ResponseTimeout = cmp.Or(t.ResponseTimeout, 10*time.Minute)
	t.IdleTimeout = cmp.Or(t.IdleTimeout, time.Minute)
	t.BodyIdleTimeout = cmp.Or(t.BodyIdleTimeout, jsonhttp.ReadIdleTimeout)
	return t
}
