package rpc

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const maxRecord = 4 << 10

// record is what the daemon wrote about itself when it started. It is read
// afresh before every dial: a restarted daemon has a new one.
type record struct {
	pid     int
	start   time.Time
	version string
}

// readRecord reads the daemon's JSON record and pid file from root. Both
// must be regular files of this user (openRecord), at most 4 KiB, and agree
// on the pid.
func readRecord(root string, p *Profile) (record, error) {
	raw, err := readSmall(filepath.Join(root, p.InfoFile))
	if err != nil {
		return record{}, err
	}
	pidRaw, err := readSmall(filepath.Join(root, p.PIDFile))
	if err != nil {
		return record{}, err
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return record{}, fmt.Errorf("%w: unreadable record", ErrPeer)
	}
	var rec record
	if rec.pid, err = jsonInt(fields[p.Info.PID]); err != nil || rec.pid <= 0 {
		return record{}, fmt.Errorf("%w: record pid", ErrPeer)
	}
	var start string
	if json.Unmarshal(fields[p.Info.Start], &start) != nil {
		return record{}, fmt.Errorf("%w: record start", ErrPeer)
	}
	if rec.start, err = parseStart(start); err != nil {
		return record{}, fmt.Errorf("%w: record start", ErrPeer)
	}
	if json.Unmarshal(fields[p.Info.Version], &rec.version) != nil || rec.version == "" {
		return record{}, fmt.Errorf("%w: record version", ErrPeer)
	}
	if pid, start, err := parsePIDFile(pidRaw); err != nil || pid != rec.pid || !start.Equal(rec.start) {
		return record{}, fmt.Errorf("%w: pid file disagrees with the record", ErrPeer)
	}
	return rec, nil
}

// The daemon writes its start in UTC, cut to the second, with the day of
// the month unpadded ("Thu Dec 3 04:33:56 2026"). The padded form of
// time.ANSIC is accepted too.
const startLayout = "Mon Jan 2 15:04:05 2006"

// parseStart reads a start time in exactly one of the two forms: the text
// must be what formatting the parsed time gives back, so fractions, zones,
// stray spaces and a wrong weekday are refused.
func parseStart(s string) (time.Time, error) {
	t, err := time.Parse(time.ANSIC, s)
	if err != nil || (s != t.Format(startLayout) && s != t.Format(time.ANSIC)) {
		return time.Time{}, errors.New("not a start time")
	}
	return t, nil
}

// parsePIDFile reads the pid file: the pid in decimal, one space, and the
// start time as in the record. A final newline is allowed.
func parsePIDFile(raw []byte) (int, time.Time, error) {
	text := strings.TrimSuffix(string(raw), "\n")
	num, start, ok := strings.Cut(text, " ")
	if !ok {
		return 0, time.Time{}, errors.New("no start time")
	}
	pid, err := strconv.ParseUint(num, 10, 31)
	if err != nil {
		return 0, time.Time{}, err
	}
	t, err := parseStart(start)
	if err != nil {
		return 0, time.Time{}, err
	}
	return int(pid), t, nil
}

func readSmall(path string) ([]byte, error) {
	f, err := openRecord(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, ErrUnavailable
		}
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxRecord+1))
	if err != nil {
		return nil, fmt.Errorf("%w: unreadable record", ErrPeer)
	}
	if len(raw) > maxRecord {
		return nil, fmt.Errorf("%w: record too large", ErrPeer)
	}
	return raw, nil
}

// jsonInt reads a proto3 JSON integer: a number or a decimal string.
func jsonInt(raw json.RawMessage) (int, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) > 0 && raw[0] == '"' {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return 0, err
		}
		raw = []byte(s)
	}
	n, err := strconv.ParseInt(string(raw), 10, 64)
	if err != nil || n < 0 || n > 1<<31 {
		return 0, errors.New("not an integer")
	}
	return int(n), nil
}

// jsonText reads a JSON string or number as text.
func jsonText(raw json.RawMessage) (string, bool) {
	raw = bytes.TrimSpace(raw)
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s, true
	}
	var n json.Number
	if json.Unmarshal(raw, &n) == nil {
		return n.String(), true
	}
	return "", false
}

// startTolerance is how far apart the recorded and the actual process start
// may be. The record is cut to the second, so it is up to a second before
// the process's start; Linux start times carry a whole-second boot time.
const startTolerance = 5 * time.Second

// checkStart accepts the process only if |recorded - actual| <= 5s: a
// reused pid, or a record left by an earlier daemon, names another start.
func checkStart(actual, recorded time.Time) error {
	d := recorded.Sub(actual)
	if d < -startTolerance || d > startTolerance {
		return fmt.Errorf("%w: the process did not start when the record says", ErrPeer)
	}
	return nil
}
