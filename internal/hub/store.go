package hub

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// HistoryLength is how many reports the hub keeps per machine, newest first.
const HistoryLength = 50

var (
	ErrMachineExists  = errors.New("a machine with this id exists")
	ErrUnknownMachine = errors.New("no machine has this id")
	ErrUnknownCode    = errors.New("no machine waits for this install code, or it expired")
)

// Machine is one enrolled machine: an account on a computer, since aqt-rig sets up one home
// folder.
type Machine struct {
	ID string `json:"id"`
	// Profile is passed to init with --profile; empty lets init pick.
	Profile   string    `json:"profile,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	CreatedBy string    `json:"created_by"`
	// TokenHash is the hex SHA-256 of the report token. It is empty until the install script
	// was fetched, and a new fetch replaces it.
	TokenHash string    `json:"token_hash,omitempty"`
	Install   *Install  `json:"install,omitempty"`
	Last      *Received `json:"last,omitempty"`
	History   []Entry   `json:"history"`
}

// Install is an install command that was handed out and has not led to a report yet.
type Install struct {
	CodeHash  string     `json:"code_hash"`
	ExpiresAt time.Time  `json:"expires_at"`
	FetchedAt *time.Time `json:"fetched_at,omitempty"`
}

// Received is the last report, as the machine sent it.
type Received struct {
	At        time.Time       `json:"at"`
	Event     string          `json:"event"`
	Source    string          `json:"source"`
	UserAgent string          `json:"user_agent"`
	Body      json.RawMessage `json:"body"`
}

// Entry is one report in the history, reduced to what the list shows.
type Entry struct {
	At      time.Time `json:"at"`
	Event   string    `json:"event"`
	Source  string    `json:"source"`
	Health  Health    `json:"health"`
	Summary string    `json:"summary"`
}

type storeData struct {
	Machines map[string]*Machine `json:"machines"`
}

// Store keeps every machine in one JSON file, written whole on each change. A fleet is a few
// dozen machines, so a database would add nothing but a dependency.
type Store struct {
	mu    sync.Mutex
	path  string
	data  storeData
	saved []byte
}

// OpenStore reads hub.json in dir, or starts empty when there is none.
func OpenStore(dir string) (*Store, error) {
	s := &Store{path: filepath.Join(dir, "hub.json"), data: storeData{Machines: map[string]*Machine{}}}
	raw, err := os.ReadFile(s.path)
	if errors.Is(err, fs.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the hub's data: %w", err)
	}
	if err := json.Unmarshal(raw, &s.data); err != nil {
		return nil, fmt.Errorf("read %s: %w", s.path, err)
	}
	if s.data.Machines == nil {
		s.data.Machines = map[string]*Machine{}
	}
	s.saved = raw
	return s, nil
}

// update changes the data and writes it. When the write fails, the data is what it was before.
func (s *Store) update(change func(d *storeData) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := change(&s.data); err != nil {
		s.restore()
		return err
	}
	raw, err := json.MarshalIndent(s.data, "", "  ")
	if err != nil {
		s.restore()
		return fmt.Errorf("encode the hub's data: %w", err)
	}
	if err := writeAtomic(s.path, raw); err != nil {
		s.restore()
		return err
	}
	s.saved = raw
	return nil
}

func (s *Store) restore() {
	s.data = storeData{Machines: map[string]*Machine{}}
	if s.saved != nil {
		// The bytes were written by this store, so they decode.
		_ = json.Unmarshal(s.saved, &s.data)
	}
}

func writeAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create the data folder: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".hub-*.json")
	if err != nil {
		return fmt.Errorf("write the hub's data: %w", err)
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write the hub's data: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write the hub's data: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("write the hub's data: %w", err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("write the hub's data: %w", err)
	}
	return nil
}

func clone(m *Machine) Machine {
	c := *m
	if m.Install != nil {
		i := *m.Install
		c.Install = &i
	}
	if m.Last != nil {
		l := *m.Last
		l.Body = slices.Clone(m.Last.Body)
		c.Last = &l
	}
	c.History = slices.Clone(m.History)
	return c
}

// Machines lists every machine, sorted by id.
func (s *Store) Machines() []Machine {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Machine, 0, len(s.data.Machines))
	for _, m := range s.data.Machines {
		out = append(out, clone(m))
	}
	slices.SortFunc(out, func(a, b Machine) int { return strings.Compare(a.ID, b.ID) })
	return out
}

// Machine returns one machine.
func (s *Store) Machine(id string) (Machine, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, ok := s.data.Machines[id]
	if !ok {
		return Machine{}, false
	}
	return clone(m), true
}

// Add enrolls a machine with an install code.
func (s *Store) Add(m Machine) error {
	return s.update(func(d *storeData) error {
		if _, ok := d.Machines[m.ID]; ok {
			return ErrMachineExists
		}
		m.History = []Entry{}
		d.Machines[m.ID] = &m
		return nil
	})
}

// Delete removes a machine; its token stops working at once.
func (s *Store) Delete(id string) error {
	return s.update(func(d *storeData) error {
		if _, ok := d.Machines[id]; !ok {
			return ErrUnknownMachine
		}
		delete(d.Machines, id)
		return nil
	})
}

// SetInstall hands out a new install code for a machine. The token stays valid until the
// script is fetched.
func (s *Store) SetInstall(id string, install Install) error {
	return s.update(func(d *storeData) error {
		m, ok := d.Machines[id]
		if !ok {
			return ErrUnknownMachine
		}
		m.Install = &install
		return nil
	})
}

// TakeInstall finds the machine an unexpired install code belongs to and gives it a new token.
// The code keeps working until it expires or the machine reports, so a run that failed half way
// can fetch the script again; each fetch replaces the token of the one before.
func (s *Store) TakeInstall(codeHash, tokenHash string, now time.Time) (Machine, error) {
	var out Machine
	err := s.update(func(d *storeData) error {
		for _, m := range d.Machines {
			if m.Install == nil || m.Install.CodeHash != codeHash {
				continue
			}
			if !now.Before(m.Install.ExpiresAt) {
				return ErrUnknownCode
			}
			at := now
			m.Install.FetchedAt = &at
			m.TokenHash = tokenHash
			out = clone(m)
			return nil
		}
		return ErrUnknownCode
	})
	return out, err
}

// MachineByToken finds the machine a report token belongs to.
func (s *Store) MachineByToken(tokenHash string) (Machine, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, m := range s.data.Machines {
		if m.TokenHash != "" && m.TokenHash == tokenHash {
			return clone(m), true
		}
	}
	return Machine{}, false
}

// Record saves a report as the machine's last and adds it to its history. The first report
// ends the install code.
func (s *Store) Record(id string, r Received, e Entry) error {
	return s.update(func(d *storeData) error {
		m, ok := d.Machines[id]
		if !ok {
			return ErrUnknownMachine
		}
		m.Last = &r
		m.Install = nil
		m.History = append([]Entry{e}, m.History...)
		if len(m.History) > HistoryLength {
			m.History = m.History[:HistoryLength]
		}
		return nil
	})
}
