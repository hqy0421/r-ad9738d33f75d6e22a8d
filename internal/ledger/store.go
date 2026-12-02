// Package ledger serializes changes to one local durable settlement ledger.
package ledger

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"fareweave/internal/catalog"
	"fareweave/internal/clearing"
	"fareweave/internal/events"
	"fareweave/internal/refund"
)

const formatVersion = 1

type State struct {
	Format     int                       `json:"format"`
	FirstCycle string                    `json:"first_cycle"`
	Revision   uint64                    `json:"revision"`
	Catalog    catalog.Catalog           `json:"catalog"`
	Taps       map[string]events.Tap     `json:"taps"`
	Refunds    map[string]refund.Voucher `json:"refunds"`
	Closed     []clearing.Snapshot       `json:"closed"`
}

// Store coordinates requests within one process. Give each server its own file.
type Store struct {
	mu    sync.RWMutex
	path  string
	state State
}

func Open(path, firstCycle string) (*Store, error) {
	if !clearing.ValidCycle(firstCycle) {
		return nil, errors.New("first cycle must be YYYY-MM")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	s := &Store{path: path}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		s.state = State{
			Format: formatVersion, FirstCycle: firstCycle, Catalog: catalog.New(),
			Taps: make(map[string]events.Tap), Refunds: make(map[string]refund.Voucher),
			Closed: []clearing.Snapshot{},
		}
		if err := s.write(s.state); err != nil {
			return nil, err
		}
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, &s.state); err != nil {
		return nil, fmt.Errorf("read ledger: %w", err)
	}
	if s.state.Format != formatVersion || s.state.FirstCycle != firstCycle ||
		s.state.Catalog.Aliases == nil || s.state.Catalog.Runs == nil || s.state.Taps == nil || s.state.Closed == nil {
		return nil, errors.New("ledger format, first cycle or required sections do not match")
	}
	// Ledgers written before refunds existed omit the section; treat it as empty.
	if s.state.Refunds == nil {
		s.state.Refunds = make(map[string]refund.Voucher)
	}
	expected := firstCycle
	for _, snapshot := range s.state.Closed {
		if snapshot.Cycle != expected || snapshot.ClosedAt.IsZero() || snapshot.SourceRevision >= s.state.Revision {
			return nil, errors.New("ledger contains an inconsistent cycle history")
		}
		expected = clearing.NextCycle(expected)
	}
	return s, nil
}

func copyState(state State) (State, error) {
	var copy State
	data, err := json.Marshal(state)
	if err == nil {
		err = json.Unmarshal(data, &copy)
	}
	return copy, err
}

func (s *Store) Read() (State, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return copyState(s.state)
}

// Update commits a changed copy only after that copy can be written in full.
func (s *Store) Update(apply func(*State) (bool, error)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next, err := copyState(s.state)
	if err != nil {
		return err
	}
	changed, err := apply(&next)
	if err != nil || !changed {
		return err
	}
	next.Revision++
	if err := s.write(next); err != nil {
		return err
	}
	s.state = next
	return nil
}

func (s *Store) write(state State) error {
	temp, err := os.CreateTemp(filepath.Dir(s.path), ".fareweave-*")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())

	err = json.NewEncoder(temp).Encode(state)
	if err == nil {
		err = temp.Sync()
	}
	closeErr := temp.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(temp.Name(), s.path)
}
