package mail

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/acctpool"
)

func TestPoolRevisions(t *testing.T) {
	er := newEntryRig(t)
	if code, body := er.get(t, "/mail/v1/pool", er.tok["mac"]); code != 200 || !strings.Contains(body, `"rev":0`) {
		t.Fatalf("empty pool: %d %s", code, body)
	}
	if code, _ := er.get(t, "/mail/v1/pool", er.keys["grok"]); code != http.StatusUnauthorized {
		t.Fatalf("a participant key read the pool: %d", code)
	}
	put := func(machine, body string) (int, string) {
		req, _ := http.NewRequest(http.MethodPut, er.srv.URL+"/mail/v1/pool", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+er.tok[machine])
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var v map[string]any
		json.NewDecoder(res.Body).Decode(&v)
		b, _ := json.Marshal(v)
		return res.StatusCode, string(b)
	}
	if code, body := put("mac", `{"base_rev":0,"data":"QUJD"}`); code != 200 || !strings.Contains(body, `"rev":1`) {
		t.Fatalf("first write: %d %s", code, body)
	}
	if code, body := put("omen", `{"base_rev":0,"data":"REVG"}`); code != http.StatusConflict || !strings.Contains(body, `"rev":1`) {
		t.Fatalf("stale write: %d %s", code, body)
	}
	if code, _ := put("omen", `{"base_rev":1,"data":"not base64!"}`); code != http.StatusBadRequest {
		t.Fatalf("bad data: %d", code)
	}
	if code, _ := put("omen", `{"base_rev":1,"data":"REVG","extra":1}`); code != http.StatusBadRequest {
		t.Fatalf("unknown field: %d", code)
	}
	if code, body := put("omen", `{"base_rev":1,"data":"REVG"}`); code != 200 || !strings.Contains(body, `"rev":2`) {
		t.Fatalf("second write: %d %s", code, body)
	}
	code, body := er.get(t, "/mail/v1/pool", er.tok["mac"])
	if code != 200 || !strings.Contains(body, `"data":"REVG"`) || !strings.Contains(body, `"updated_by":"omen"`) {
		t.Fatalf("read back: %d %s", code, body)
	}
	if strings.Contains(er.logs.String(), "REVG") {
		t.Fatal("pool data reached the log")
	}
}

// Two computers share one pool through a real mailbox: init, join, adds on
// both sides, a removal, an offline change pushed later.
func TestPoolAcrossComputers(t *testing.T) {
	er := newEntryRig(t)
	ctx := context.Background()
	dir := t.TempDir()
	now := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	store := func(machine string) *acctpool.Store {
		return &acctpool.Store{
			KeyPath: filepath.Join(dir, machine, "account-pool.key"), LocalPath: filepath.Join(dir, machine, "account-pool.json"),
			Cloud: &acctpool.MailboxCloud{URL: er.srv.URL, Token: er.tok[machine]}, Machine: machine, Now: clock,
		}
	}
	mac, omen := store("mac"), store("omen")
	if _, err := mac.Init(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := omen.Init(ctx); !errors.Is(err, acctpool.ErrPoolExists) {
		t.Fatalf("second init: %v", err)
	}
	if _, _, err := omen.Join(ctx, "nonsense"); !errors.Is(err, acctpool.ErrBadKeyCode) {
		t.Fatalf("bad code: %v", err)
	}
	other, _ := acctpool.NewKey()
	if _, _, err := omen.Join(ctx, other.Code()); !errors.Is(err, acctpool.ErrWrongKey) {
		t.Fatalf("wrong key: %v", err)
	}
	k, err := acctpool.LoadKey(mac.KeyPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := omen.Join(ctx, "here it is: "+k.Code()+" ok"); err != nil {
		t.Fatal(err)
	}
	add := func(s *acctpool.Store, id, email string) {
		t.Helper()
		if _, st, err := s.Update(ctx, func(d *acctpool.Doc) (bool, error) {
			d.Put(acctpool.Entry{ID: id, App: acctpool.AppCursor, Email: email, Source: acctpool.SourceCapture, Secret: json.RawMessage(`{"t":"SECRET-` + id + `"}`)}, now)
			return true, nil
		}); err != nil || !st.Pushed {
			t.Fatalf("add %s: %v %+v", id, err, st)
		}
	}
	add(mac, "c-1", "a@x")
	now = now.Add(time.Second)
	add(omen, "c-2", "b@x")
	doc, _, err := mac.Load(ctx)
	if err != nil || len(doc.Live("")) != 2 {
		t.Fatalf("mac sees %d, %v", len(doc.Live("")), err)
	}
	// the mailbox only ever holds the sealed pool
	_, raw := er.get(t, "/mail/v1/pool", er.tok["mac"])
	if strings.Contains(raw, "SECRET") || strings.Contains(raw, "a@x") {
		t.Fatal("the mailbox holds plaintext")
	}
	now = now.Add(time.Second)
	if _, _, err := omen.Update(ctx, func(d *acctpool.Doc) (bool, error) { return d.Remove("c-1", now), nil }); err != nil {
		t.Fatal(err)
	}
	// mac goes offline and adds one; the removal from omen still wins for c-1
	mac.Cloud = &acctpool.MailboxCloud{URL: "http://127.0.0.1:1", Token: er.tok["mac"], Client: &http.Client{Timeout: time.Second}}
	now = now.Add(time.Second)
	_, st, err := mac.Update(ctx, func(d *acctpool.Doc) (bool, error) {
		d.Put(acctpool.Entry{ID: "c-3", App: acctpool.AppCursor, Source: acctpool.SourceCapture}, now)
		return true, nil
	})
	if err != nil || st.Online || !st.Dirty {
		t.Fatalf("offline update: %v %+v", err, st)
	}
	mac.Cloud = &acctpool.MailboxCloud{URL: er.srv.URL, Token: er.tok["mac"]}
	if _, st, err = mac.Load(ctx); err != nil || !st.Pushed || st.Dirty {
		t.Fatalf("back online: %v %+v", err, st)
	}
	doc, _, err = omen.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, e := range doc.Live("") {
		ids = append(ids, e.ID)
	}
	if strings.Join(ids, ",") != "c-3,c-2" {
		t.Fatalf("omen sees %v", ids)
	}
}
