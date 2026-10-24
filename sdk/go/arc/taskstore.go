package arc

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv/taskstore"
)

// keepTasks bounds a store: past it, the oldest finished tasks are forgotten (and their files).
const keepTasks = 1000

// tasks is the task store a Server's a2asrv handler keeps its tasks in (contract 0.3, §3a). With a
// workspace, each task is also a JSON file under <workspace>/.arc/tasks, so a task outlives the
// process: a hibernated session resumes with its finished tasks still answerable, and a task the
// process was running when it stopped is failed on the way back, saying why. A workspace it
// cannot write costs durability, never a turn. Memory is bounded at keepTasks.
type tasks struct {
	mu    sync.Mutex
	byID  map[a2a.TaskID]*storedTask
	dir   string
	clock func() time.Time
}

type storedTask struct {
	Task    *a2a.Task             `json:"task"`
	Version taskstore.TaskVersion `json:"version"`
	Updated time.Time             `json:"updated"`
}

var _ taskstore.Store = (*tasks)(nil)

func newTasks(workspace string) *tasks {
	s := &tasks{byID: map[a2a.TaskID]*storedTask{}, clock: time.Now}
	if workspace == "" {
		return s
	}
	dir := filepath.Join(workspace, ".arc", "tasks")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		log.Printf("arc: tasks kept in memory only: %s is not writable (%v)", dir, err)
		return s
	}
	s.dir = dir
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		var st storedTask
		if json.Unmarshal(raw, &st) != nil || st.Task == nil {
			continue
		}
		if !st.Task.Status.State.Terminal() {
			// The process that ran it is gone, and with it the work.
			msg := a2a.NewMessage(a2a.MessageRoleAgent, a2a.NewTextPart("the harness restarted while this task was running"))
			msg.TaskID, msg.ContextID = st.Task.ID, st.Task.ContextID
			now := s.clock()
			st.Task.Status = a2a.TaskStatus{State: a2a.TaskStateFailed, Message: msg, Timestamp: &now}
			st.Version++
			st.Updated = now
			s.save(&st)
		}
		s.byID[st.Task.ID] = &st
	}
	return s
}

func (s *tasks) save(st *storedTask) {
	if s.dir == "" {
		return
	}
	raw, err := json.Marshal(st)
	if err != nil {
		return
	}
	path := filepath.Join(s.dir, string(st.Task.ID)+".json")
	tmp := path + ".tmp"
	if os.WriteFile(tmp, raw, 0o600) == nil {
		_ = os.Rename(tmp, path)
	}
}

func clone(t *a2a.Task) (*a2a.Task, error) {
	raw, err := json.Marshal(t)
	if err != nil {
		return nil, err
	}
	var out a2a.Task
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// evict forgets the oldest finished tasks past keepTasks. Called with mu held.
func (s *tasks) evict() {
	if len(s.byID) <= keepTasks {
		return
	}
	var done []*storedTask
	for _, st := range s.byID {
		if st.Task.Status.State.Terminal() {
			done = append(done, st)
		}
	}
	sort.Slice(done, func(i, j int) bool { return done[i].Updated.Before(done[j].Updated) })
	for _, st := range done[:min(len(done), len(s.byID)-keepTasks)] {
		delete(s.byID, st.Task.ID)
		if s.dir != "" {
			_ = os.Remove(filepath.Join(s.dir, string(st.Task.ID)+".json"))
		}
	}
}

// Create implements taskstore.Store.
func (s *tasks) Create(_ context.Context, task *a2a.Task) (taskstore.TaskVersion, error) {
	if task == nil || task.ID == "" {
		return taskstore.TaskVersionMissing, fmt.Errorf("a task needs an id: %w", a2a.ErrInvalidRequest)
	}
	cp, err := clone(task)
	if err != nil {
		return taskstore.TaskVersionMissing, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.byID[task.ID]; ok {
		return taskstore.TaskVersionMissing, taskstore.ErrTaskAlreadyExists
	}
	st := &storedTask{Task: cp, Version: 1, Updated: s.clock()}
	s.byID[task.ID] = st
	s.save(st)
	s.evict()
	return st.Version, nil
}

// Update implements taskstore.Store.
func (s *tasks) Update(_ context.Context, req *taskstore.UpdateRequest) (taskstore.TaskVersion, error) {
	if req == nil || req.Task == nil {
		return taskstore.TaskVersionMissing, fmt.Errorf("an update needs a task: %w", a2a.ErrInvalidRequest)
	}
	cp, err := clone(req.Task)
	if err != nil {
		return taskstore.TaskVersionMissing, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.byID[req.Task.ID]
	if !ok {
		return taskstore.TaskVersionMissing, a2a.ErrTaskNotFound
	}
	if req.PrevVersion != taskstore.TaskVersionMissing && cur.Version != req.PrevVersion {
		return taskstore.TaskVersionMissing, taskstore.ErrConcurrentModification
	}
	st := &storedTask{Task: cp, Version: cur.Version + 1, Updated: s.clock()}
	s.byID[req.Task.ID] = st
	s.save(st)
	return st.Version, nil
}

// Get implements taskstore.Store.
func (s *tasks) Get(_ context.Context, taskID a2a.TaskID) (*taskstore.StoredTask, error) {
	s.mu.Lock()
	st, ok := s.byID[taskID]
	s.mu.Unlock()
	if !ok {
		return nil, a2a.ErrTaskNotFound
	}
	cp, err := clone(st.Task)
	if err != nil {
		return nil, err
	}
	return &taskstore.StoredTask{Task: cp, Version: st.Version}, nil
}

// List implements taskstore.Store. Listing tasks takes an authenticated caller (a2a-go's own
// store refuses it the same way): a harness's callers are the platform's, who list nothing here.
func (s *tasks) List(context.Context, *a2a.ListTasksRequest) (*a2a.ListTasksResponse, error) {
	return nil, a2a.ErrUnauthenticated
}
