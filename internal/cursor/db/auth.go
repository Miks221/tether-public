package db

import (
	"context"
	"errors"
)

// Auth is consumed only by the local login synchronizer. Never serialize it.
type Auth struct {
	AccessToken  string `json:"-"`
	RefreshToken string `json:"-"`
	Email        string `json:"-"`
}

// ReadAuth reads the three mapped keys in one snapshot on Open's read-only
// connection. Errors deliberately contain no database values or driver text.
func (r *Reader) ReadAuth(ctx context.Context) (Auth, error) {
	var a Auth
	if r.m.AuthAccessTokenKey == "" || r.m.AuthRefreshTokenKey == "" || r.m.AuthEmailKey == "" {
		return a, errors.New("cursor auth: unsupported mapping")
	}
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	rows, err := r.db.QueryContext(ctx, "SELECT key, value FROM ItemTable WHERE key IN (?, ?, ?)", r.m.AuthAccessTokenKey, r.m.AuthRefreshTokenKey, r.m.AuthEmailKey)
	if err != nil {
		return a, errors.New("cursor auth: read failed")
	}
	defer rows.Close()
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil || len(value) > 1<<20 {
			return Auth{}, errors.New("cursor auth: invalid value")
		}
		switch key {
		case r.m.AuthAccessTokenKey:
			a.AccessToken = value
		case r.m.AuthRefreshTokenKey:
			a.RefreshToken = value
		case r.m.AuthEmailKey:
			a.Email = value
		}
	}
	if rows.Err() != nil {
		return Auth{}, errors.New("cursor auth: read failed")
	}
	return a, nil
}
