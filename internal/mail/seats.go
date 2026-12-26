package mail

// seats.json: this computer's seats (tether mail seat add|bind|list|remove
// writes it, the node reads it before each poll by its modification time).

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/Miks221/tether-public/internal/fsutil"
)

// Seat is one of this computer's seats in the mailbox.
type Seat struct {
	Name         string `json:"name"`
	Host         string `json:"host"`                   // kiro, cursor or codex
	KeyFile      string `json:"key_file"`               // the seat's key (0600)
	Conversation string `json:"conversation,omitempty"` // the conversation a wake goes to (Kiro)
}

// Seats is seats.json.
type Seats struct {
	Seats []Seat `json:"seats"`
}

// LoadSeats reads seats.json; a missing file is no seats.
func LoadSeats(path string) (Seats, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return Seats{}, nil
	}
	if err != nil {
		return Seats{}, err
	}
	var s Seats
	if err := json.Unmarshal(raw, &s); err != nil {
		return Seats{}, fmt.Errorf("mail: %s is not seats.json: %w", filepath.Base(path), err)
	}
	return s, nil
}

// Save writes seats.json atomically, mode 0600.
func (s Seats) Save(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(path, append(raw, '\n'), 0o600)
}

// Find returns the seat called name.
func (s Seats) Find(name string) (Seat, bool) {
	i := slices.IndexFunc(s.Seats, func(x Seat) bool { return x.Name == name })
	if i < 0 {
		return Seat{}, false
	}
	return s.Seats[i], true
}

// Put adds or replaces a seat.
func (s *Seats) Put(seat Seat) {
	if i := slices.IndexFunc(s.Seats, func(x Seat) bool { return x.Name == seat.Name }); i >= 0 {
		s.Seats[i] = seat
		return
	}
	s.Seats = append(s.Seats, seat)
}

// Remove drops a seat; false when there was none.
func (s *Seats) Remove(name string) bool {
	i := slices.IndexFunc(s.Seats, func(x Seat) bool { return x.Name == name })
	if i < 0 {
		return false
	}
	s.Seats = slices.Delete(s.Seats, i, i+1)
	return true
}
