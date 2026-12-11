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

package store

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv/taskstore"

	"github.com/a2aproject/a2a-serve/internal/a2alimit"
	"github.com/a2aproject/a2a-serve/internal/agentrun"
)

// Viewer identifies the caller of a task store operation. all is true for
// callers who see every task, such as owners.
type Viewer func(ctx context.Context) (user string, all bool, err error)

// TaskStore is a [taskstore.Store] for one scope: the agent itself, or one
// webhook node. Callers see the tasks they created, unless the [Viewer]
// reports that they see all tasks.
type TaskStore struct {
	s      *Store
	scope  string
	viewer Viewer
}

var _ taskstore.Store = (*TaskStore)(nil)

// Tasks returns the task store of scope.
func (s *Store) Tasks(scope string, viewer Viewer) *TaskStore {
	return &TaskStore{s: s, scope: scope, viewer: viewer}
}

// UpdateMaterializer returns the [taskstore.UpdateMaterializer] for handlers
// using ts. The store derives tasks from [taskstore.UpdateRequest.Event], so
// executions don't need to keep full tasks in memory.
func (ts *TaskStore) UpdateMaterializer() taskstore.UpdateMaterializer {
	return taskstore.NewNoOpUpdateMaterializer()
}

func statusTime(t *a2a.Task) int64 {
	if t.Status.Timestamp != nil {
		return t.Status.Timestamp.UnixNano()
	}
	return 0
}

// taskHeader is the row of a task. Its task has no history and artifacts.
type taskHeader struct {
	owner   string
	version int64
	updated int64
	task    *a2a.Task
}

const headerColumns = "owner, version, updated, data"

type scanner interface{ Scan(dest ...any) error }

func scanHeader(row scanner) (*taskHeader, error) {
	var (
		h    taskHeader
		data string
	)
	if err := row.Scan(&h.owner, &h.version, &h.updated, &data); err != nil {
		return nil, err
	}
	h.task = &a2a.Task{}
	if err := json.Unmarshal([]byte(data), h.task); err != nil {
		return nil, fmt.Errorf("decoding task: %w", err)
	}
	return &h, nil
}

func (ts *TaskStore) insertEvent(ctx context.Context, tx *sql.Tx, taskID a2a.TaskID, version int64, ev *storedEvent) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO task_events (scope, task_id, version, kind, created, data) VALUES (?, ?, ?, ?, ?, ?)`,
		ts.scope, string(taskID), version, ev.kind, ts.s.now().UnixNano(), ev.data); err != nil {
		return err
	}
	return addBlobs(ctx, tx, ts.scope, taskID, ev.blobs)
}

// Create implements [taskstore.Store]. The task becomes the first event of
// its log.
func (ts *TaskStore) Create(ctx context.Context, task *a2a.Task) (taskstore.TaskVersion, error) {
	user, _, err := ts.viewer(ctx)
	if err != nil {
		return taskstore.TaskVersionMissing, err
	}
	ev, err := encodeEvent(task)
	if err != nil {
		return taskstore.TaskVersionMissing, err
	}
	data, err := json.Marshal(header(ev.event.(*a2a.Task)))
	if err != nil {
		return taskstore.TaskVersionMissing, err
	}
	var trim bool
	err = ts.s.inTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `INSERT INTO tasks (id, scope, context_id, owner, version, state, status_time, updated, data)
			VALUES (?, ?, ?, ?, 1, ?, ?, ?, ?) ON CONFLICT DO NOTHING`,
			string(task.ID), ts.scope, task.ContextID, user, string(task.Status.State), statusTime(task), ts.s.now().UnixNano(), string(data))
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			return errors.Join(taskstore.ErrTaskAlreadyExists, err)
		}
		if err := ts.insertEvent(ctx, tx, task.ID, 1, ev); err != nil {
			return err
		}
		trim, err = finishedGuestTask(ctx, tx, ts.scope, task.ID)
		return err
	})
	if err != nil {
		return taskstore.TaskVersionMissing, err
	}
	if trim {
		ts.s.trimGuestAttachments(ctx)
	}
	return 1, nil
}

// Update implements [taskstore.Store]. It appends [taskstore.UpdateRequest.Event],
// or the task when there is no event, to the log of the task.
func (ts *TaskStore) Update(ctx context.Context, req *taskstore.UpdateRequest) (taskstore.TaskVersion, error) {
	user, all, err := ts.viewer(ctx)
	if err != nil {
		return taskstore.TaskVersionMissing, err
	}
	event := req.Event
	if event == nil {
		event = req.Task
	}
	ev, err := encodeEvent(event)
	if err != nil {
		return taskstore.TaskVersionMissing, err
	}
	var (
		next taskstore.TaskVersion
		trim bool
	)
	err = ts.s.inTx(ctx, func(tx *sql.Tx) error {
		h, err := ts.row(ctx, tx, req.Task.ID, user, all)
		if err != nil {
			return err
		}
		if req.PrevVersion != taskstore.TaskVersionMissing && taskstore.TaskVersion(h.version) != req.PrevVersion {
			return taskstore.ErrConcurrentModification
		}
		v, err := ts.append(ctx, tx, h, ev)
		if err != nil {
			return err
		}
		next = taskstore.TaskVersion(v)
		trim, err = finishedGuestTask(ctx, tx, ts.scope, req.Task.ID)
		return err
	})
	if err != nil {
		return taskstore.TaskVersionMissing, err
	}
	if trim {
		ts.s.trimGuestAttachments(ctx)
	}
	return next, nil
}

// append adds ev to the log of the task of h and returns the new version.
func (ts *TaskStore) append(ctx context.Context, tx *sql.Tx, h *taskHeader, ev *storedEvent) (int64, error) {
	if state := h.task.Status.State; state.Terminal() {
		return 0, fmt.Errorf("task in a terminal state %q: %w", state, a2a.ErrUnsupportedOperation)
	}
	if err := ts.validate(ctx, tx, h, ev.event); err != nil {
		return 0, fmt.Errorf("applying %s event: %w: %w", ev.kind, err, a2a.ErrInvalidParams)
	}
	next, err := applyToHeader(h.task, ev.event)
	if err != nil {
		return 0, fmt.Errorf("applying %s event: %w", ev.kind, err)
	}
	data, err := json.Marshal(next)
	if err != nil {
		return 0, err
	}
	version := h.version + 1
	res, err := tx.ExecContext(ctx, `UPDATE tasks SET version = ?, state = ?, status_time = ?, updated = ?, data = ?
		WHERE scope = ? AND id = ? AND version = ?`,
		version, string(next.Status.State), statusTime(next), ts.s.now().UnixNano(), string(data),
		ts.scope, string(next.ID), h.version)
	if err != nil {
		return 0, err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return 0, errors.Join(taskstore.ErrConcurrentModification, err)
	}
	if err := ts.insertEvent(ctx, tx, next.ID, version, ev); err != nil {
		return 0, err
	}
	state := next.Status.State
	if version%snapshotEvery != 0 && state != a2a.TaskStateInputRequired && !state.Terminal() {
		return version, nil
	}
	return version, ts.snapshotInTx(ctx, tx, &taskHeader{owner: h.owner, version: version, updated: h.updated, task: next})
}

// validate refuses a message or artifact update that the task of h can't be
// folded with, which would break every later read of the task. The header
// doesn't hold artifacts, so a chunk's artifact is looked up in the log.
func (ts *TaskStore) validate(ctx context.Context, tx *sql.Tx, h *taskHeader, ev a2a.Event) error {
	switch v := ev.(type) {
	case *a2a.Message:
		return validateEvent(h.task, v)
	case *a2a.TaskArtifactUpdateEvent:
		if err := validateEvent(h.task, v); err != nil {
			return err
		}
		if v.Artifact == nil || len(v.Artifact.Parts) == 0 {
			return errors.New("artifact cannot be empty")
		}
		if !v.Append {
			return nil
		}
		return ts.checkArtifact(ctx, tx, h, v.Artifact.ID)
	}
	return nil
}

// checkArtifact reports an error unless the task of h has the artifact id.
// It reads the artifact updates newest first, back to the last task event,
// which a chunk usually finds in the first one, and folds the task only
// when they don't have the artifact. The events of an unfinished task are
// all kept.
func (ts *TaskStore) checkArtifact(ctx context.Context, tx *sql.Tx, h *taskHeader, id a2a.ArtifactID) error {
	found, err := ts.artifactInLog(ctx, tx, h.task.ID, id)
	if err != nil || found {
		return err
	}
	logs, err := ts.logs(ctx, tx, []*taskHeader{h})
	if err != nil {
		return err
	}
	task, err := logs[0].fold()
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(task.Artifacts, func(a *a2a.Artifact) bool { return a != nil && a.ID == id }) {
		return fmt.Errorf("no artifact %s to append to", id)
	}
	return nil
}

// artifactInLog reports whether the artifact updates since the last task
// event of a task, or that event, have the artifact id. Events that SQLite
// can't parse don't count.
func (ts *TaskStore) artifactInLog(ctx context.Context, tx *sql.Tx, taskID a2a.TaskID, id a2a.ArtifactID) (found bool, err error) {
	rows, err := tx.QueryContext(ctx, `SELECT kind, CASE WHEN json_valid(data) THEN CASE WHEN kind = ?
			THEN json_extract(data, '$.artifact.artifactId') = ?
			ELSE EXISTS (SELECT 1 FROM json_each(data, '$.artifacts') a WHERE json_extract(a.value, '$.artifactId') = ?) END END
		FROM task_events WHERE scope = ? AND task_id = ? AND kind IN (?, ?) ORDER BY version DESC`,
		kindArtifact, string(id), string(id), ts.scope, string(taskID), kindArtifact, kindTask)
	if err != nil {
		return false, err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	for rows.Next() {
		var (
			kind  string
			match sql.NullBool
		)
		if err := rows.Scan(&kind, &match); err != nil {
			return false, err
		}
		if match.Valid && match.Bool {
			return true, nil
		}
		if kind == kindTask {
			return false, nil
		}
	}
	return false, rows.Err()
}

// snapshotEvery is how many events a task may have after its snapshot.
const snapshotEvery = 100

// snapshotInTx stores the task of h, folded from its snapshot and the events
// after it, as its snapshot at the version of h. A task which can't be folded
// keeps its events only, so that the update which led here still succeeds.
func (ts *TaskStore) snapshotInTx(ctx context.Context, tx *sql.Tx, h *taskHeader) error {
	logs, err := ts.logs(ctx, tx, []*taskHeader{h})
	if err != nil {
		return err
	}
	task, err := logs[0].fold()
	if err != nil {
		slog.Warn("folding a task for its snapshot", "task", h.task.ID, "error", err)
		return nil
	}
	return ts.putSnapshot(ctx, tx, task, h.version)
}

// putSnapshot stores task as its snapshot at version. A terminal task never
// changes again, so its snapshot replaces its events.
func (ts *TaskStore) putSnapshot(ctx context.Context, tx *sql.Tx, task *a2a.Task, version int64) error {
	data, err := json.Marshal(task)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO task_snapshots (scope, task_id, version, data) VALUES (?, ?, ?, ?)
		ON CONFLICT (scope, task_id) DO UPDATE SET version = excluded.version, data = excluded.data`,
		ts.scope, string(task.ID), version, string(data)); err != nil {
		return err
	}
	if !task.Status.State.Terminal() {
		return nil
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM task_events WHERE scope = ? AND task_id = ? AND version <= ?`,
		ts.scope, string(task.ID), version)
	return err
}

// materialize returns the full tasks of logs, with raw parts still referring
// to blobs. A terminal task without a snapshot at its version, as older
// versions of a2a-serve left them, is folded from its events once and then
// read from its snapshot. It writes, so it must not run in a read transaction.
func (ts *TaskStore) materialize(ctx context.Context, logs []*taskLog) ([]*a2a.Task, error) {
	tasks := make([]*a2a.Task, len(logs))
	for i, l := range logs {
		var err error
		if tasks[i], err = l.fold(); err != nil {
			return nil, fmt.Errorf("materializing task %s: %w", l.header.task.ID, err)
		}
		if l.header.task.Status.State.Terminal() && l.snapshotVersion != l.header.version {
			ts.snapshot(ctx, tasks[i], l.header.version)
		}
	}
	return tasks, nil
}

// snapshot stores the snapshot of a terminal task read from its events. A
// failure only costs folding the events again on the next read.
func (ts *TaskStore) snapshot(ctx context.Context, task *a2a.Task, version int64) {
	if err := ts.s.inTx(ctx, func(tx *sql.Tx) error { return ts.putSnapshot(ctx, tx, task, version) }); err != nil {
		slog.Warn("saving a task snapshot", "task", task.ID, "error", err)
	}
}

// taskLog is what a task is folded from: its snapshot, if it has one, and
// the events after it up to the version of its header.
type taskLog struct {
	header          *taskHeader
	snapshot        *a2a.Task
	snapshotVersion int64
	events          []a2a.Event
}

func (l *taskLog) fold() (*a2a.Task, error) { return fold(l.snapshot, l.events) }

// querier runs queries on the read pool or in a transaction.
type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// logs reads the logs of the tasks of headers, with one query for their
// snapshots and one for their events. A terminal task loses its events, so
// readers read the headers and logs in one transaction. CROSS JOIN makes SQLite look up the
// rows of each task, which it otherwise may find by scanning all events.
func (ts *TaskStore) logs(ctx context.Context, q querier, headers []*taskHeader) ([]*taskLog, error) {
	if len(headers) == 0 {
		return nil, nil
	}
	logs := make([]*taskLog, len(headers))
	byID := make(map[string]*taskLog, len(headers))
	args := make([]any, 0, 3*len(headers)+1)
	for i, h := range headers {
		logs[i] = &taskLog{header: h}
		byID[string(h.task.ID)] = logs[i]
		args = append(args, string(h.task.ID), h.version)
	}
	err := queryEach(ctx, q, pageValues(len(headers), 2)+`SELECT s.task_id, s.version, s.data FROM page
		CROSS JOIN task_snapshots s ON s.scope = ? AND s.task_id = page.id AND s.version <= page.v1`,
		append(args, ts.scope), func(rows *sql.Rows) error {
			var (
				id, data string
				version  int64
			)
			if err := rows.Scan(&id, &version, &data); err != nil {
				return err
			}
			task := &a2a.Task{}
			if err := json.Unmarshal([]byte(data), task); err != nil {
				return fmt.Errorf("decoding snapshot of task %s: %w", id, err)
			}
			byID[id].snapshot, byID[id].snapshotVersion = task, version
			return nil
		})
	if err != nil {
		return nil, err
	}
	args = args[:0]
	for _, l := range logs {
		args = append(args, string(l.header.task.ID), l.snapshotVersion, l.header.version)
	}
	err = queryEach(ctx, q, pageValues(len(headers), 3)+`SELECT e.task_id, e.kind, e.data FROM page
		CROSS JOIN task_events e ON e.scope = ? AND e.task_id = page.id AND e.version > page.v1 AND e.version <= page.v2
		ORDER BY e.task_id, e.version`,
		append(args, ts.scope), func(rows *sql.Rows) error {
			var id, kind, data string
			if err := rows.Scan(&id, &kind, &data); err != nil {
				return err
			}
			ev, err := decodeEvent(kind, data)
			if err != nil {
				return fmt.Errorf("task %s: %w", id, err)
			}
			byID[id].events = append(byID[id].events, ev)
			return nil
		})
	if err != nil {
		return nil, err
	}
	return logs, nil
}

// pageValues starts a query with the table page of n rows of an id and
// columns-1 numbers v1, v2 and so on, bound as parameters.
func pageValues(n, columns int) string {
	names := []string{"id"}
	for i := 1; i < columns; i++ {
		names = append(names, "v"+strconv.Itoa(i))
	}
	row := "(" + strings.TrimSuffix(strings.Repeat("?, ", columns), ", ") + ")"
	return "WITH page (" + strings.Join(names, ", ") + ") AS (VALUES " + strings.TrimSuffix(strings.Repeat(row+", ", n), ", ") + ") "
}

// queryEach runs query and calls fn for each row.
func queryEach(ctx context.Context, q querier, query string, args []any, fn func(*sql.Rows) error) error {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	for rows.Next() {
		if err := fn(rows); err != nil {
			return errors.Join(err, rows.Close())
		}
	}
	return errors.Join(rows.Err(), rows.Close())
}

// rowQuerier reads one row on the read pool or in a transaction.
type rowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// row reads the row of a task. A task of another user is reported as
// [a2a.ErrTaskNotFound] unless all is true.
func (ts *TaskStore) row(ctx context.Context, q rowQuerier, taskID a2a.TaskID, user string, all bool) (*taskHeader, error) {
	h, err := scanHeader(q.QueryRowContext(ctx, `SELECT `+headerColumns+` FROM tasks WHERE scope = ? AND id = ?`,
		ts.scope, string(taskID)))
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !all && h.owner != user) {
		return nil, a2a.ErrTaskNotFound
	}
	return h, err
}

// Header returns a task without its history and artifacts, which is what
// its row holds: the state, the status message and the owner. It sees the
// tasks that [TaskStore.Get] sees and reads none of their events.
func (ts *TaskStore) Header(ctx context.Context, taskID a2a.TaskID) (*taskstore.StoredTask, error) {
	user, all, err := ts.viewer(ctx)
	if err != nil {
		return nil, err
	}
	h, err := ts.row(ctx, ts.s.reads, taskID, user, all)
	if err != nil {
		return nil, err
	}
	if err := ts.s.loadBlobs(ctx, h.task); err != nil {
		return nil, err
	}
	return &taskstore.StoredTask{Task: h.task, Version: taskstore.TaskVersion(h.version), User: h.owner}, nil
}

// Get implements [taskstore.Store].
func (ts *TaskStore) Get(ctx context.Context, taskID a2a.TaskID) (*taskstore.StoredTask, error) {
	user, all, err := ts.viewer(ctx)
	if err != nil {
		return nil, err
	}
	var logs []*taskLog
	err = ts.s.readTx(ctx, func(tx *sql.Tx) error {
		h, err := ts.row(ctx, tx, taskID, user, all)
		if err != nil {
			return err
		}
		logs, err = ts.logs(ctx, tx, []*taskHeader{h})
		return err
	})
	if err != nil {
		return nil, err
	}
	h := logs[0].header
	tasks, err := ts.materialize(ctx, logs)
	if err != nil {
		return nil, err
	}
	task := tasks[0]
	if err := ts.s.loadBlobs(ctx, task); err != nil {
		return nil, err
	}
	return &taskstore.StoredTask{Task: task, Version: taskstore.TaskVersion(h.version), User: h.owner}, nil
}

const defaultPageSize = 50

// List implements [taskstore.Store].
func (ts *TaskStore) List(ctx context.Context, req *a2a.ListTasksRequest) (*a2a.ListTasksResponse, error) {
	resp, _, err := ts.list(ctx, req, 0, true)
	return resp, err
}

// ListWithOwners is [TaskStore.List] that also returns the owner of each
// listed task, in the order of the tasks. Its raw parts carry no bytes, so
// that showing many tasks doesn't read their attachments.
func (ts *TaskStore) ListWithOwners(ctx context.Context, req *a2a.ListTasksRequest) (*a2a.ListTasksResponse, []string, error) {
	return ts.list(ctx, req, 0, false)
}

// CutLists returns ts for A2A handlers. Its List cuts each part longer than
// [a2alimit.MaxListPart], with a note that names the task, as it reads the
// page, so that large tasks don't make the page large in memory. The
// server's own reads keep whole parts.
func (ts *TaskStore) CutLists() taskstore.Store { return cutLists{ts} }

type cutLists struct{ *TaskStore }

func (c cutLists) List(ctx context.Context, req *a2a.ListTasksRequest) (*a2a.ListTasksResponse, error) {
	resp, _, err := c.list(ctx, req, a2alimit.MaxListPart, true)
	return resp, err
}

// list lists the tasks that req selects, with parts cut to partLimit
// bytes, or whole if partLimit is 0. Raw parts carry their bytes if raw is
// true.
func (ts *TaskStore) list(ctx context.Context, req *a2a.ListTasksRequest, partLimit int, raw bool) (*a2a.ListTasksResponse, []string, error) {
	// Lists carry history only when asked, so that large messages don't
	// make every page large.
	b := listBounds{artifacts: req.IncludeArtifacts, part: partLimit}
	if req.HistoryLength != nil {
		b.history = max(*req.HistoryLength, 0)
	}
	pg, err := ts.page(ctx, req, b, true)
	if err != nil {
		return nil, nil, err
	}
	resp := &a2a.ListTasksResponse{Tasks: []*a2a.Task{}, TotalSize: pg.total, PageSize: pg.size}
	if pg.more {
		last := pg.headers[len(pg.headers)-1]
		resp.NextPageToken = encodePageToken(last.updated, string(last.task.ID))
	}
	owners := make([]string, 0, len(pg.headers))
	for i, h := range pg.headers {
		task := h.task
		if pg.tasks != nil {
			task = pg.tasks[i]
		} else {
			b.cut(task)
		}
		if task.History == nil {
			task.History = []*a2a.Message{}
		}
		owners = append(owners, h.owner)
		resp.Tasks = append(resp.Tasks, task)
	}
	if !raw {
		leaveOutBlobs(resp.Tasks...)
		return resp, owners, nil
	}
	if err := ts.s.loadBlobsUpTo(ctx, partLimit, resp.Tasks...); err != nil {
		return nil, nil, err
	}
	return resp, owners, nil
}

// listBounds are what a list returns of each task.
type listBounds struct {
	// history is how many of the latest history messages a task keeps.
	history int
	// artifacts keeps the artifacts of a task.
	artifacts bool
	// part is the most bytes of a part, or 0 for whole parts.
	part int
}

// fold returns the task of l within b.
func (b listBounds) fold(l *taskLog) (*a2a.Task, error) {
	task, err := l.fold()
	if err != nil {
		return nil, fmt.Errorf("materializing task %s: %w", l.header.task.ID, err)
	}
	if n := len(task.History); n > b.history {
		task.History = slices.Clone(task.History[n-b.history:])
	}
	if !b.artifacts {
		task.Artifacts = nil
	}
	b.cut(task)
	return task, nil
}

// cut cuts the parts of task in place to the part limit. The raw parts
// still refer to blobs; loading them skips the long ones.
func (b listBounds) cut(task *a2a.Task) {
	if b.part == 0 {
		return
	}
	cutParts := func(parts []*a2a.Part) {
		for i, p := range parts {
			parts[i] = a2alimit.CutPart(task.ID, p, b.part)
		}
	}
	// The status message may also be in the history.
	cut := map[*a2a.Message]bool{}
	for _, m := range append([]*a2a.Message{task.Status.Message}, task.History...) {
		if m != nil && !cut[m] {
			cut[m] = true
			cutParts(m.Parts)
		}
	}
	for _, a := range task.Artifacts {
		if a != nil {
			cutParts(a.Parts)
		}
	}
}

// TaskSummary is a listed task without its history and artifacts, with its
// owner and the first user message of its history. Its raw parts carry no
// bytes.
type TaskSummary struct {
	Task  *a2a.Task
	Owner string
	// Prompt is nil when the history has no user message.
	Prompt *a2a.Message
}

// ListSummaries lists the tasks that req selects as [TaskSummary] values,
// ignoring the history length and artifacts that req asks for. It reads only
// the first user message of each task, and no attachments, so that overviews
// of many tasks stay cheap.
func (ts *TaskStore) ListSummaries(ctx context.Context, req *a2a.ListTasksRequest) ([]TaskSummary, error) {
	pg, err := ts.page(ctx, req, listBounds{}, false)
	if err != nil {
		return nil, err
	}
	prompts, err := ts.prompts(ctx, pg.headers)
	if err != nil {
		return nil, err
	}
	out := make([]TaskSummary, 0, len(pg.headers))
	for i, h := range pg.headers {
		out = append(out, TaskSummary{Task: h.task, Owner: h.owner, Prompt: prompts[i]})
	}
	return out, nil
}

// firstPrompt selects the first user message of the history JSON of a task
// in table t, as the message JSON, or NULL. It skips JSON that SQLite can't
// parse, such as JSON nested deeper than its limit, which
// [TaskStore.decodedPrompt] reads instead.
const firstPrompt = `(SELECT m.value FROM json_each(CASE WHEN json_valid(t.data) THEN t.data END, '$.history') m
	WHERE json_extract(m.value, '$.role') = ? ORDER BY m.key LIMIT 1)`

// prompts returns the first user message of the history of each task of
// headers, or nil for a task without one. It looks in the snapshot, which
// holds the history up to its version, and then in the events in order.
// SQLite picks the message out of the stored JSON, so that the messages
// after it aren't read into memory. The first user message of a task never
// changes, so the log may be newer than headers, as when a task finished
// and lost its events since. Tasks with rows that SQLite can't parse get
// their message from [TaskStore.decodedPrompt].
func (ts *TaskStore) prompts(ctx context.Context, headers []*taskHeader) ([]*a2a.Message, error) {
	if len(headers) == 0 {
		return nil, nil
	}
	index := make(map[string]int, len(headers))
	args := make([]any, 0, len(headers)+7)
	for i, h := range headers {
		index[string(h.task.ID)] = i
		args = append(args, string(h.task.ID))
	}
	user := string(a2a.MessageRoleUser)
	out := make([]*a2a.Message, len(headers))
	err := queryEach(ctx, ts.s.reads, pageValues(len(headers), 1)+`SELECT page.id, COALESCE(
		(SELECT `+firstPrompt+` FROM task_snapshots t WHERE t.scope = ? AND t.task_id = page.id),
		(SELECT CASE WHEN t.kind = ? THEN (CASE WHEN NOT json_valid(t.data) THEN NULL
				WHEN json_extract(t.data, '$.role') = ? THEN t.data END)
			WHEN t.kind = ? THEN `+firstPrompt+` END AS prompt
			FROM task_events t WHERE t.scope = ? AND t.task_id = page.id AND prompt IS NOT NULL
			ORDER BY t.version LIMIT 1)
		) FROM page`,
		append(args, user, ts.scope, kindMessage, user, kindTask, user, ts.scope), func(rows *sql.Rows) error {
			var (
				id   string
				data sql.NullString
			)
			if err := rows.Scan(&id, &data); err != nil {
				return err
			}
			if !data.Valid {
				return nil
			}
			msg := &a2a.Message{}
			if err := json.Unmarshal([]byte(data.String), msg); err != nil {
				return fmt.Errorf("decoding the first message of task %s: %w", id, err)
			}
			out[index[id]] = msg
			return nil
		})
	if err != nil {
		return nil, err
	}
	var missing []any
	for i, h := range headers {
		if out[i] == nil {
			missing = append(missing, string(h.task.ID))
		}
	}
	if len(missing) == 0 {
		return out, nil
	}
	var unparsed []string
	err = queryEach(ctx, ts.s.reads, pageValues(len(missing), 1)+`SELECT page.id FROM page
		WHERE EXISTS (SELECT 1 FROM task_snapshots t WHERE t.scope = ? AND t.task_id = page.id AND NOT json_valid(t.data))
		OR EXISTS (SELECT 1 FROM task_events t WHERE t.scope = ? AND t.task_id = page.id AND t.kind IN (?, ?) AND NOT json_valid(t.data))`,
		append(missing, ts.scope, ts.scope, kindMessage, kindTask), func(rows *sql.Rows) error {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			unparsed = append(unparsed, id)
			return nil
		})
	if err != nil {
		return nil, err
	}
	for _, id := range unparsed {
		if out[index[id]], err = ts.decodedPrompt(ctx, id); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// decodedPrompt is [TaskStore.prompts] for one task, decoded in Go, which
// reads JSON that SQLite can't. It reads the whole snapshot and events of
// the task, so it's only for the rare task that needs it.
func (ts *TaskStore) decodedPrompt(ctx context.Context, id string) (*a2a.Message, error) {
	var prompt *a2a.Message
	err := queryEach(ctx, ts.s.reads, `SELECT data FROM task_snapshots WHERE scope = ? AND task_id = ?`,
		[]any{ts.scope, id}, func(rows *sql.Rows) error {
			var data string
			if err := rows.Scan(&data); err != nil {
				return err
			}
			task := &a2a.Task{}
			if err := json.Unmarshal([]byte(data), task); err != nil {
				return fmt.Errorf("decoding snapshot of task %s: %w", id, err)
			}
			prompt = firstUserMessage(task.History)
			return nil
		})
	if err != nil || prompt != nil {
		return prompt, err
	}
	err = queryEach(ctx, ts.s.reads, `SELECT kind, data FROM task_events WHERE scope = ? AND task_id = ? AND kind IN (?, ?) ORDER BY version`,
		[]any{ts.scope, id, kindMessage, kindTask}, func(rows *sql.Rows) error {
			var kind, data string
			if err := rows.Scan(&kind, &data); err != nil {
				return err
			}
			if prompt != nil {
				return nil
			}
			ev, err := decodeEvent(kind, data)
			if err != nil {
				return fmt.Errorf("task %s: %w", id, err)
			}
			switch v := ev.(type) {
			case *a2a.Message:
				prompt = firstUserMessage([]*a2a.Message{v})
			case *a2a.Task:
				prompt = firstUserMessage(v.History)
			}
			return nil
		})
	return prompt, err
}

func firstUserMessage(history []*a2a.Message) *a2a.Message {
	for _, m := range history {
		if m != nil && m.Role == a2a.MessageRoleUser {
			return m
		}
	}
	return nil
}

// taskPage is a page of listed tasks.
type taskPage struct {
	size    int
	total   int
	more    bool
	headers []*taskHeader
	// tasks is nil unless the page was read with history or artifacts.
	tasks []*a2a.Task
}

// page reads the page of tasks that req selects, and counts all of them if
// count is true. It folds the tasks within b if b asks for history or
// artifacts, one task at a time, so that the page holds at most one whole
// task.
func (ts *TaskStore) page(ctx context.Context, req *a2a.ListTasksRequest, b listBounds, count bool) (*taskPage, error) {
	user, all, err := ts.viewer(ctx)
	if err != nil {
		return nil, err
	}
	pageSize := req.PageSize
	if pageSize == 0 {
		pageSize = defaultPageSize
	}
	if pageSize < 1 || pageSize > 100 {
		return nil, fmt.Errorf("page size must be between 1 and 100 inclusive, got %d: %w", pageSize, a2a.ErrInvalidRequest)
	}

	where := []string{"scope = ?"}
	args := []any{ts.scope}
	if !all {
		where = append(where, "owner = ?")
		args = append(args, user)
	}
	if req.ContextID != "" {
		where = append(where, "context_id = ?")
		args = append(args, req.ContextID)
	}
	if req.Status != a2a.TaskStateUnspecified {
		where = append(where, "state = ?")
		args = append(args, string(req.Status))
	}
	if req.StatusTimestampAfter != nil {
		where = append(where, "status_time >= ?")
		args = append(args, req.StatusTimestampAfter.UnixNano())
	}
	filter := strings.Join(where, " AND ")

	pg := &taskPage{size: pageSize}
	err = ts.s.readTx(ctx, func(tx *sql.Tx) error {
		if count {
			if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM tasks WHERE "+filter, args...).Scan(&pg.total); err != nil {
				return err
			}
		}
		pageWhere, pageArgs := filter, args
		if req.PageToken != "" {
			updated, id, err := decodePageToken(req.PageToken)
			if err != nil {
				return err
			}
			pageWhere += " AND (updated < ? OR (updated = ? AND id > ?))"
			pageArgs = append(append([]any{}, args...), updated, updated, id)
		}
		err := queryEach(ctx, tx, "SELECT "+headerColumns+" FROM tasks WHERE "+pageWhere+" ORDER BY updated DESC, id LIMIT ?",
			append(pageArgs, pageSize+1), func(rows *sql.Rows) error {
				h, err := scanHeader(rows)
				pg.headers = append(pg.headers, h)
				return err
			})
		if err != nil {
			return err
		}
		if pg.more = len(pg.headers) > pageSize; pg.more {
			pg.headers = pg.headers[:pageSize]
		}
		if b.history == 0 && !b.artifacts {
			return nil
		}
		pg.tasks = make([]*a2a.Task, len(pg.headers))
		for i, h := range pg.headers {
			logs, err := ts.logs(ctx, tx, []*taskHeader{h})
			if err != nil {
				return err
			}
			if pg.tasks[i], err = b.fold(logs[0]); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return pg, nil
}

func encodePageToken(updated int64, id string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(updated, 10) + "|" + id))
}

func decodePageToken(tok string) (int64, string, error) {
	raw, err := base64.RawURLEncoding.DecodeString(tok)
	if err != nil {
		return 0, "", fmt.Errorf("invalid page token: %w", a2a.ErrInvalidRequest)
	}
	ts, id, ok := strings.Cut(string(raw), "|")
	updated, err := strconv.ParseInt(ts, 10, 64)
	if !ok || err != nil {
		return 0, "", fmt.Errorf("invalid page token: %w", a2a.ErrInvalidRequest)
	}
	return updated, id, nil
}

// InterruptedKey is the status message metadata that marks a task which
// failed because the server stopped or restarted before it finished.
const InterruptedKey = agentrun.InterruptedKey

// Interrupted reports whether the server stopped or restarted before task
// finished.
func Interrupted(task *a2a.Task) bool {
	if task == nil || task.Status.State != a2a.TaskStateFailed || task.Status.Message == nil {
		return false
	}
	v, _ := task.Status.Message.Metadata[InterruptedKey].(bool)
	return v
}

// CheckNotFailed refuses a message to a failed task, such as one whose
// agent stopped or whose server restarted, and says what to do, since
// a2a-go reports only that the task is in a terminal state. Tasks the
// caller can't see pass, for the handler to report.
func (ts *TaskStore) CheckNotFailed(ctx context.Context, id a2a.TaskID) error {
	stored, err := ts.Header(ctx, id)
	if errors.Is(err, a2a.ErrTaskNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("checking task %s: %w", id, err)
	}
	if stored.Task.Status.State != a2a.TaskStateFailed {
		return nil
	}
	why := ""
	if Interrupted(stored.Task) {
		why = " because the server stopped or restarted before it finished"
	}
	return fmt.Errorf("%w: task %s failed%s; send the message again without the task ID", a2a.ErrUnsupportedOperation, id, why)
}

// terminalStates returns the states a task never leaves, as arguments for the
// four placeholders of a `state IN (?, ?, ?, ?)` filter.
func terminalStates() []any {
	return []any{string(a2a.TaskStateCompleted), string(a2a.TaskStateFailed), string(a2a.TaskStateCanceled), string(a2a.TaskStateRejected)}
}

// terminalStatesSQL is the list of [terminalStates] as SQL literals. Queries
// of unfinished tasks spell it out, since SQLite uses the partial index
// tasks_unfinished only for a filter that matches its own.
const terminalStatesSQL = `('` + string(a2a.TaskStateCompleted) + `', '` + string(a2a.TaskStateFailed) + `', '` +
	string(a2a.TaskStateCanceled) + `', '` + string(a2a.TaskStateRejected) + `')`

// FailUnfinished marks every task of the scope which isn't in a terminal
// state as failed with reason, except the ones keep keeps. Executions don't
// survive a restart, so such tasks would otherwise never finish.
func (ts *TaskStore) FailUnfinished(ctx context.Context, reason string, keep func(*a2a.Task) bool) (int, error) {
	rows, err := ts.s.reads.QueryContext(ctx, `SELECT `+headerColumns+` FROM tasks WHERE scope = ? AND state NOT IN `+terminalStatesSQL, ts.scope)
	if err != nil {
		return 0, err
	}
	var pending []*taskHeader
	for rows.Next() {
		h, err := scanHeader(rows)
		if err != nil {
			return 0, errors.Join(err, rows.Close())
		}
		if keep != nil && keep(h.task) {
			continue
		}
		pending = append(pending, h)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return 0, err
	}
	now := ts.s.now()
	for _, h := range pending {
		msg := a2a.NewMessageForTask(a2a.MessageRoleAgent, h.task, a2a.NewTextPart(reason))
		msg.Metadata = map[string]any{InterruptedKey: true}
		ev, err := encodeEvent(&a2a.TaskStatusUpdateEvent{
			TaskID:    h.task.ID,
			ContextID: h.task.ContextID,
			Status:    a2a.TaskStatus{State: a2a.TaskStateFailed, Message: msg, Timestamp: &now},
		})
		if err != nil {
			return 0, err
		}
		if err := ts.s.inTx(ctx, func(tx *sql.Tx) error {
			_, err := ts.append(ctx, tx, h, ev)
			return err
		}); err != nil {
			return 0, err
		}
	}
	return len(pending), nil
}

// UnfinishedOf returns the IDs of the tasks of the scope that user owns and
// that aren't in a terminal state.
func (ts *TaskStore) UnfinishedOf(ctx context.Context, user string) ([]a2a.TaskID, error) {
	return ts.unfinished(ctx, `owner = ?`, user)
}

// UnfinishedIn returns the unfinished tasks of the conversations that run
// in the agent process of agentKey.
func (ts *TaskStore) UnfinishedIn(ctx context.Context, agentKey string) ([]a2a.TaskID, error) {
	return ts.unfinished(ctx, `context_id IN (SELECT context_id FROM sessions WHERE agent_key = ? AND agent_key != '')`, agentKey)
}

// UnfinishedRemoved returns the IDs of the tasks of the scope that
// [Store.DeletePairing] deletes with u and that aren't in a terminal state.
func (ts *TaskStore) UnfinishedRemoved(ctx context.Context, u PairingUser) ([]a2a.TaskID, error) {
	where, args := removedTasks(u)
	return ts.unfinished(ctx, where, args...)
}

// unfinishedQuery selects the IDs of the unfinished tasks of a scope that
// match where.
func unfinishedQuery(where string) string {
	return `SELECT id FROM tasks WHERE scope = ? AND ` + where + ` AND state NOT IN ` + terminalStatesSQL
}

func (ts *TaskStore) unfinished(ctx context.Context, where string, args ...any) ([]a2a.TaskID, error) {
	rows, err := ts.s.reads.QueryContext(ctx, unfinishedQuery(where), append([]any{ts.scope}, args...)...)
	if err != nil {
		return nil, err
	}
	defer closeRows(rows)
	var out []a2a.TaskID
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, a2a.TaskID(id))
	}
	return out, rows.Err()
}

// LatestInContext returns the most recently updated task of a context.
func (ts *TaskStore) LatestInContext(ctx context.Context, contextID string) (*a2a.Task, error) {
	var logs []*taskLog
	err := ts.s.readTx(ctx, func(tx *sql.Tx) error {
		h, err := scanHeader(tx.QueryRowContext(ctx, `SELECT `+headerColumns+` FROM tasks WHERE scope = ? AND context_id = ? ORDER BY updated DESC LIMIT 1`,
			ts.scope, contextID))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		logs, err = ts.logs(ctx, tx, []*taskHeader{h})
		return err
	})
	if err != nil {
		return nil, err
	}
	tasks, err := ts.materialize(ctx, logs)
	if err != nil {
		return nil, err
	}
	if err := ts.s.loadBlobs(ctx, tasks[0]); err != nil {
		return nil, err
	}
	return tasks[0], nil
}

// LatestStateInContext returns the ID and state of the most recently
// updated task of a context, without loading the task.
func (ts *TaskStore) LatestStateInContext(ctx context.Context, contextID string) (a2a.TaskID, a2a.TaskState, error) {
	var id, state string
	err := ts.s.reads.QueryRowContext(ctx, `SELECT id, state FROM tasks WHERE scope = ? AND context_id = ? ORDER BY updated DESC LIMIT 1`,
		ts.scope, contextID).Scan(&id, &state)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", ErrNotFound
	}
	if err != nil {
		return "", "", err
	}
	return a2a.TaskID(id), a2a.TaskState(state), nil
}

// ContextStarter returns the owner of the oldest stored task of a context,
// or [ErrNotFound] if the context has no tasks.
func (ts *TaskStore) ContextStarter(ctx context.Context, contextID string) (string, error) {
	var owner string
	err := ts.s.reads.QueryRowContext(ctx, `SELECT owner FROM tasks WHERE scope = ? AND context_id = ? ORDER BY rowid LIMIT 1`,
		ts.scope, contextID).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return owner, err
}

// CheckConversation refuses a message of caller into the conversation
// contextID that someone else started. An empty or unknown context passes.
func (ts *TaskStore) CheckConversation(ctx context.Context, caller, contextID string) error {
	if contextID == "" {
		return nil
	}
	starter, err := ts.ContextStarter(ctx, contextID)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("checking conversation %s: %w", contextID, err)
	}
	if starter != caller {
		return fmt.Errorf("%w: conversation %s belongs to someone else; leave out the context ID to start a new one", a2a.ErrUnauthorized, contextID)
	}
	return nil
}

// MaxCountedTurns is how many tasks of a context [TaskStore.ContextSummary]
// counts at most.
const MaxCountedTurns = 999

// ContextSummary is what a list of conversations shows of a context.
type ContextSummary struct {
	// Turns counts its tasks, up to MaxCountedTurns+1.
	Turns int
	// Prompt is the first user message of its oldest task, or nil.
	Prompt *a2a.Message
}

// ContextSummary returns the summary of a context, without turns if it has
// no tasks.
func (ts *TaskStore) ContextSummary(ctx context.Context, contextID string) (ContextSummary, error) {
	var sum ContextSummary
	err := ts.s.reads.QueryRowContext(ctx, `SELECT COUNT(*) FROM (SELECT 1 FROM tasks WHERE scope = ? AND context_id = ? LIMIT ?)`,
		ts.scope, contextID, MaxCountedTurns+1).Scan(&sum.Turns)
	if err != nil || sum.Turns == 0 {
		return sum, err
	}
	h, err := scanHeader(ts.s.reads.QueryRowContext(ctx, `SELECT `+headerColumns+` FROM tasks WHERE scope = ? AND context_id = ? ORDER BY rowid LIMIT 1`,
		ts.scope, contextID))
	if errors.Is(err, sql.ErrNoRows) {
		return sum, nil
	}
	if err != nil {
		return ContextSummary{}, err
	}
	prompts, err := ts.prompts(ctx, []*taskHeader{h})
	if err != nil {
		return ContextSummary{}, err
	}
	sum.Prompt = prompts[0]
	return sum, nil
}

// TaskCounts returns the number of tasks of the scope per state.
func (ts *TaskStore) TaskCounts(ctx context.Context) (map[a2a.TaskState]int, error) {
	rows, err := ts.s.reads.QueryContext(ctx, `SELECT state, COUNT(*) FROM tasks WHERE scope = ? GROUP BY state`, ts.scope)
	if err != nil {
		return nil, err
	}
	defer closeRows(rows)
	out := map[a2a.TaskState]int{}
	for rows.Next() {
		var (
			state string
			n     int
		)
		if err := rows.Scan(&state, &n); err != nil {
			return nil, err
		}
		out[a2a.TaskState(state)] = n
	}
	return out, rows.Err()
}

func closeRows(rows *sql.Rows) {
	if err := rows.Close(); err != nil {
		slog.Warn("closing rows", "error", err)
	}
}

func unixTime(ns int64) time.Time {
	if ns == 0 {
		return time.Time{}
	}
	return time.Unix(0, ns)
}
