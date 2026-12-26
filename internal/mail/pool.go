package mail

// The account pool's sealed copy (tether account): one blob per mailbox,
// kept in settings under "pool". The machines seal it with a key the
// mailbox never sees; here it is only stored and handed back, with a
// revision so two machines writing at once do not lose each other's change.

import (
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
)

const (
	poolSetting = "pool"
	// MaxPoolData bounds the sealed pool (base64) a machine may store.
	MaxPoolData = 4 << 20
	maxPoolBody = MaxPoolData + 4<<10
)

// PoolBlob is the stored sealed pool and who wrote it last.
type PoolBlob struct {
	Rev       int64  `json:"rev"`
	Data      string `json:"data,omitempty"` // base64 of the sealed pool
	UpdatedAt int64  `json:"updated_at,omitempty"`
	UpdatedBy string `json:"updated_by,omitempty"` // the machine
}

// ErrPoolConflict: the pool was written since the revision the writer read.
var ErrPoolConflict = errors.New("mail: the pool changed since that revision")

func readPool(q querier) (PoolBlob, error) {
	v, err := getSetting(q, poolSetting)
	if err != nil || v == "" {
		return PoolBlob{}, err
	}
	var b PoolBlob
	if err := json.Unmarshal([]byte(v), &b); err != nil {
		return PoolBlob{}, fmt.Errorf("mail: the stored pool is unreadable: %w", err)
	}
	return b, nil
}

// Pool returns the sealed pool (Rev 0 and no data before the first write).
func (s *Store) Pool() (PoolBlob, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return readPool(s.db)
}

// PutPool stores data as the next revision when base is the current one,
// else ErrPoolConflict with the current revision in the returned blob.
func (s *Store) PutPool(machine string, base int64, data string) (PoolBlob, error) {
	if data == "" || len(data) > MaxPoolData {
		return PoolBlob{}, &Error{Code: CodeBadRequest, Msg: fmt.Sprintf("data is the sealed pool, 1 to %d base64 characters", MaxPoolData)}
	}
	if _, err := base64.StdEncoding.DecodeString(data); err != nil {
		return PoolBlob{}, &Error{Code: CodeBadRequest, Msg: "data is standard base64"}
	}
	var out PoolBlob
	err := s.tx(func(tx *sql.Tx) error {
		cur, err := readPool(tx)
		if err != nil {
			return err
		}
		if cur.Rev != base {
			out = PoolBlob{Rev: cur.Rev, UpdatedAt: cur.UpdatedAt, UpdatedBy: cur.UpdatedBy}
			return ErrPoolConflict
		}
		next := PoolBlob{Rev: cur.Rev + 1, Data: data, UpdatedAt: s.ms(), UpdatedBy: machine}
		raw, err := json.Marshal(next)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO settings(key, value) VALUES(?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`, poolSetting, string(raw)); err != nil {
			return err
		}
		out = PoolBlob{Rev: next.Rev, UpdatedAt: next.UpdatedAt, UpdatedBy: machine}
		return nil
	})
	return out, err
}

func (e *Entry) servePool(w http.ResponseWriter, r *http.Request, machine string) {
	switch r.Method {
	case http.MethodGet:
		b, err := e.s.Pool()
		if err != nil {
			e.log.Error("mail pool read failed", "machine", machine, "err", err.Error())
			http.Error(w, `{"error":"unavailable"}`, http.StatusServiceUnavailable)
			return
		}
		writeJSON(w, http.StatusOK, b)
	case http.MethodPut:
		var in struct {
			BaseRev int64  `json:"base_rev"`
			Data    string `json:"data"`
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxPoolBody))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&in); err != nil {
			badRequest(w, "the body is {\"base_rev\",\"data\"}")
			return
		}
		b, err := e.s.PutPool(machine, in.BaseRev, in.Data)
		var me *Error
		switch {
		case err == nil:
			e.log.Info("mail pool stored", "machine", machine, "rev", b.Rev)
			writeJSON(w, http.StatusOK, b)
		case errors.Is(err, ErrPoolConflict):
			writeJSON(w, http.StatusConflict, map[string]any{"error": "conflict", "rev": b.Rev})
		case errors.As(err, &me):
			badRequest(w, me.Msg)
		default:
			e.log.Error("mail pool write failed", "machine", machine, "err", err.Error())
			http.Error(w, `{"error":"unavailable"}`, http.StatusServiceUnavailable)
		}
	default:
		w.Header().Set("Allow", "GET, PUT")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}
