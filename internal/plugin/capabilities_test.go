package plugin

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/protocol"
	"github.com/Miks221/tether-public/pkg/pluginsdk"
)

func TestCapabilityContract(t *testing.T) {
	base := strings.ReplaceAll(minimalTOML("demo", "1", "read"), "on-demand", "service")
	base = strings.Replace(base, "cursor.info", "cursor.activity", 1)
	text := strings.Split(base, "[[action]]")[0] + "[requires]\ncapabilities = [\"cursor.activity.live\",\"cursor.activity.tools\"]\n"
	if _, err := Parse([]byte(text)); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{strings.Replace(text, "service", "on-demand", 1), strings.Replace(text, `"cursor.activity"`, `"cursor.patch"`, 1), strings.Replace(text, ".tools", ".live", 1), strings.Replace(text, ".live", ".thinking", 1), strings.Replace(text, ".tools", ".unknown", 1)} {
		if _, err := Parse([]byte(bad)); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestCapabilitySnapshotChangedDuringRebuild(t *testing.T) {
	m := &Manager{ctx: context.Background(), rts: map[string]*instance{}}
	m.opt.PatchBridge = true
	rt := newRuntime(Manifest{ID: "svc", Mode: modeService, Permissions: []string{permPatch}, Requires: Requirements{Capabilities: []string{chip}}}, record{ID: "svc", Enabled: true, Permissions: []string{permPatch}}, "")
	rt.status = statusRunning
	rt.proc = &process{dead: make(chan struct{})}
	m.rts["svc"] = rt
	var writes []string
	m.opt.Rebuild = func(ctx context.Context) error {
		p := m.PatchPlan()
		writes = append(writes, p.signature())
		if len(writes) == 1 {
			rt.rec.Enabled = false
			if err := m.syncPatch(ctx); err != nil {
				return err
			}
		}
		m.NotePatched(p)
		return nil
	}
	if err := m.syncPatch(m.ctx); err != nil || len(writes) != 2 || writes[0] == "" || writes[1] != "" || m.patchSig != "" {
		t.Fatalf("plans %q, %v", writes, err)
	}
}

func TestActivityBackpressureAndProjection(t *testing.T) {
	s := &activitySub{queue: make(chan pluginsdk.Activity, 2), tools: true}
	m := &Manager{}
	m.activities.subs = map[*process]*activitySub{new(process): s}
	done := make(chan struct{})
	go func() {
		for i := 0; i < 2000; i++ {
			m.PublishActivity("desk", &protocol.Activity{Kind: "thinking"})
		}
		m.PublishActivity("desk", &protocol.Activity{Kind: "tool", Name: "/private/path", Summary: "PRIVATE"})
		m.PublishActivity("desk", nil)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("publisher blocked on slow plugin")
	}
	prev, last := <-s.queue, <-s.queue
	if prev.Kind != "tool" || prev.Tool != "" || last.Kind != "idle" || last.Sequence != 2002 || prev.Sequence >= last.Sequence {
		t.Fatalf("%+v %+v", prev, last)
	}
}
func TestSharedCapabilityPlan(t *testing.T) {
	var plan PatchPlan
	mf := Manifest{Mode: modeService, Permissions: []string{permPatch}}
	mf.Requires.Capabilities = []string{"cursor.model.chip"}
	plan.add(mf, nil, []string{permPatch})
	plan.add(mf, nil, []string{permPatch})
	manual := []string{"molten-shortcode"}
	if got := plan.Effective(manual, true); !slices.Equal(got, []string{"molten-shortcode", "molten-model-chip"}) {
		t.Fatal(got)
	}
	if len(plan.Effective(manual, false)) != 0 || len(manual) != 1 {
		t.Fatal("changed owner's choice")
	}
	var denied PatchPlan
	denied.add(mf, nil, nil)
	if len(denied.Features) != 0 {
		t.Fatal("lost persisted permission check")
	}
}
