package mail

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"
)

// Participant is one entry of the roster.
type Participant struct {
	Name      string `json:"name"`
	Kind      string `json:"kind"`           // cloud or seat
	Host      string `json:"host,omitempty"` // a seat's host: kiro, cursor or codex
	Intro     string `json:"intro"`
	KeySHA256 string `json:"-"`
	Created   int64  `json:"created"`
	Removed   int64  `json:"removed,omitempty"`
}

const (
	KindCloud = "cloud"
	KindSeat  = "seat"
	maxIntro  = 280
)

func scanParticipant(row interface{ Scan(...any) error }) (Participant, error) {
	var p Participant
	var host sql.NullString
	var removed sql.NullInt64
	err := row.Scan(&p.Name, &p.Kind, &host, &p.Intro, &p.KeySHA256, &p.Created, &removed)
	p.Host, p.Removed = host.String, removed.Int64
	return p, err
}

const participantCols = `name, kind, host, intro, key_sha256, created_at, removed_at`

// active returns a participant that has not been removed.
func activeParticipant(q interface {
	QueryRow(string, ...any) *sql.Row
}, name string) (Participant, error) {
	p, err := scanParticipant(q.QueryRow(`SELECT `+participantCols+` FROM participants WHERE name = ? AND removed_at IS NULL`, name))
	if errors.Is(err, sql.ErrNoRows) {
		return p, ErrUnknown
	}
	return p, err
}

// ByKey returns the active participant whose key hashes to keyHash.
func (s *Store) ByKey(keyHash string) (Participant, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, err := scanParticipant(s.db.QueryRow(`SELECT `+participantCols+` FROM participants WHERE key_sha256 = ? AND removed_at IS NULL`, keyHash))
	if errors.Is(err, sql.ErrNoRows) {
		return p, ErrUnknown
	}
	return p, err
}

// keyValid: name is active and still has the key hashing to keyHash.
func (s *Store) keyValid(name, keyHash string) bool {
	p, err := s.ByKey(keyHash)
	return err == nil && p.Name == name
}

// keyStill checks, in the transaction that hands mail over or stores it,
// that keyHash is still name's key: a key replaced (or a participant
// removed) after the entry checked it gets ErrRevoked. An empty keyHash
// (the store's own callers) is not checked.
func keyStill(q querier, name, keyHash string) error {
	if keyHash == "" {
		return nil
	}
	var h string
	err := q.QueryRow(`SELECT key_sha256 FROM participants WHERE name = ? AND removed_at IS NULL`, name).Scan(&h)
	if errors.Is(err, sql.ErrNoRows) || err == nil && h != keyHash {
		return ErrRevoked
	}
	return err
}

// MachineByToken returns the machine whose watch token hashes to h.
func (s *Store) MachineByToken(h string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var m string
	err := s.db.QueryRow(`SELECT machine FROM watch_tokens WHERE token_sha256 = ?`, h).Scan(&m)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrUnknown
	}
	return m, err
}

// AddInput is tether mailbox add.
type AddInput struct {
	Name      string `json:"name"`
	Kind      string `json:"kind"`
	Host      string `json:"host"`
	Intro     string `json:"intro"`
	KeySHA256 string `json:"key_sha256"`
}

func checkIntro(s string) error {
	if !utf8.ValidString(s) || utf8.RuneCountInString(s) > maxIntro || strings.ContainsAny(s, "\r\n") {
		return fmt.Errorf("the introduction must be one line of at most %d characters", maxIntro)
	}
	return nil
}

// Add registers a participant by the hash of its key.
func (s *Store) Add(in AddInput) error {
	switch {
	case !ValidName(in.Name):
		return errors.New("a name is 2-32 lower-case letters, digits and hyphens, starting with a letter")
	case in.Kind != KindCloud && in.Kind != KindSeat:
		return errors.New("kind must be cloud or seat")
	case in.Kind == KindSeat && in.Host != "kiro" && in.Host != "cursor" && in.Host != "codex":
		return errors.New("a seat needs --host kiro, cursor or codex")
	case in.Kind == KindCloud && in.Host != "":
		return errors.New("--host is for seats only")
	case !ValidHash(in.KeySHA256):
		return errors.New("--key-sha256 must be the key's SHA-256 in lower-case hex (tether mail key new prints it)")
	}
	if err := checkIntro(in.Intro); err != nil {
		return err
	}
	var host any
	if in.Host != "" {
		host = in.Host
	}
	err := s.tx(func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM participants WHERE name = ? OR key_sha256 = ?`, in.Name, in.KeySHA256).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return errors.New("that name or key is registered already")
		}
		_, err := tx.Exec(`INSERT INTO participants(name, kind, host, intro, key_sha256, created_at) VALUES(?, ?, ?, ?, ?, ?)`,
			in.Name, in.Kind, host, in.Intro, in.KeySHA256, s.ms())
		return err
	})
	if err == nil {
		s.bump()
	}
	return err
}

// Rekey replaces a participant's key; waits on the old one end.
func (s *Store) Rekey(name, keyHash string) error {
	if !ValidHash(keyHash) {
		return errors.New("--key-sha256 must be the key's SHA-256 in lower-case hex")
	}
	err := s.tx(func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM participants WHERE key_sha256 = ?`, keyHash).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return errors.New("that key is registered already")
		}
		res, err := tx.Exec(`UPDATE participants SET key_sha256 = ? WHERE name = ? AND removed_at IS NULL`, keyHash, name)
		if err != nil {
			return err
		}
		if k, _ := res.RowsAffected(); k == 0 {
			return errors.New("no such participant")
		}
		return nil
	})
	if err == nil {
		s.bump()
	}
	return err
}

// Remove revokes a participant: its key stops working, its waits end, mail
// to it that nobody took expires and its grants go both ways (so a held
// reply it sent earlier is not handed over through the reply exception).
func (s *Store) Remove(name string) error {
	now := s.ms()
	err := s.tx(func(tx *sql.Tx) error {
		res, err := tx.Exec(`UPDATE participants SET removed_at = ?, key_sha256 = 'removed:' || name || ':' || ? WHERE name = ? AND removed_at IS NULL`, now, now, name)
		if err != nil {
			return err
		}
		if k, _ := res.RowsAffected(); k == 0 {
			return errors.New("no such participant")
		}
		if _, err := tx.Exec(`UPDATE messages SET state = 'expired', lease_until = NULL WHERE to_name = ? AND state IN ('pending','claimed')`, name); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM watch_seats WHERE seat = ?`, name); err != nil {
			return err
		}
		_, err = tx.Exec(`DELETE FROM grants WHERE from_name = ? OR to_name = ?`, name, name)
		return err
	})
	if err == nil {
		s.bump()
	}
	return err
}

// List returns the roster, removed participants included.
func (s *Store) List() ([]Participant, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`SELECT ` + participantCols + ` FROM participants ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Participant
	for rows.Next() {
		p, err := scanParticipant(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// Grant opens from→to (and to→from with both).
func (s *Store) Grant(from, to string, both bool) error {
	return s.setGrant(from, to, both, true)
}

// Ungrant closes from→to (and to→from with both).
func (s *Store) Ungrant(from, to string, both bool) error {
	return s.setGrant(from, to, both, false)
}

func (s *Store) setGrant(from, to string, both, on bool) error {
	if from == to {
		return errors.New("a participant needs no grant to itself")
	}
	pairs := [][2]string{{from, to}}
	if both {
		pairs = append(pairs, [2]string{to, from})
	}
	err := s.tx(func(tx *sql.Tx) error {
		for _, name := range []string{from, to} {
			if _, err := activeParticipant(tx, name); err != nil {
				return fmt.Errorf("no such participant: %s", name)
			}
		}
		for _, p := range pairs {
			var err error
			if on {
				_, err = tx.Exec(`INSERT OR IGNORE INTO grants(from_name, to_name, created_at) VALUES(?, ?, ?)`, p[0], p[1], s.ms())
			} else {
				_, err = tx.Exec(`DELETE FROM grants WHERE from_name = ? AND to_name = ?`, p[0], p[1])
			}
			if err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil {
		s.bump()
	}
	return err
}

func hasGrant(tx interface {
	QueryRow(string, ...any) *sql.Row
}, from, to string) (bool, error) {
	var n int
	err := tx.QueryRow(`SELECT COUNT(*) FROM grants WHERE from_name = ? AND to_name = ?`, from, to).Scan(&n)
	return n > 0, err
}

// Grants lists the open directions.
func (s *Store) Grants() ([][2]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`SELECT from_name, to_name FROM grants ORDER BY from_name, to_name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out [][2]string
	for rows.Next() {
		var g [2]string
		if err := rows.Scan(&g[0], &g[1]); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// Machine is a watch token and the seats it covers.
type Machine struct {
	Machine  string   `json:"machine"`
	Seats    []string `json:"seats"`
	LastSeen int64    `json:"last_seen,omitempty"`
}

// WatchAdd registers a machine's watch token (by its hash) for seats. A
// seat already under another token is refused.
func (s *Store) WatchAdd(machine, tokenHash string, seats []string) error {
	if !ValidName(machine) {
		return errors.New("a machine's name is 2-32 lower-case letters, digits and hyphens, starting with a letter")
	}
	if !ValidHash(tokenHash) {
		return errors.New("--token-sha256 must be the token's SHA-256 in lower-case hex (tether mail key new --watch prints it)")
	}
	if len(seats) == 0 {
		return errors.New("name the seats with --seats")
	}
	err := s.tx(func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM watch_tokens WHERE machine = ? OR token_sha256 = ?`, machine, tokenHash).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return errors.New("that machine or token is registered already; watch remove it first")
		}
		for _, seat := range seats {
			p, err := activeParticipant(tx, seat)
			if err != nil || p.Kind != KindSeat {
				return fmt.Errorf("no such seat: %s", seat)
			}
			var other string
			err = tx.QueryRow(`SELECT machine FROM watch_seats WHERE seat = ?`, seat).Scan(&other)
			if err == nil {
				return fmt.Errorf("seat %s is under machine %s already", seat, other)
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		if _, err := tx.Exec(`INSERT INTO watch_tokens(machine, token_sha256, created_at) VALUES(?, ?, ?)`, machine, tokenHash, s.ms()); err != nil {
			return err
		}
		for _, seat := range seats {
			if _, err := tx.Exec(`INSERT INTO watch_seats(seat, machine) VALUES(?, ?)`, seat, machine); err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil {
		s.bump()
	}
	return err
}

// WatchRemove drops a machine's token; its seats are under none.
func (s *Store) WatchRemove(machine string) error {
	err := s.tx(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`DELETE FROM watch_seats WHERE machine = ?`, machine); err != nil {
			return err
		}
		res, err := tx.Exec(`DELETE FROM watch_tokens WHERE machine = ?`, machine)
		if err != nil {
			return err
		}
		if k, _ := res.RowsAffected(); k == 0 {
			return errors.New("no such machine")
		}
		return nil
	})
	if err == nil {
		s.bump()
	}
	return err
}

// WatchList lists the machines.
func (s *Store) WatchList() ([]Machine, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`SELECT t.machine, COALESCE(t.last_seen, 0), COALESCE(w.seat, '') FROM watch_tokens t LEFT JOIN watch_seats w ON w.machine = t.machine ORDER BY t.machine, w.seat`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Machine
	for rows.Next() {
		var m, seat string
		var seen int64
		if err := rows.Scan(&m, &seen, &seat); err != nil {
			return nil, err
		}
		if len(out) == 0 || out[len(out)-1].Machine != m {
			out = append(out, Machine{Machine: m, LastSeen: seen})
		}
		if seat != "" {
			out[len(out)-1].Seats = append(out[len(out)-1].Seats, seat)
		}
	}
	return out, rows.Err()
}

func machineSeats(q interface {
	Query(string, ...any) (*sql.Rows, error)
}, machine string) ([]string, error) {
	rows, err := q.Query(`SELECT seat FROM watch_seats WHERE machine = ? ORDER BY seat`, machine)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// Whoami is the whoami tool's answer.
type Whoami struct {
	Name          string `json:"name"`
	Kind          string `json:"kind"`
	Intro         string `json:"intro"`
	SendsToday    int    `json:"sends_today"`
	SendsLeft     int    `json:"sends_left"`
	MaxHops       int    `json:"max_hops"`
	RetentionDays int    `json:"retention_days"`
}

// Who returns name's whoami.
func (s *Store) Who(name string) (Whoami, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, err := activeParticipant(s.db, name)
	if err != nil {
		return Whoami{}, err
	}
	var sends int
	err = s.db.QueryRow(`SELECT COALESCE(SUM(sends), 0) FROM counters WHERE participant = ? AND day = ?`, name, s.day(s.now())).Scan(&sends)
	if err != nil {
		return Whoami{}, err
	}
	return Whoami{Name: p.Name, Kind: p.Kind, Intro: p.Intro, SendsToday: sends, SendsLeft: max(0, s.lim.SendsPerDay-sends),
		MaxHops: s.lim.MaxHops, RetentionDays: s.lim.RetentionDays}, nil
}

// Peer is one entry of the peers tool's answer.
type Peer struct {
	Name     string `json:"name"`
	Kind     string `json:"kind"`
	Intro    string `json:"intro"`
	CanSend  bool   `json:"can_send"`
	Wake     string `json:"wake"` // webhook, kiro or none
	Wakeable bool   `json:"wakeable"`
}

// recentPoll is how recently a machine's node must have polled for its
// Kiro seats to count as wakeable.
const recentPoll = 2 * 60 * 1000

// Peers lists the participants name has a grant with, in either direction.
func (s *Store) Peers(name string) ([]Peer, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`SELECT p.name, p.kind, COALESCE(p.host, ''), p.intro,
	    EXISTS(SELECT 1 FROM grants g WHERE g.from_name = ? AND g.to_name = p.name),
	    COALESCE((SELECT t.last_seen FROM watch_seats w JOIN watch_tokens t ON t.machine = w.machine WHERE w.seat = p.name), 0),
	    COALESCE((SELECT c.wakes FROM counters c WHERE c.participant = p.name AND c.day = ?), 0)
	  FROM participants p
	  WHERE p.removed_at IS NULL AND p.name != ?
	    AND EXISTS(SELECT 1 FROM grants g WHERE (g.from_name = ? AND g.to_name = p.name) OR (g.from_name = p.name AND g.to_name = ?))
	  ORDER BY p.name`, name, s.day(s.now()), name, name, name)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	now := s.ms()
	out := []Peer{}
	for rows.Next() {
		var p Peer
		var host string
		var seen int64
		var wakes int
		if err := rows.Scan(&p.Name, &p.Kind, &host, &p.Intro, &p.CanSend, &seen, &wakes); err != nil {
			return nil, err
		}
		switch {
		case p.Kind == KindCloud && s.hasWeb(p.Name):
			p.Wake, p.Wakeable = "webhook", wakes < s.lim.WakesPerDay
		case p.Kind == KindSeat && host == "kiro":
			p.Wake, p.Wakeable = "kiro", seen > 0 && now-seen < recentPoll
		default:
			p.Wake = "none"
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// knownSeats reports which of names are seats under machine.
func knownSeats(seats []string, name string) bool { return slices.Contains(seats, name) }
