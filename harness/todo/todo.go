package todo

import (
	"ceraa/harness/goal"
)

// Todo is the plan item. The record lives on the goal now, so the type is the
// goal's: this alias keeps every existing caller compiling against it.
type Todo = goal.Todo

// Store reads and writes the plan carried by the goal record.
//
// The plan used to live in its own <id>.todos.json sidecar, which nothing ever
// read back to the model: a todowrite answered with a count, and the plan was
// invisible from then on. Carrying it on the goal makes get_goal the single
// place a plan is both written and read. The sidecar handling is gone; the
// goal record is the plan's only home.
type Store struct {
	goals *goal.Store
}

func New(dir string) (*Store, error) {
	store, err := goal.New(dir)
	if err != nil {
		return nil, err
	}
	return &Store{goals: store}, nil
}

// Load returns the plan for the session.
func (s *Store) Load(sessionID string) ([]Todo, error) {
	current, exists, err := s.goals.Load(goal.SessionKey(sessionID))
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, nil
	}
	return current.Todos, nil
}

// Save persists the plan onto the goal record, leaving the objective, status
// and counters untouched.
func (s *Store) Save(sessionID string, todos []Todo) error {
	current, _, err := s.goals.Load(goal.SessionKey(sessionID))
	if err != nil {
		return err
	}
	current.Todos = todos
	_, err = s.goals.Save(goal.SessionKey(sessionID), current)
	return err
}

// Update sets a single item status, matched by content.
func (s *Store) Update(sessionID, content string, status goal.TodoStatus) error {
	todos, err := s.Load(sessionID)
	if err != nil {
		return err
	}
	for i := range todos {
		if todos[i].Content == content {
			todos[i].Status = goal.NormalizeTodoStatus(status)
			return s.Save(sessionID, todos)
		}
	}
	return nil
}
